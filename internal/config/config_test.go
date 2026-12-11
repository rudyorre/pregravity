package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidateFailClosedSecurity(t *testing.T) {
	cfg := Default()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default config should be valid: %v", err)
	}

	cfg.Telegram.Enabled = true
	cfg.Telegram.AllowedChatIDs = nil
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error when telegram is enabled without allowed_chat_ids")
	}
	cfg.Telegram.AllowedChatIDs = []int64{123456}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected valid telegram config with allowlist: %v", err)
	}
}

func TestSaveLoadAndBackwardsCompatIgnoresRemovedV1Fields(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	envPath := filepath.Join(dir, "env")

	// Simulate an existing v1 config containing legacy Gemini API and schedule fields.
	legacyJSON := `{
  "data_dir": "` + filepath.Join(dir, "data") + `",
  "timezone": "America/Los_Angeles",
  "model": "gemini-3-flash-preview",
  "schedules": [{"name":"morning-brief","cron":"0 9 * * 1-5","prompt":"nag","enabled":true}],
  "telegram": {"enabled": true, "allowed_chat_ids": [42], "backend": "agy"}
}`
	if err := os.WriteFile(cfgPath, []byte(legacyJSON), 0o600); err != nil {
		t.Fatalf("write legacy config: %v", err)
	}
	if err := os.WriteFile(envPath, []byte("PREGRAVITY_TELEGRAM_BOT_TOKEN=bot-token-test\n"), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	t.Setenv("PREGRAVITY_TELEGRAM_BOT_TOKEN", "")
	os.Unsetenv("PREGRAVITY_TELEGRAM_BOT_TOKEN")
	t.Cleanup(func() { os.Unsetenv("PREGRAVITY_TELEGRAM_BOT_TOKEN") })

	loaded, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("load legacy config: %v", err)
	}
	if loaded.Antigravity.Model != "gemini-4-hydrogen-medium" {
		t.Fatalf("got model %q, want gemini-4-hydrogen-medium", loaded.Antigravity.Model)
	}
	if loaded.TelegramBotToken != "bot-token-test" {
		t.Fatalf("got telegram token %q", loaded.TelegramBotToken)
	}
	if !loaded.Browser.Enabled {
		t.Fatal("expected browser.enabled to default true")
	}
}
