package logz

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sirupsen/logrus"
	"go.etcd.io/bbolt"
)

// 这里需要对日志文件进行聚合，以及对聚合之后的文件进行查询
// 比如通过traceID进行查询，或者通过时间范围进行查询
// 需要删除一个星期之前的日志文件

// LogEntry 日志条目结构
type LogEntry struct {
	Timestamp string         `json:"timestamp"`
	Level     string         `json:"level"`
	Message   string         `json:"msg"`
	TraceID   string         `json:"trace_id,omitempty"`
	SpanID    string         `json:"span_id,omitempty"`
	Caller    string         `json:"caller,omitempty"`
	Fields    map[string]any `json:"fields,omitempty"`
	Service   string         `json:"service,omitempty"`
	File      string         `json:"file,omitempty"`
	FileID    string         `json:"file_id,omitempty"` // 文件标识
	Offset    int64          `json:"offset,omitempty"`  // 在文件中的偏移量
}

// LogAggregator 日志聚合器
type LogAggregator struct {
	outputDir     string
	serviceName   string
	rotationSize  int64
	maxBackups    int
	aggregateFile *os.File
	writer        *bufio.Writer
	writeMu       sync.Mutex // 保护缓冲、文件与偏移量
	lastRotation  time.Time
	currentFileID string
	currentOffset int64

	// 索引相关
	indexDB    *bbolt.DB
	indexMutex sync.RWMutex

	// 批量写入
	batchSize     int
	batchBuffer   []LogEntry
	batchTicker   *time.Ticker
	flushInterval time.Duration

	// 压缩相关
	compressAfter time.Duration
	compressMutex sync.Mutex

	// 生命周期管理
	ctx        context.Context
	cancel     context.CancelFunc
	closed     atomic.Bool
	closeMutex sync.Mutex
	bgWG       sync.WaitGroup

	// 索引工作队列
	indexQueue   chan []LogEntry
	indexWorkers int
	indexWG      sync.WaitGroup
}

// LogQuery 日志查询条件
type LogQuery struct {
	TraceID   string    `json:"trace_id,omitempty"`
	SpanID    string    `json:"span_id,omitempty"`
	Level     string    `json:"level,omitempty"`
	Service   string    `json:"service,omitempty"`
	StartTime time.Time `json:"start_time,omitempty"`
	EndTime   time.Time `json:"end_time,omitempty"`
	Message   string    `json:"message,omitempty"`
	Limit     int       `json:"limit,omitempty"`
	Offset    int       `json:"offset,omitempty"`
	UseIndex  bool      `json:"use_index,omitempty"` // 是否使用索引
}

// LogQueryResult 查询结果
type LogQueryResult struct {
	Entries []LogEntry `json:"entries"`
	Total   int        `json:"total"`
	Limit   int        `json:"limit"`
	Offset  int        `json:"offset"`
}

// IndexEntry 索引条目
type IndexEntry struct {
	FileID string `json:"file_id"`
	Offset int64  `json:"offset"`
	Size   int    `json:"size"`
}

// NewLogAggregator 创建新的日志聚合器
func NewLogAggregator(outputDir, serviceName string, rotationSize int64, maxBackups int) (*LogAggregator, error) {
	// 参数验证
	if outputDir == "" {
		return nil, errors.New("输出目录不能为空")
	}
	if serviceName == "" {
		return nil, errors.New("服务名不能为空")
	}
	if rotationSize <= 0 {
		rotationSize = 100 * 1024 * 1024 // 100MB
	}
	if maxBackups <= 0 {
		maxBackups = 10
	}

	// 确保输出目录存在
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return nil, fmt.Errorf("创建日志聚合目录失败: %w", err)
	}

	// 创建索引目录
	indexDir := filepath.Join(outputDir, "index")
	if err := os.MkdirAll(indexDir, 0755); err != nil {
		return nil, fmt.Errorf("创建索引目录失败: %w", err)
	}

	// 打开索引数据库
	// 索引是从日志文件派生的数据，日志文件本身也未逐条 fsync，因此关闭 bbolt 每事务 fsync
	// 以避免索引落盘成为写入吞吐瓶颈（进程异常退出时旧索引条目会被安全跳过）
	indexDB, err := bbolt.Open(filepath.Join(indexDir, serviceName+".db"), 0600, &bbolt.Options{
		Timeout: 5 * time.Second,
		NoSync:  true,
	})
	if err != nil {
		return nil, fmt.Errorf("打开索引数据库失败: %w", err)
	}

	// 初始化索引桶
	err = indexDB.Update(func(tx *bbolt.Tx) error {
		buckets := []string{"trace_id", "span_id", "level", "service", "time"}
		for _, bucket := range buckets {
			if _, err := tx.CreateBucketIfNotExists([]byte(bucket)); err != nil {
				return fmt.Errorf("创建索引桶%s失败: %w", bucket, err)
			}
		}
		return nil
	})
	if err != nil {
		indexDB.Close()
		return nil, err
	}

	// 创建上下文
	ctx, cancel := context.WithCancel(context.Background())

	aggregator := &LogAggregator{
		outputDir:     outputDir,
		serviceName:   serviceName,
		rotationSize:  rotationSize,
		maxBackups:    maxBackups,
		lastRotation:  time.Now(),
		indexDB:       indexDB,
		batchSize:     100,
		batchBuffer:   make([]LogEntry, 0, 100),
		flushInterval: 5 * time.Second,
		compressAfter: 24 * time.Hour,
		ctx:           ctx,
		cancel:        cancel,
		indexQueue:    make(chan []LogEntry, 256), // 批量索引队列
		indexWorkers:  2,                          // 索引工作线程数
	}

	// 初始化聚合文件
	if err := aggregator.initializeFileLocked(); err != nil {
		cancel()
		indexDB.Close()
		return nil, err
	}

	// 启动后台任务
	aggregator.startBackgroundTasks()

	return aggregator, nil
}

