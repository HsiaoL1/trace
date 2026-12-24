package trace

import "testing"

func TestLoadSMTPConfigFromEnvTLSDisabled(t *testing.T) {
	t.Setenv("SMTP_TLS_ENABLED", "false")
	t.Setenv("SMTP_INSECURE_SKIP_VERIFY", "true")

	config := LoadSMTPConfigFromEnv()
	if config.TLSEnabled {
		t.Fatal("SMTP_TLS_ENABLED=false 应关闭 TLS")
	}
	if !config.InsecureSkipVerify {
		t.Fatal("SMTP_INSECURE_SKIP_VERIFY=true 应生效")
	}
}

func TestSetSMTPConfigOverride(t *testing.T) {
	smtpConfigOverrideMu.Lock()
	old := smtpConfigOverride
	smtpConfigOverride = nil
	smtpConfigOverrideMu.Unlock()
	t.Cleanup(func() {
		smtpConfigOverrideMu.Lock()
		smtpConfigOverride = old
		smtpConfigOverrideMu.Unlock()
	})

	SetSMTPConfig("smtp.example.com", 2525, "user@example.com", "secret")
	config := getSMTPConfig()
	if config.Host != "smtp.example.com" || config.Port != 2525 || config.User != "user@example.com" || config.Password != "secret" {
		t.Fatalf("SetSMTPConfig 未生效: %+v", config)
	}
}

func TestSetEmail(t *testing.T) {
	SetEmail("notify@example.com")
	if got := GetDefaultNotifyEmail(); got != "notify@example.com" {
		t.Fatalf("SetEmail 未生效，实际: %s", got)
	}
}
