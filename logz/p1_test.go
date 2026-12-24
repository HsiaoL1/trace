package logz

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCloseDoesNotCloseStdout(t *testing.T) {
	logger := NewDefaultLogger(&LoggerConfig{
		Level:        LevelInfo,
		Format:       FormatText,
		Output:       os.Stdout,
		EnableCaller: false,
	})
	old := GetDefaultLogger()
	SetDefaultLogger(logger)
	t.Cleanup(func() { SetDefaultLogger(old) })

	SetGlobalAggregator(nil)
	if err := Close(); err != nil {
		t.Fatalf("关闭日志器失败: %v", err)
	}
	if _, err := os.Stdout.WriteString(""); err != nil {
		t.Fatalf("Close 不应关闭 os.Stdout: %v", err)
	}
}

func TestSetFileOutputWithRotation(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "app.log")

	logger := NewDefaultLogger(&LoggerConfig{
		Level:        LevelInfo,
		Format:       FormatText,
		Output:       io.Discard,
		EnableCaller: false,
	})
	logger.mutex.Lock()
	err := logger.setFileOutputWithRotationLocked(filePath, 200, 2)
	logger.mutex.Unlock()
	if err != nil {
		t.Fatalf("设置轮转输出失败: %v", err)
	}

	for i := 0; i < 10; i++ {
		logger.Info(strings.Repeat("y", 80))
	}

	logger.mutex.Lock()
	if err := logger.closeOwnedLocked(); err != nil {
		logger.mutex.Unlock()
		t.Fatalf("关闭文件失败: %v", err)
	}
	logger.mutex.Unlock()

	if _, err := os.Stat(filePath); err != nil {
		t.Fatalf("当前日志文件应存在: %v", err)
	}
	if _, err := os.Stat(filePath + ".1"); err != nil {
		t.Fatalf("应生成轮转备份 .1: %v", err)
	}
	if _, err := os.Stat(filePath + ".3"); !os.IsNotExist(err) {
		t.Fatalf("超过 maxBackups 的备份应被清理")
	}

	files, err := filepath.Glob(filePath + "*")
	if err != nil {
		t.Fatalf("获取轮转文件失败: %v", err)
	}
	if len(files) > 3 {
		t.Fatalf("期望最多保留 1 个当前文件 + 2 个备份，实际 %d 个: %v", len(files), files)
	}
}

func TestSendEmailNotificationEscapesHTML(t *testing.T) {
	type emailCall struct {
		to, subject, body string
	}
	calls := make(chan emailCall, 1)

	oldSend := sendEmailFunc
	sendEmailFunc = func(to, subject, body string) error {
		calls <- emailCall{to: to, subject: subject, body: body}
		return nil
	}
	emailMutex.Lock()
	oldNotifier := globalEmailNotifier
	emailMutex.Unlock()
	SetEmailConfig(&EmailConfig{
		Enabled:  true,
		ToEmail:  "dev@example.com",
		OnLevels: []string{"error"},
		Throttle: time.Minute,
	})
	t.Cleanup(func() {
		sendEmailFunc = oldSend
		emailMutex.Lock()
		globalEmailNotifier = oldNotifier
		emailMutex.Unlock()
	})

	notifier := getEmailNotifier()
	notifier.sendEmailNotification(context.Background(), "error", `<script>alert("x")</script>`)

	select {
	case call := <-calls:
		if call.to != "dev@example.com" {
			t.Fatalf("收件人不正确: %s", call.to)
		}
		if !strings.Contains(call.body, "&lt;script&gt;") {
			t.Fatalf("邮件内容应转义 HTML，实际: %s", call.body)
		}
		if strings.Contains(call.body, `<script>alert`) {
			t.Fatalf("邮件内容不应包含未转义的脚本标签")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("未收到邮件发送调用")
	}
}

func TestSendEmailWithTimeout(t *testing.T) {
	oldSend := sendEmailFunc
	entered := make(chan struct{})
	blocked := make(chan struct{})
	done := make(chan struct{})
	sendEmailFunc = func(to, subject, body string) error {
		close(entered)
		<-blocked
		close(done)
		return nil
	}
	t.Cleanup(func() {
		select {
		case <-blocked:
		default:
			close(blocked)
		}
		select {
		case <-done:
		case <-time.After(time.Second):
		}
		sendEmailFunc = oldSend
	})

	start := time.Now()
	err := sendEmailWithTimeout("to@example.com", "subject", "body", 50*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("期望返回超时错误，实际: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("超时保护未生效，耗时 %v", time.Since(start))
	}

	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("邮件发送未进入 stub")
	}
}

func TestConcurrentGlobalLoggerAccess(t *testing.T) {
	logger := NewDefaultLogger(&LoggerConfig{
		Level:  LevelInfo,
		Format: FormatText,
		Output: io.Discard,
	})
	old := GetDefaultLogger()
	SetDefaultLogger(logger)
	t.Cleanup(func() { SetDefaultLogger(old) })

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				SetLevel(LevelInfo)
				Info("concurrent")
				SetFormat(FormatJSON)
				SetFormat(FormatText)
				WithField("k", "v").Info("field")
			}
		}()
	}
	wg.Wait()
}