// initializeFileLocked 初始化聚合文件（调用方需持有 writeMu）
func (la *LogAggregator) initializeFileLocked() error {
	// 关闭现有文件
	if la.writer != nil {
		if err := la.writer.Flush(); err != nil {
			return fmt.Errorf("刷新缓冲区失败: %w", err)
		}
		la.writer = nil
	}
	if la.aggregateFile != nil {
		if err := la.aggregateFile.Close(); err != nil {
			return fmt.Errorf("关闭文件失败: %w", err)
		}
		la.aggregateFile = nil
	}

	// 生成文件ID
	now := time.Now()
	la.currentFileID = fmt.Sprintf("%s_%s_%03d", la.serviceName, now.Format("2006-01-02"), la.getFileSequence(now))
	la.currentOffset = 0

	// 创建新的聚合文件
	filename := la.currentFileID + ".log"
	filePath := filepath.Join(la.outputDir, filename)

	file, err := os.OpenFile(filePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return fmt.Errorf("创建聚合日志文件失败: %w", err)
	}

	// 获取文件当前大小作为偏移量
	if stat, err := file.Stat(); err == nil {
		la.currentOffset = stat.Size()
	}

	la.aggregateFile = file
	la.writer = bufio.NewWriterSize(file, 32*1024) // 32KB缓冲
	return nil
}

// getFileSequence 获取当天的文件序列号
func (la *LogAggregator) getFileSequence(date time.Time) int {
	pattern := filepath.Join(la.outputDir, fmt.Sprintf("%s_%s_*.log", la.serviceName, date.Format("2006-01-02")))
	files, err := filepath.Glob(pattern)
	if err != nil {
		return 1
	}

	// 过滤压缩文件
	var validFiles []string
	for _, file := range files {
		if !strings.HasSuffix(file, ".gz") {
			validFiles = append(validFiles, file)
		}
	}

	// 从现有文件数 +1 开始，跳过已存在的文件，避免删除/压缩后撞名
	seq := len(validFiles) + 1
	for {
		candidate := fmt.Sprintf("%s_%s_%03d.log", la.serviceName, date.Format("2006-01-02"), seq)
		if _, err := os.Stat(filepath.Join(la.outputDir, candidate)); os.IsNotExist(err) {
			return seq
		}
		seq++
	}
}

// WriteLog 写入日志到聚合文件
func (la *LogAggregator) WriteLog(entry LogEntry) error {
	la.writeMu.Lock()
	defer la.writeMu.Unlock()

	if la.closed.Load() {
		return errors.New("聚合器已关闭")
	}

	if entry.Timestamp == "" {
		entry.Timestamp = time.Now().Format(time.RFC3339)
	}

	// 添加到批量缓冲区，FileID/Offset 在真正写入文件时再分配
	la.batchBuffer = append(la.batchBuffer, entry)

	// 缓冲区达到阈值时先写入文件
	if len(la.batchBuffer) >= la.batchSize {
		if err := la.flushBatchLocked(); err != nil {
			return err
		}
	}

	// 检查是否需要轮转文件
	if la.shouldRotateLocked() {
		if err := la.rotateFileLocked(); err != nil {
			return fmt.Errorf("轮转文件失败: %w", err)
		}
	}

	return nil
}

