package logz

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// readLogEntriesFromDir 读取目录下所有未压缩日志文件中的条目
func readLogEntriesFromDir(t *testing.T, dir string) []LogEntry {
	t.Helper()

	files, err := filepath.Glob(filepath.Join(dir, "*.log"))
	if err != nil {
		t.Fatalf("获取日志文件失败: %v", err)
	}

	var entries []LogEntry
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("读取日志文件失败: %v", err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var entry LogEntry
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				t.Fatalf("解析日志条目失败: %v, 内容: %s", err, line)
			}
			entries = append(entries, entry)
		}
	}
	return entries
}

func TestLogAggregatorCloseDrainsBufferedLogsAndReturnsPromptly(t *testing.T) {
	dir := t.TempDir()
	agg, err := NewLogAggregator(dir, "svc", 1024*1024, 5)
	if err != nil {
		t.Fatalf("创建聚合器失败: %v", err)
	}
	SetGlobalAggregator(agg)
	t.Cleanup(func() { SetGlobalAggregator(nil) })

	const n = 5
	for i := 0; i < n; i++ {
		err := agg.WriteLog(LogEntry{
			Level:   "info",
			Message: fmt.Sprintf("close-msg-%d", i),
			TraceID: "trace-close",
			Service: "svc",
		})
		if err != nil {
			t.Fatalf("写入日志失败: %v", err)
		}
	}

	start := time.Now()
	if err := agg.Close(); err != nil {
		t.Fatalf("关闭聚合器失败: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Close 阻塞过久: %v", elapsed)
	}

	entries := readLogEntriesFromDir(t, dir)
	if len(entries) != n {
		t.Fatalf("期望刷出 %d 条日志，实际 %d 条", n, len(entries))
	}
}

func TestLogAggregatorIndexQueryReturnsAllMatchingEntries(t *testing.T) {
	dir := t.TempDir()
	agg1, err := NewLogAggregator(dir, "svc", 1024*1024, 5)
	if err != nil {
		t.Fatalf("创建聚合器失败: %v", err)
	}

	for i := 0; i < 5; i++ {
		err := agg1.WriteLog(LogEntry{
			Level:   "info",
			Message: fmt.Sprintf("idx-%d", i),
			TraceID: "trace-multi",
			SpanID:  "span-multi",
			Service: "svc",
		})
		if err != nil {
			t.Fatalf("写入日志失败: %v", err)
		}
	}
	if err := agg1.Close(); err != nil {
		t.Fatalf("关闭聚合器失败: %v", err)
	}

	// 重新打开，验证索引已持久化且可按复合 key 前缀扫描
	agg2, err := NewLogAggregator(dir, "svc", 1024*1024, 5)
	if err != nil {
		t.Fatalf("重新创建聚合器失败: %v", err)
	}
	SetGlobalAggregator(agg2)
	t.Cleanup(func() {
		SetGlobalAggregator(nil)
		agg2.Close()
	})

	entries, total, err := queryWithIndex(LogQuery{TraceID: "trace-multi", Limit: 100}, dir, agg2)
	if err != nil {
		t.Fatalf("索引查询失败: %v", err)
	}
	if total != 5 || len(entries) != 5 {
		t.Fatalf("期望索引返回 5 条日志，实际 total=%d len=%d", total, len(entries))
	}

	seen := make(map[string]bool)
	var lastOffset int64 = -1
	for _, entry := range entries {
		seen[entry.Message] = true
		if entry.Offset <= lastOffset {
			t.Errorf("索引偏移量应按写入顺序递增，上一条 %d，当前 %d", lastOffset, entry.Offset)
		}
		lastOffset = entry.Offset
	}
	for i := 0; i < 5; i++ {
		if !seen[fmt.Sprintf("idx-%d", i)] {
			t.Errorf("缺少日志 idx-%d", i)
		}
	}

	result, err := QueryLogs(LogQuery{TraceID: "trace-multi", UseIndex: true, Limit: 100}, dir)
	if err != nil {
		t.Fatalf("QueryLogs 查询失败: %v", err)
	}
	if result.Total != 5 || len(result.Entries) != 5 {
		t.Fatalf("QueryLogs 期望返回 5 条日志，实际 total=%d len=%d", result.Total, len(result.Entries))
	}
}

func TestFlushBatchSkipsUnmarshalableEntry(t *testing.T) {
	dir := t.TempDir()
	agg, err := NewLogAggregator(dir, "svc", 1024*1024, 5)
	if err != nil {
		t.Fatalf("创建聚合器失败: %v", err)
	}

	entries := []LogEntry{
		{Level: "info", Message: "good-1", Service: "svc"},
		{Level: "info", Message: "bad", Service: "svc", Fields: map[string]any{"unsupported": make(chan int)}},
		{Level: "info", Message: "good-2", Service: "svc"},
	}
	for _, entry := range entries {
		if err := agg.WriteLog(entry); err != nil {
			t.Fatalf("写入日志失败: %v", err)
		}
	}

	// 手动触发刷新，确认单条序列化失败不影响后续条目
	agg.writeMu.Lock()
	err = agg.flushBatchLocked()
	agg.writeMu.Unlock()
	if err != nil {
		t.Fatalf("刷新批量缓冲区失败: %v", err)
	}
	if err := agg.Close(); err != nil {
		t.Fatalf("关闭聚合器失败: %v", err)
	}

	got := readLogEntriesFromDir(t, dir)
	if len(got) != 2 {
		t.Fatalf("期望保留 2 条可序列化日志，实际 %d 条", len(got))
	}
	messages := map[string]bool{}
	for _, entry := range got {
		messages[entry.Message] = true
	}
	if !messages["good-1"] || !messages["good-2"] {
		t.Fatalf("序列化失败影响了后续日志，实际: %v", messages)
	}
	if messages["bad"] {
		t.Fatalf("不可序列化的日志不应被写入")
	}
}

