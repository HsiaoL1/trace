package logz

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	benchDatasetSize = 3000
	benchTraceCount  = 1000
	benchService     = "bench"
)

func newBenchAggregator(b *testing.B, dir string) *LogAggregator {
	b.Helper()
	// 轮转阈值设得很大，避免压测过程中触发文件轮转干扰指标
	agg, err := NewLogAggregator(dir, benchService, 1<<40, 5)
	if err != nil {
		b.Fatalf("创建聚合器失败: %v", err)
	}
	return agg
}

// BenchmarkLogAggregatorWrite 验证批量聚合写入吞吐（目标：10,000+ 条/秒）
func BenchmarkLogAggregatorWrite(b *testing.B) {
	dir := b.TempDir()
	agg := newBenchAggregator(b, dir)

	entry := LogEntry{
		Timestamp: time.Now().Format(time.RFC3339),
		Level:     "info",
		Message:   "benchmark write log message",
		TraceID:   "trace-bench",
		SpanID:    "span-bench",
		Service:   benchService,
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := agg.WriteLog(entry); err != nil {
			b.Fatalf("写入日志失败: %v", err)
		}
	}
	// 把关闭时的批次刷新与索引落盘也计入端到端写入吞吐
	if err := agg.Close(); err != nil {
		b.Fatalf("关闭聚合器失败: %v", err)
	}
	b.StopTimer()
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "entries/s")
}

// BenchmarkLogAggregatorWriteParallel 验证并发写入的吞吐与锁竞争情况
func BenchmarkLogAggregatorWriteParallel(b *testing.B) {
	dir := b.TempDir()
	agg := newBenchAggregator(b, dir)

	entry := LogEntry{
		Timestamp: time.Now().Format(time.RFC3339),
		Level:     "info",
		Message:   "benchmark parallel write log message",
		TraceID:   "trace-bench-parallel",
		SpanID:    "span-bench-parallel",
		Service:   benchService,
	}
	var failed atomic.Bool

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := agg.WriteLog(entry); err != nil {
				failed.Store(true)
				return
			}
		}
	})
	// 把关闭时的批次刷新与索引落盘也计入端到端写入吞吐
	if err := agg.Close(); err != nil {
		b.Fatalf("关闭聚合器失败: %v", err)
	}
	b.StopTimer()

	if failed.Load() {
		b.Fatal("并发写入过程中出现错误")
	}
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "entries/s")
}

type benchDataset struct {
	dir      string
	traceIDs []string
}

func setupQueryDataset(b *testing.B) *benchDataset {
	b.Helper()

	dir := b.TempDir()
	agg, err := NewLogAggregator(dir, benchService, 1<<40, 5)
	if err != nil {
		b.Fatalf("创建聚合器失败: %v", err)
	}

	now := time.Now().Format(time.RFC3339)
	for i := 0; i < benchDatasetSize; i++ {
		entry := LogEntry{
			Timestamp: now,
			Level:     "info",
			Message:   fmt.Sprintf("benchmark query payload %d", i),
			TraceID:   fmt.Sprintf("trace-%04d", i%benchTraceCount),
			SpanID:    fmt.Sprintf("span-%04d", i%benchTraceCount),
			Service:   benchService,
		}
		if err := agg.WriteLog(entry); err != nil {
			b.Fatalf("写入测试日志失败: %v", err)
		}
	}
	if err := agg.Close(); err != nil {
		b.Fatalf("关闭聚合器失败: %v", err)
	}

	// 重新打开聚合器以加载持久化索引，并保证索引数据库处于打开状态
	agg2 := newBenchAggregator(b, dir)
	SetGlobalAggregator(agg2)
	b.Cleanup(func() {
		SetGlobalAggregator(nil)
		_ = agg2.Close()
	})

	traceIDs := make([]string, benchTraceCount)
	for i := range traceIDs {
		traceIDs[i] = fmt.Sprintf("trace-%04d", i)
	}
	return &benchDataset{dir: dir, traceIDs: traceIDs}
}

// BenchmarkQueryLogsIndexed 验证走索引的日志查询性能
func BenchmarkQueryLogsIndexed(b *testing.B) {
	ds := setupQueryDataset(b)
	query := LogQuery{TraceID: ds.traceIDs[0], UseIndex: true, Limit: 100}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		result, err := QueryLogs(query, ds.dir)
		if err != nil {
			b.Fatalf("索引查询失败: %v", err)
		}
		if result.Total == 0 {
			b.Fatalf("索引查询未命中日志: %s", query.TraceID)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "queries/s")
}

// BenchmarkQueryLogsFileScan 验证全量文件扫描查询性能，用于对比索引加速比
func BenchmarkQueryLogsFileScan(b *testing.B) {
	ds := setupQueryDataset(b)
	query := LogQuery{TraceID: ds.traceIDs[0], UseIndex: false, Limit: 100}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		result, err := QueryLogs(query, ds.dir)
		if err != nil {
			b.Fatalf("文件扫描查询失败: %v", err)
		}
		if result.Total == 0 {
			b.Fatalf("文件扫描查询未命中日志: %s", query.TraceID)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "queries/s")
}

// BenchmarkQueryLogsConcurrent100 验证 100 并发查询下的吞吐（目标：支持 100+ 并发查询）
func BenchmarkQueryLogsConcurrent100(b *testing.B) {
	const workers = 100

	ds := setupQueryDataset(b)
	var next int64 = -1
	errCh := make(chan error, workers)

	b.ReportAllocs()
	b.ResetTimer()
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				idx := int(atomic.AddInt64(&next, 1))
				if idx >= b.N {
					return
				}
				traceID := ds.traceIDs[idx%len(ds.traceIDs)]
				result, err := QueryLogs(LogQuery{TraceID: traceID, UseIndex: true, Limit: 100}, ds.dir)
				if err != nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}
				if result.Total == 0 {
					select {
					case errCh <- fmt.Errorf("并发查询未命中日志: %s", traceID):
					default:
					}
					return
				}
			}
		}()
	}
	wg.Wait()
	b.StopTimer()

	close(errCh)
	for err := range errCh {
		b.Fatal(err)
	}
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "queries/s")
}