// flushBatchLocked 刷新批量缓冲区（调用方需持有 writeMu）
func (la *LogAggregator) flushBatchLocked() error {
	if len(la.batchBuffer) == 0 {
		return nil
	}
	if la.writer == nil {
		return errors.New("聚合文件未初始化或已关闭")
	}

	batch := la.batchBuffer
	la.batchBuffer = make([]LogEntry, 0, la.batchSize)
	indexEntries := make([]LogEntry, 0, len(batch))

	for i := range batch {
		entry := batch[i]
		// 在真正写入前分配文件信息与偏移量，保证索引指向准确位置
		entry.FileID = la.currentFileID
		entry.Offset = la.currentOffset
		if entry.Timestamp == "" {
			entry.Timestamp = time.Now().Format(time.RFC3339)
		}

		data, err := json.Marshal(entry)
		if err != nil {
			// 单条序列化失败不影响同批其他日志
			fmt.Fprintf(os.Stderr, "[序列化日志条目错误] %v\n", err)
			continue
		}

		line := append(data, '\n')
		if _, err := la.writer.Write(line); err != nil {
			// 写失败时把未写入的条目放回缓冲区，避免丢失
			la.batchBuffer = append(append([]LogEntry{}, batch[i:]...), la.batchBuffer...)
			return fmt.Errorf("写入日志文件失败: %w", err)
		}

		// 更新偏移量
		la.currentOffset += int64(len(line))
		indexEntries = append(indexEntries, entry)
	}

	// 刷新缓冲区
	if err := la.writer.Flush(); err != nil {
		return fmt.Errorf("刷新文件缓冲区失败: %w", err)
	}

	// 整批写入索引队列；队列满时施加背压，避免静默丢弃索引导致按 TraceID 查询漏日志
	if len(indexEntries) > 0 {
		la.indexQueue <- indexEntries
	}

	return nil
}

// indexKey 生成索引复合 key：条件值 + 文件ID + 偏移量，避免同条件多条日志互相覆盖
func indexKey(condition, fileID string, offset int64) []byte {
	return []byte(fmt.Sprintf("%s\x00%s\x00%020d", condition, fileID, offset))
}

// addToIndex 添加到索引（单条兼容函数）
func (la *LogAggregator) addToIndex(entry LogEntry) error {
	return la.addBatchToIndex([]LogEntry{entry})
}

// addBatchToIndex 批量添加到索引（一次事务写入整批，显著降低 fsync 开销）
func (la *LogAggregator) addBatchToIndex(entries []LogEntry) error {
	if len(entries) == 0 {
		return nil
	}
	la.indexMutex.RLock()
	defer la.indexMutex.RUnlock()
	if la.indexDB == nil {
		return errors.New("索引数据库已关闭")
	}

	return la.indexDB.Update(func(tx *bbolt.Tx) error {
		buckets := make(map[string]*bbolt.Bucket)
		getBucket := func(name string) *bbolt.Bucket {
			if bucket, ok := buckets[name]; ok {
				return bucket
			}
			bucket := tx.Bucket([]byte(name))
			buckets[name] = bucket
			return bucket
		}

		put := func(entry LogEntry, bucketName, condition string) error {
			if condition == "" {
				return nil
			}
			bucket := getBucket(bucketName)
			if bucket == nil {
				return nil
			}
			value := fmt.Sprintf("%s:%d", entry.FileID, entry.Offset)
			if err := bucket.Put(indexKey(condition, entry.FileID, entry.Offset), []byte(value)); err != nil {
				return fmt.Errorf("添加%s索引失败: %w", bucketName, err)
			}
			return nil
		}

		for _, entry := range entries {
			if err := put(entry, "trace_id", entry.TraceID); err != nil {
				return err
			}
			if err := put(entry, "span_id", entry.SpanID); err != nil {
				return err
			}
			if err := put(entry, "level", strings.ToLower(entry.Level)); err != nil {
				return err
			}
			if err := put(entry, "service", entry.Service); err != nil {
				return err
			}
			if err := put(entry, "time", entry.Timestamp); err != nil {
				return err
			}
		}
		return nil
	})
}

