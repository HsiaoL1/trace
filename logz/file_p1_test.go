package logz

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeGzipLogFile(t *testing.T, filePath string, entries []LogEntry) {
	t.Helper()

	file, err := os.Create(filePath)
	if err != nil {
		t.Fatalf("创建 gz 文件失败: %v", err)
	}
	defer file.Close()

	gz := gzip.NewWriter(file)
	for _, entry := range entries {
		data, err := json.Marshal(entry)
		if err != nil {
			t.Fatalf("序列化日志失败: %v", err)
		}
		if _, err := gz.Write(append(data, '\n')); err != nil {
			t.Fatalf("写入 gz 失败: %v", err)
		}
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("关闭 gz 失败: %v", err)
	}
}

func TestQueryLogsSupportsGzipFiles(t *testing.T) {
	dir := t.TempDir()
	SetGlobalAggregator(nil)

	gzPath := filepath.Join(dir, "svc_2026-01-01_001.log.gz")
	writeGzipLogFile(t, gzPath, []LogEntry{
		{Timestamp: time.Now().Format(time.RFC3339), Level: "info", Message: "gz-hit", TraceID: "trace-gz"},
		{Timestamp: time.Now().Format(time.RFC3339), Level: "error", Message: "gz-other"},
	})

	result, err := QueryLogs(LogQuery{Message: "gz-hit", Limit: 10}, dir)
	if err != nil {
		t.Fatalf("查询 gz 文件失败: %v", err)
	}
	if result.Total != 1 || len(result.Entries) != 1 || result.Entries[0].Message != "gz-hit" {
		t.Fatalf("gz 查询结果异常: total=%d entries=%v", result.Total, result.Entries)
	}

	stats, err := GetLogStats(dir)
	if err != nil {
		t.Fatalf("获取统计信息失败: %v", err)
	}
	if totalFiles, _ := stats["total_files"].(int); totalFiles != 1 {
		t.Fatalf("统计应包含 gz 文件，实际 total_files=%v", stats["total_files"])
	}

	// 将文件时间改旧，验证清理会删除 .log.gz
	oldTime := time.Now().AddDate(0, 0, -10)
	if err := os.Chtimes(gzPath, oldTime, oldTime); err != nil {
		t.Fatalf("修改文件时间失败: %v", err)
	}
	if err := CleanupOldLogs(dir, 7); err != nil {
		t.Fatalf("清理旧日志失败: %v", err)
	}
	if _, err := os.Stat(gzPath); !os.IsNotExist(err) {
		t.Fatalf("期望旧 gz 文件被清理")
	}
}

func TestQueryLogsHandlesLongLines(t *testing.T) {
	dir := t.TempDir()
	SetGlobalAggregator(nil)

	message := strings.Repeat("x", 100*1024) + "-long-marker"
	data, err := json.Marshal(LogEntry{
		Timestamp: time.Now().Format(time.RFC3339),
		Level:     "info",
		Message:   message,
	})
	if err != nil {
		t.Fatalf("序列化日志失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "svc_2026-01-01_001.log"), append(data, '\n'), 0644); err != nil {
		t.Fatalf("写入日志失败: %v", err)
	}

	result, err := QueryLogs(LogQuery{Message: "long-marker", Limit: 10}, dir)
	if err != nil {
		t.Fatalf("查询长行失败: %v", err)
	}
	if result.Total != 1 || len(result.Entries) != 1 {
		t.Fatalf("长行日志未被正确读取: total=%d len=%d", result.Total, len(result.Entries))
	}
}

func TestQueryLogsInvalidRegexReturnsError(t *testing.T) {
	dir := t.TempDir()
	SetGlobalAggregator(nil)

	if _, err := QueryLogs(LogQuery{Message: "[", Limit: 10}, dir); err == nil {
		t.Fatal("无效正则表达式应返回错误")
	}
}

func TestIndexFallsBackToScanWhenLogCompressed(t *testing.T) {
	dir := t.TempDir()
	agg, err := NewLogAggregator(dir, "svc", 1024*1024, 5)
	if err != nil {
		t.Fatalf("创建聚合器失败: %v", err)
	}
	if err := agg.WriteLog(LogEntry{
		Timestamp: time.Now().Format(time.RFC3339),
		Level:     "info",
		Message:   "compressed-hit",
		TraceID:   "trace-compressed",
		Service:   "svc",
	}); err != nil {
		t.Fatalf("写入日志失败: %v", err)
	}
	if err := agg.Close(); err != nil {
		t.Fatalf("关闭聚合器失败: %v", err)
	}

	// 重新打开以加载已持久化的索引
	agg2, err := NewLogAggregator(dir, "svc", 1024*1024, 5)
	if err != nil {
		t.Fatalf("重新创建聚合器失败: %v", err)
	}
	SetGlobalAggregator(agg2)
	t.Cleanup(func() {
		SetGlobalAggregator(nil)
		agg2.Close()
	})

	files, err := filepath.Glob(filepath.Join(dir, "svc_*.log"))
	if err != nil || len(files) == 0 {
		t.Fatalf("未找到聚合日志文件: %v", err)
	}
	var logFile string
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err == nil && strings.Contains(string(data), "compressed-hit") {
			logFile = file
			break
		}
	}
	if logFile == "" {
		t.Fatalf("未找到包含测试日志的文件")
	}

	// 压缩并删除原 .log，使索引指向的文件不可读
	if err := agg2.compressFile(logFile); err != nil {
		t.Fatalf("压缩日志文件失败: %v", err)
	}

	result, err := QueryLogs(LogQuery{TraceID: "trace-compressed", UseIndex: true, Limit: 10}, dir)
	if err != nil {
		t.Fatalf("压缩后查询失败: %v", err)
	}
	if result.Total != 1 || len(result.Entries) != 1 || result.Entries[0].Message != "compressed-hit" {
		t.Fatalf("压缩后应回退扫描并命中日志，实际 total=%d entries=%v", result.Total, result.Entries)
	}
}

func TestCompressOldFileDeletesOriginalAndCreatesGzip(t *testing.T) {
	dir := t.TempDir()
	agg, err := NewLogAggregator(dir, "svc", 1024*1024, 5)
	if err != nil {
		t.Fatalf("创建聚合器失败: %v", err)
	}
	defer agg.Close()

	filePath := filepath.Join(dir, "svc_2026-01-01_001.log")
	if err := os.WriteFile(filePath, []byte(fmt.Sprintf("{\"message\":\"old\"}\n")), 0644); err != nil {
		t.Fatalf("写入文件失败: %v", err)
	}
	if err := agg.compressFile(filePath); err != nil {
		t.Fatalf("压缩失败: %v", err)
	}
	if _, err := os.Stat(filePath); !os.IsNotExist(err) {
		t.Fatalf("压缩后原文件应删除")
	}
	if _, err := os.Stat(filePath + ".gz"); err != nil {
		t.Fatalf("压缩文件应存在: %v", err)
	}
}
