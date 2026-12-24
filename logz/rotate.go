package logz

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// rotatingFileWriter 按文件大小轮转的日志写入器
type rotatingFileWriter struct {
	mu         sync.Mutex
	filePath   string
	maxSize    int64
	maxBackups int
	file       *os.File
	size       int64
	closed     bool
}

// newRotatingFileWriter 创建按大小轮转的文件写入器
func newRotatingFileWriter(filePath string, maxSize int64, maxBackups int) (*rotatingFileWriter, error) {
	if filePath == "" {
		return nil, fmt.Errorf("文件路径不能为空")
	}
	if err := os.MkdirAll(filepath.Dir(filePath), 0755); err != nil {
		return nil, fmt.Errorf("创建日志目录失败: %w", err)
	}

	file, err := os.OpenFile(filePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return nil, fmt.Errorf("打开日志文件失败: %w", err)
	}

	var size int64
	if stat, err := file.Stat(); err == nil {
		size = stat.Size()
	}

	return &rotatingFileWriter{
		filePath:   filePath,
		maxSize:    maxSize,
		maxBackups: maxBackups,
		file:       file,
		size:       size,
	}, nil
}

// Write 写入日志，达到大小阈值时先轮转
func (w *rotatingFileWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed || w.file == nil {
		return 0, os.ErrClosed
	}

	if w.maxSize > 0 && w.size > 0 && w.size+int64(len(p)) > w.maxSize {
		if err := w.rotateLocked(); err != nil {
			return 0, err
		}
	}

	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

// rotateLocked 关闭当前文件并轮转备份，调用方需持有锁
func (w *rotatingFileWriter) rotateLocked() error {
	if err := w.file.Close(); err != nil {
		return fmt.Errorf("关闭日志文件失败: %w", err)
	}
	w.file = nil

	if w.maxBackups <= 0 {
		if err := os.Remove(w.filePath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("删除旧日志文件失败: %w", err)
		}
	} else {
		// 备份编号 1 为最新，依次向后移动
		for i := w.maxBackups - 1; i >= 1; i-- {
			src := fmt.Sprintf("%s.%d", w.filePath, i)
			dst := fmt.Sprintf("%s.%d", w.filePath, i+1)
			if _, err := os.Stat(src); err != nil {
				continue
			}
			if err := os.Rename(src, dst); err != nil {
				return fmt.Errorf("轮转日志备份失败: %w", err)
			}
		}
		if _, err := os.Stat(w.filePath); err == nil {
			if err := os.Rename(w.filePath, w.filePath+".1"); err != nil {
				return fmt.Errorf("轮转日志文件失败: %w", err)
			}
		}
	}

	file, err := os.OpenFile(w.filePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return fmt.Errorf("创建新日志文件失败: %w", err)
	}
	w.file = file
	w.size = 0
	return nil
}

// Close 关闭当前日志文件
func (w *rotatingFileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}