// shouldRotateLocked 检查是否需要轮转文件（调用方需持有 writeMu）
func (la *LogAggregator) shouldRotateLocked() bool {
	// 检查文件大小
	if la.currentOffset >= la.rotationSize {
		return true
	}

	// 检查日期变化（跨天轮转）
	now := time.Now()
	return now.Day() != la.lastRotation.Day() || now.Month() != la.lastRotation.Month() || now.Year() != la.lastRotation.Year()
}

// rotateFileLocked 轮转文件（调用方需持有 writeMu）
func (la *LogAggregator) rotateFileLocked() error {
	// 刷新批量缓冲区
	if err := la.flushBatchLocked(); err != nil {
		return fmt.Errorf("轮转前刷新失败: %w", err)
	}

	// 刷新并关闭当前文件
	if la.writer != nil {
		if err := la.writer.Flush(); err != nil {
			return fmt.Errorf("刷新文件失败: %w", err)
		}
		la.writer = nil
	}
	if la.aggregateFile != nil {
		if err := la.aggregateFile.Close(); err != nil {
			return fmt.Errorf("关闭文件失败: %w", err)
		}
		la.aggregateFile = nil
	}

	// 清理旧文件
	if err := la.cleanupOldFiles(); err != nil {
		// 清理失败不影响轮转操作
		fmt.Fprintf(os.Stderr, "[清理旧文件错误] %v\n", err)
	}

	// 初始化新文件
	if err := la.initializeFileLocked(); err != nil {
		return fmt.Errorf("初始化新文件失败: %w", err)
	}

	// 更新轮转时间
	la.lastRotation = time.Now()
	return nil
}

// cleanupOldFiles 清理旧文件
func (la *LogAggregator) cleanupOldFiles() error {
	// 删除一周前的文件（包括已压缩的 .log.gz）
	cutoffTime := time.Now().AddDate(0, 0, -7)

	var files []string
	for _, pattern := range []string{la.serviceName + "_*.log", la.serviceName + "_*.log.gz"} {
		matched, err := filepath.Glob(filepath.Join(la.outputDir, pattern))
		if err != nil {
			return err
		}
		files = append(files, matched...)
	}

	for _, file := range files {
		if stat, err := os.Stat(file); err == nil {
			if stat.ModTime().Before(cutoffTime) {
				os.Remove(file)
			}
		}
	}

	return nil
}

// startBackgroundTasks 启动后台任务
func (la *LogAggregator) startBackgroundTasks() {
	// 启动索引工作线程
	for i := 0; i < la.indexWorkers; i++ {
		la.indexWG.Add(1)
		go la.indexWorker()
	}

	// 启动定时刷新任务
	la.batchTicker = time.NewTicker(la.flushInterval)
	la.bgWG.Add(2)
	go la.flushTask()

	// 启动清理和压缩任务
	go la.maintenanceTask()
}

// indexWorker 索引工作线程
func (la *LogAggregator) indexWorker() {
	defer la.indexWG.Done()
	for batch := range la.indexQueue {
		if err := la.addBatchToIndex(batch); err != nil {
			// 索引失败不影响主流程，只记录错误
			fmt.Fprintf(os.Stderr, "[索引错误] %v\n", err)
		}
	}
}

// flushTask 定时刷新任务
func (la *LogAggregator) flushTask() {
	defer la.bgWG.Done()
	defer la.batchTicker.Stop()

	for {
		select {
		case <-la.batchTicker.C:
			la.writeMu.Lock()
			err := la.flushBatchLocked()
			la.writeMu.Unlock()
			if err != nil {
				fmt.Fprintf(os.Stderr, "[刷新错误] %v\n", err)
			}
		case <-la.ctx.Done():
			return
		}
	}
}

// maintenanceTask 维护任务（清理和压缩）
func (la *LogAggregator) maintenanceTask() {
	defer la.bgWG.Done()
	maintenanceTicker := time.NewTicker(1 * time.Hour)
	defer maintenanceTicker.Stop()

	for {
		select {
		case <-maintenanceTicker.C:
			// 压缩旧文件
			la.compressOldFiles()

			// 清理过期文件
			if err := la.cleanupOldFiles(); err != nil {
				fmt.Fprintf(os.Stderr, "[清理错误] %v\n", err)
			}
		case <-la.ctx.Done():
			return
		}
	}
}

