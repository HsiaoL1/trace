package logz

import (
	"testing"
	"time"
)

func TestGetEmailNotifierDoesNotDeadlock(t *testing.T) {
	t.Setenv("TRACE_EMAIL_ENABLED", "false")
	t.Setenv("TRACE_EMAIL_TO", "")

	emailMutex.Lock()
	oldNotifier := globalEmailNotifier
	globalEmailNotifier = nil
	emailMutex.Unlock()
	t.Cleanup(func() {
		emailMutex.Lock()
		globalEmailNotifier = oldNotifier
		emailMutex.Unlock()
	})

	done := make(chan *EmailNotifier, 1)
	go func() {
		done <- getEmailNotifier()
	}()

	select {
	case notifier := <-done:
		if notifier == nil {
			t.Fatal("邮件通知器不应为 nil")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("getEmailNotifier 发生死锁")
	}
}
