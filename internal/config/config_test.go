package config

import (
	"os"
	"path/filepath"
	"testing"
)

func clearEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"TELEGRAM_BOT_TOKEN", "CREDENTIALS_DIRECTORY", "WEB_ADDR",
		"PUSH_BASE_URL", "SQLITE_PATH", "STATE_DIRECTORY", "WEBHOOK_ENABLED",
	} {
		t.Setenv(name, "")
	}
}

func TestLoadDefaults(t *testing.T) {
	clearEnv(t)
	t.Setenv("TELEGRAM_BOT_TOKEN", "123:abc")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Addr != "127.0.0.1:8000" || cfg.BaseURL != "http://127.0.0.1:8000" ||
		cfg.DBPath != "ohmypushbot.db" || cfg.WebhookEnabled {
		t.Fatal("unexpected configuration defaults")
	}
}

func TestLoadSystemdWebhook(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "telegram-bot-token"), []byte("123:credential\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", dir)
	t.Setenv("TELEGRAM_BOT_TOKEN", "123:env")
	t.Setenv("STATE_DIRECTORY", dir+":/ignored")
	t.Setenv("PUSH_BASE_URL", "https://push.example.com/")
	t.Setenv("WEB_ADDR", "127.0.0.1:17874")
	t.Setenv("WEBHOOK_ENABLED", "1")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Token != "123:credential" || !cfg.WebhookEnabled || cfg.BaseURL != "https://push.example.com" ||
		cfg.DBPath != filepath.Join(dir, "ohmypushbot.db") || cfg.Addr != "127.0.0.1:17874" {
		t.Fatal("unexpected systemd configuration")
	}
}

func TestLoadRejectsInvalidWebhookURLs(t *testing.T) {
	for _, tt := range []struct{ name, url string }{
		{"plain HTTP", "http://push.example.com"},
		{"missing host", "https:///webhook"},
		{"userinfo", "https://name:secret@push.example.com"},
		{"query", "https://push.example.com?token=secret"},
		{"fragment", "https://push.example.com#fragment"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("TELEGRAM_BOT_TOKEN", "123:abc")
			t.Setenv("WEBHOOK_ENABLED", "1")
			t.Setenv("PUSH_BASE_URL", tt.url)
			if _, err := Load(); err == nil {
				t.Fatal("expected webhook URL validation error")
			}
		})
	}
}