// compressOldFiles 压缩旧文件
func (la *LogAggregator) compressOldFiles() {
	la.compressMutex.Lock()
	defer la.compressMutex.Unlock()

	cutoffTime := time.Now().Add(-la.compressAfter)

	pattern := filepath.Join(la.outputDir, la.serviceName+"_*.log")
	files, err := filepath.Glob(pattern)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[获取文件列表错误] %v\n", err)
		return
	}

	la.writeMu.Lock()
	currentFileID := la.currentFileID
	la.writeMu.Unlock()

	for _, file := range files {
		// 跳过当前正在写入的文件
		if strings.Contains(file, currentFileID) {
			continue
		}

		stat, err := os.Stat(file)
		if err != nil {
			continue
		}

		// 检查文件是否过期且未压缩
		if stat.ModTime().Before(cutoffTime) && !strings.HasSuffix(file, ".gz") {
			if err := la.compressFile(file); err != nil {
				fmt.Fprintf(os.Stderr, "[压缩文件错误] %s: %v\n", file, err)
			}
		}
	}
}

// compressFile 压缩文件
func (la *LogAggregator) compressFile(filePath string) error {
	// 打开原文件
	file, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("打开文件失败: %w", err)
	}
	defer file.Close()

	// 创建压缩文件
	gzPath := filePath + ".gz"
	gzFile, err := os.Create(gzPath)
	if err != nil {
		return fmt.Errorf("创建压缩文件失败: %w", err)
	}
	defer gzFile.Close()

	// 创建gzip writer
	gzWriter := gzip.NewWriter(gzFile)
	defer gzWriter.Close()

	// 复制内容
	_, err = io.Copy(gzWriter, file)
	if err != nil {
		// 清理已创建的压缩文件
		os.Remove(gzPath)
		return fmt.Errorf("压缩文件失败: %w", err)
	}

	// 确保数据写入磁盘
	if err := gzWriter.Close(); err != nil {
		os.Remove(gzPath)
		return fmt.Errorf("关闭压缩文件失败: %w", err)
	}
	if err := gzFile.Sync(); err != nil {
		os.Remove(gzPath)
		return fmt.Errorf("同步压缩文件失败: %w", err)
	}

	// 删除原文件
	if err := os.Remove(filePath); err != nil {
		return fmt.Errorf("删除原文件失败: %w", err)
	}

	return nil
}

// Close 关闭聚合器
func (la *LogAggregator) Close() error {
	la.closeMutex.Lock()
	defer la.closeMutex.Unlock()

	if la.closed.Load() {
		return nil // 已经关闭
	}
	la.closed.Store(true)

	// 取消上下文，让定时任务退出
	la.cancel()
	la.bgWG.Wait()

	// 最后一次刷新批量缓冲区
	la.writeMu.Lock()
	if err := la.flushBatchLocked(); err != nil {
		fmt.Fprintf(os.Stderr, "[关闭前刷新错误] %v\n", err)
	}
	la.writeMu.Unlock()

	// 关闭索引队列并等待工作线程处理完剩余索引
	close(la.indexQueue)
	la.indexWG.Wait()

	// 关闭索引数据库
	la.indexMutex.Lock()
	if la.indexDB != nil {
		la.indexDB.Close()
		la.indexDB = nil
	}
	la.indexMutex.Unlock()

	// 关闭文件
	la.writeMu.Lock()
	if la.writer != nil {
		la.writer.Flush()
		la.writer = nil
	}
	if la.aggregateFile != nil {
		la.aggregateFile.Close()
		la.aggregateFile = nil
	}
	la.writeMu.Unlock()

	return nil
}

// normalizeLogQuery 规范化查询分页参数，避免负值或过大值导致越界
func normalizeLogQuery(query LogQuery) LogQuery {
	if query.Limit <= 0 {
		query.Limit = 100
	}
	if query.Limit > 10000 {
		query.Limit = 10000
	}
	if query.Offset < 0 {
		query.Offset = 0
	}
	return query
}

// QueryLogs 查询日志
func QueryLogs(query LogQuery, logDir string) (*LogQueryResult, error) {
	query = normalizeLogQuery(query)
	result := &LogQueryResult{
		Entries: make([]LogEntry, 0),
		Limit:   query.Limit,
		Offset:  query.Offset,
	}

	// 获取全局聚合器
	aggregator := GetGlobalAggregator()

	// 如果使用索引且查询条件简单，尝试使用索引
	if query.UseIndex && aggregator != nil && canUseIndex(query) {
		entries, total, err := queryWithIndex(query, logDir, aggregator)
		if err == nil {
			result.Entries = entries
			result.Total = total
			return result, nil
		}
	}

	// 回退到文件扫描
	return queryWithFileScan(query, logDir)
}