func TestLogAggregatorRotationDoesNotFail(t *testing.T) {
	dir := t.TempDir()
	agg, err := NewLogAggregator(dir, "svc", 10, 5)
	if err != nil {
		t.Fatalf("创建聚合器失败: %v", err)
	}
	// 每写入一条立即刷出，确保按大小触发轮转
	agg.batchSize = 1

	for i := 0; i < 3; i++ {
		err := agg.WriteLog(LogEntry{
			Level:   "info",
			Message: fmt.Sprintf("rotate-%d", i),
			Service: "svc",
		})
		if err != nil {
			t.Fatalf("第 %d 条日志写入失败: %v", i, err)
		}
	}
	if err := agg.Close(); err != nil {
		t.Fatalf("关闭聚合器失败: %v", err)
	}

	entries := readLogEntriesFromDir(t, dir)
	if len(entries) != 3 {
		t.Fatalf("期望保留 3 条日志，实际 %d 条", len(entries))
	}

	files, err := filepath.Glob(filepath.Join(dir, "svc_*.log"))
	if err != nil {
		t.Fatalf("获取日志文件失败: %v", err)
	}
	if len(files) < 3 {
		t.Errorf("期望轮转产生多个文件，实际 %d 个", len(files))
	}
}

func TestQueryLogsNormalizesNegativePagination(t *testing.T) {
	dir := t.TempDir()
	SetGlobalAggregator(nil)

	var buf strings.Builder
	for i := 0; i < 5; i++ {
		line, err := json.Marshal(LogEntry{
			Timestamp: time.Now().Format(time.RFC3339),
			Level:     "info",
			Message:   fmt.Sprintf("scan-%d", i),
			TraceID:   "trace-scan",
		})
		if err != nil {
			t.Fatalf("序列化日志失败: %v", err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(dir, "svc_2026-01-01_001.log"), []byte(buf.String()), 0644); err != nil {
		t.Fatalf("写入测试日志失败: %v", err)
	}

	result, err := QueryLogs(LogQuery{Offset: -5, Limit: -10}, dir)
	if err != nil {
		t.Fatalf("负分页参数查询不应失败: %v", err)
	}
	if result.Total != 5 || len(result.Entries) != 5 {
		t.Fatalf("期望返回 5 条日志，实际 total=%d len=%d", result.Total, len(result.Entries))
	}
	if result.Limit != 100 || result.Offset != 0 {
		t.Fatalf("分页参数未规范化: limit=%d offset=%d", result.Limit, result.Offset)
	}

	result, err = QueryLogs(LogQuery{Offset: 2, Limit: 2}, dir)
	if err != nil {
		t.Fatalf("分页查询失败: %v", err)
	}
	if result.Total != 5 || len(result.Entries) != 2 || result.Entries[0].Message != "scan-2" {
		t.Fatalf("分页结果异常: total=%d len=%d first=%v", result.Total, len(result.Entries), result.Entries)
	}

	result, err = QueryLogs(LogQuery{Offset: 10, Limit: 2}, dir)
	if err != nil {
		t.Fatalf("越界分页查询失败: %v", err)
	}
	if result.Total != 5 || len(result.Entries) != 0 {
		t.Fatalf("越界分页结果异常: total=%d len=%d", result.Total, len(result.Entries))
	}
}

func TestQueryLogsWithTimeFilterFallsBackToScan(t *testing.T) {
	dir := t.TempDir()
	agg, err := NewLogAggregator(dir, "svc", 1024*1024, 5)
	if err != nil {
		t.Fatalf("创建聚合器失败: %v", err)
	}
	SetGlobalAggregator(agg)
	t.Cleanup(func() {
		SetGlobalAggregator(nil)
		agg.Close()
	})

	err = agg.WriteLog(LogEntry{
		Timestamp: time.Now().Format(time.RFC3339),
		Level:     "info",
		Message:   "old",
		TraceID:   "trace-time",
		Service:   "svc",
	})
	if err != nil {
		t.Fatalf("写入日志失败: %v", err)
	}
	agg.writeMu.Lock()
	if err := agg.flushBatchLocked(); err != nil {
		agg.writeMu.Unlock()
		t.Fatalf("刷新失败: %v", err)
	}
	agg.writeMu.Unlock()

	// 带时间过滤时不能走索引，否则会忽略时间条件返回结果
	result, err := QueryLogs(LogQuery{
		TraceID:   "trace-time",
		StartTime: time.Now().Add(time.Hour),
		UseIndex:  true,
	}, dir)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if result.Total != 0 {
		t.Fatalf("期望时间过滤后无结果，实际返回 %d 条", result.Total)
	}
}