// canUseIndex 检查是否可以使用索引
func canUseIndex(query LogQuery) bool {
	// 消息内容与时间范围无法通过当前索引过滤，走文件扫描
	if query.Message != "" || !query.StartTime.IsZero() || !query.EndTime.IsZero() {
		return false
	}

	// 只有单一条件查询才使用索引
	conditions := 0
	if query.TraceID != "" {
		conditions++
	}
	if query.SpanID != "" {
		conditions++
	}
	if query.Level != "" {
		conditions++
	}
	if query.Service != "" {
		conditions++
	}

	return conditions == 1
}

// queryWithIndex 使用索引查询
func queryWithIndex(query LogQuery, logDir string, aggregator *LogAggregator) ([]LogEntry, int, error) {
	var bucketName, condition string

	// 确定查询的索引桶和条件值
	if query.TraceID != "" {
		bucketName = "trace_id"
		condition = query.TraceID
	} else if query.SpanID != "" {
		bucketName = "span_id"
		condition = query.SpanID
	} else if query.Level != "" {
		bucketName = "level"
		condition = strings.ToLower(query.Level)
	} else if query.Service != "" {
		bucketName = "service"
		condition = query.Service
	} else {
		return nil, 0, fmt.Errorf("缺少可用的索引查询条件")
	}

	prefix := []byte(condition + "\x00")
	var entries []LogEntry

	matcher, err := newQueryMatcher(query)
	if err != nil {
		return nil, 0, err
	}

	aggregator.indexMutex.RLock()
	defer aggregator.indexMutex.RUnlock()
	if aggregator.indexDB == nil {
		return nil, 0, errors.New("索引数据库已关闭")
	}

	// 前缀扫描该条件下的所有索引条目
	hasReadError := false
	err = aggregator.indexDB.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(bucketName))
		if bucket == nil {
			return fmt.Errorf("索引桶不存在")
		}

		cursor := bucket.Cursor()
		for k, v := cursor.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = cursor.Next() {
			// 解析索引值
			parts := strings.SplitN(string(v), ":", 2)
			if len(parts) != 2 {
				continue
			}

			fileID := parts[0]
			offset, err := strconv.ParseInt(parts[1], 10, 64)
			if err != nil {
				continue
			}

			// 从文件中读取日志条目，文件已被压缩/清理时回退到全量扫描
			entry, err := readLogEntry(filepath.Join(logDir, fileID+".log"), offset)
			if err != nil {
				hasReadError = true
				continue
			}

			if !matcher.matches(entry) {
				continue
			}
			entries = append(entries, entry)
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	if hasReadError {
		return nil, 0, errors.New("部分索引对应文件不可读，回退文件扫描")
	}

	total := len(entries)
	if query.Offset >= total {
		entries = []LogEntry{}
	} else {
		end := query.Offset + query.Limit
		if end > total {
			end = total
		}
		entries = entries[query.Offset:end]
	}
	if entries == nil {
		entries = make([]LogEntry, 0)
	}
	return entries, total, nil
}

// maxLogLineSize 单行日志最大长度，避免长日志触发 Scanner 默认 64KB 限制
const maxLogLineSize = 16 * 1024 * 1024

// gzipReadCloser 同时关闭 gzip.Reader 与底层文件
type gzipReadCloser struct {
	io.Reader
	gz   *gzip.Reader
	file *os.File
}

func (g *gzipReadCloser) Close() error {
	err := g.gz.Close()
	if closeErr := g.file.Close(); err == nil {
		err = closeErr
	}
	return err
}

// openLogFile 打开普通日志文件或 .gz 压缩日志文件
func openLogFile(filePath string) (io.ReadCloser, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(filePath, ".gz") {
		return file, nil
	}
	gz, err := gzip.NewReader(file)
	if err != nil {
		file.Close()
		return nil, err
	}
	return &gzipReadCloser{Reader: gz, gz: gz, file: file}, nil
}

// queryMatcher 预编译查询条件，避免对每条日志重复编译正则
type queryMatcher struct {
	query LogQuery
	regex *regexp.Regexp
}

func newQueryMatcher(query LogQuery) (*queryMatcher, error) {
	matcher := &queryMatcher{query: query}
	if query.Message != "" {
		re, err := regexp.Compile(query.Message)
		if err != nil {
			return nil, fmt.Errorf("无效的消息正则表达式: %w", err)
		}
		matcher.regex = re
	}
	return matcher, nil
}

// matches 检查日志条目是否匹配查询条件
func (m *queryMatcher) matches(entry LogEntry) bool {
	query := m.query

	if query.TraceID != "" && entry.TraceID != query.TraceID {
		return false
	}
	if query.SpanID != "" && entry.SpanID != query.SpanID {
		return false
	}
	if query.Level != "" && !strings.EqualFold(entry.Level, query.Level) {
		return false
	}
	if query.Service != "" && entry.Service != query.Service {
		return false
	}
	if m.regex != nil && !m.regex.MatchString(entry.Message) {
		return false
	}
	if !query.StartTime.IsZero() || !query.EndTime.IsZero() {
		entryTime, err := time.Parse(time.RFC3339, entry.Timestamp)
		if err != nil {
			return false
		}
		if !query.StartTime.IsZero() && entryTime.Before(query.StartTime) {
			return false
		}
		if !query.EndTime.IsZero() && entryTime.After(query.EndTime) {
			return false
		}
	}
	return true
}

// matchesQuery 检查日志条目是否匹配查询条件（单条兼容函数）
func matchesQuery(entry LogEntry, query LogQuery) bool {
	matcher, err := newQueryMatcher(query)
	if err != nil {
		return false
	}
	return matcher.matches(entry)
}

// readLogEntry 从文件中读取指定偏移量的日志条目
func readLogEntry(filepath string, offset int64) (LogEntry, error) {
	file, err := os.Open(filepath)
	if err != nil {
		return LogEntry{}, err
	}
	defer file.Close()

	// 定位到指定偏移量
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return LogEntry{}, err
	}

	// 按需分配小缓冲读取单行，避免每次索引查询分配 4KB Scanner 缓冲
	limited := io.LimitReader(file, maxLogLineSize+1)
	reader := bufio.NewReaderSize(limited, 1024)
	line, readErr := reader.ReadBytes('\n')
	if len(line) == 0 {
		if readErr != nil {
			return LogEntry{}, fmt.Errorf("无法读取日志条目: %w", readErr)
		}
		return LogEntry{}, fmt.Errorf("无法读取日志条目")
	}
	if readErr != nil && readErr != io.EOF {
		return LogEntry{}, readErr
	}

	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return LogEntry{}, fmt.Errorf("无法读取日志条目")
	}
	var entry LogEntry
	if err := json.Unmarshal(line, &entry); err != nil {
		return LogEntry{}, err
	}
	return entry, nil
}

// queryWithFileScan 使用文件扫描查询
func queryWithFileScan(query LogQuery, logDir string) (*LogQueryResult, error) {
	result := &LogQueryResult{
		Entries: make([]LogEntry, 0),
		Limit:   query.Limit,
		Offset:  query.Offset,
	}

	matcher, err := newQueryMatcher(query)
	if err != nil {
		return nil, err
	}

	// 获取所有日志文件（包括已压缩的 .gz 文件）
	var files []string
	for _, pattern := range []string{"*.log", "*.log.gz"} {
		matched, err := filepath.Glob(filepath.Join(logDir, pattern))
		if err != nil {
			return nil, fmt.Errorf("获取日志文件失败: %v", err)
		}
		files = append(files, matched...)
	}

	// 按时间排序文件（最新的在前），预先获取文件信息避免 Stat 失败导致 panic
	type logFileInfo struct {
		path    string
		modTime time.Time
	}
	fileInfos := make([]logFileInfo, 0, len(files))
	for _, file := range files {
		stat, err := os.Stat(file)
		if err != nil {
			continue
		}
		fileInfos = append(fileInfos, logFileInfo{path: file, modTime: stat.ModTime()})
	}
	sort.Slice(fileInfos, func(i, j int) bool {
		return fileInfos[i].modTime.After(fileInfos[j].modTime)
	})

	// 遍历文件进行查询
	for _, info := range fileInfos {
		entries, err := queryFile(info.path, matcher)
		if err != nil {
			continue // 跳过有问题的文件
		}
		result.Entries = append(result.Entries, entries...)
	}

	// 应用分页
	total := len(result.Entries)
	if query.Offset >= total {
		result.Entries = []LogEntry{}
	} else {
		end := query.Offset + query.Limit
		if end > total {
			end = total
		}
		result.Entries = result.Entries[query.Offset:end]
	}

	result.Total = total
	return result, nil
}

// queryFile 查询单个文件（支持 .log 与 .log.gz）
func queryFile(filePath string, matcher *queryMatcher) ([]LogEntry, error) {
	reader, err := openLogFile(filePath)
	if err != nil {
		return nil, err
	}
	defer reader.Close()

	var entries []LogEntry
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(nil, maxLogLineSize)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		var entry LogEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue // 跳过无效的JSON行
		}

		// 应用查询条件
		if !matcher.matches(entry) {
			continue
		}

		entries = append(entries, entry)
	}

	return entries, scanner.Err()
}

// logFilePaths 返回目录下所有日志文件路径（包括 .gz）
func logFilePaths(logDir, patternPrefix string) ([]string, error) {
	var files []string
	for _, pattern := range []string{patternPrefix + "*.log", patternPrefix + "*.log.gz"} {
		matched, err := filepath.Glob(filepath.Join(logDir, pattern))
		if err != nil {
			return nil, err
		}
		files = append(files, matched...)
	}
	return files, nil
}

// CleanupOldLogs 清理旧日志文件
func CleanupOldLogs(logDir string, daysToKeep int) error {
	cutoffTime := time.Now().AddDate(0, 0, -daysToKeep)

	files, err := logFilePaths(logDir, "")
	if err != nil {
		return err
	}

	for _, file := range files {
		if stat, err := os.Stat(file); err == nil {
			if stat.ModTime().Before(cutoffTime) {
				os.Remove(file)
			}
		}
	}

	return nil
}

// GetLogStats 获取日志统计信息
func GetLogStats(logDir string) (map[string]any, error) {
	files, err := logFilePaths(logDir, "")
	if err != nil {
		return nil, err
	}

	stats := map[string]any{
		"total_files": len(files),
		"total_size":  int64(0),
		"oldest_file": "",
		"newest_file": "",
	}

	var oldestTime, newestTime time.Time
	var totalSize int64

	for _, file := range files {
		if stat, err := os.Stat(file); err == nil {
			totalSize += stat.Size()

			if oldestTime.IsZero() || stat.ModTime().Before(oldestTime) {
				oldestTime = stat.ModTime()
				stats["oldest_file"] = filepath.Base(file)
			}

			if newestTime.IsZero() || stat.ModTime().After(newestTime) {
				newestTime = stat.ModTime()
				stats["newest_file"] = filepath.Base(file)
			}
		}
	}

	stats["total_size"] = totalSize
	stats["oldest_time"] = oldestTime
	stats["newest_time"] = newestTime

	return stats, nil
}

// 全局聚合器实例
var globalAggregator *LogAggregator
var aggregatorMutex sync.RWMutex

// SetGlobalAggregator 设置全局聚合器
func SetGlobalAggregator(aggregator *LogAggregator) {
	aggregatorMutex.Lock()
	defer aggregatorMutex.Unlock()
	globalAggregator = aggregator
}

// GetGlobalAggregator 获取全局聚合器
func GetGlobalAggregator() *LogAggregator {
	aggregatorMutex.RLock()
	defer aggregatorMutex.RUnlock()
	return globalAggregator
}

// WriteToAggregator 写入日志到全局聚合器
func WriteToAggregator(entry LogEntry) error {
	aggregator := GetGlobalAggregator()
	if aggregator == nil {
		return fmt.Errorf("全局聚合器未设置")
	}
	return aggregator.WriteLog(entry)
}

// 扩展logrus的Hook来支持聚合
type AggregatorHook struct {
	aggregator *LogAggregator
	service    string
}

// NewAggregatorHook 创建新的聚合器Hook
func NewAggregatorHook(aggregator *LogAggregator, service string) *AggregatorHook {
	return &AggregatorHook{
		aggregator: aggregator,
		service:    service,
	}
}

// Levels 返回支持的日志级别
func (h *AggregatorHook) Levels() []logrus.Level {
	return logrus.AllLevels
}

// Fire 处理日志条目
func (h *AggregatorHook) Fire(entry *logrus.Entry) error {
	logEntry := LogEntry{
		Timestamp: entry.Time.Format(time.RFC3339),
		Level:     entry.Level.String(),
		Message:   entry.Message,
		Service:   h.service,
		Fields:    make(map[string]any),
	}

	// 提取TraceID和SpanID
	if traceID, ok := entry.Data["trace_id"].(string); ok {
		logEntry.TraceID = traceID
	}
	if spanID, ok := entry.Data["span_id"].(string); ok {
		logEntry.SpanID = spanID
	}

	// 提取调用者信息
	if entry.Caller != nil {
		logEntry.Caller = fmt.Sprintf("%s:%d", filepath.Base(entry.Caller.File), entry.Caller.Line)
	}

	// 复制其他字段
	for key, value := range entry.Data {
		if key != "trace_id" && key != "span_id" {
			logEntry.Fields[key] = value
		}
	}

	return h.aggregator.WriteLog(logEntry)
}
