package config_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dinhdkhoa/printbot/internal/config"
)

func TestLoadDefaultsAndSecretsFile(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "")

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	secretsPath := filepath.Join(dir, "secrets.env")

	if err := os.WriteFile(cfgPath, []byte(`
printer_url = "ipp://192.168.2.165/ipp/print"
group_id = -1001234567890
`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(secretsPath, []byte(`
# BotFather token
TELEGRAM_BOT_TOKEN="123456:ABC-DEF_test"
OTHER_VAR=ignored
`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, secretsPath)
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}

	if cfg.PrinterURL != "ipp://192.168.2.165/ipp/print" {
		t.Errorf("PrinterURL = %q, want ipp://192.168.2.165/ipp/print", cfg.PrinterURL)
	}
	if cfg.GroupID != -1001234567890 {
		t.Errorf("GroupID = %d, want -1001234567890", cfg.GroupID)
	}
	if cfg.PendingTTL != time.Hour {
		t.Errorf("PendingTTL = %v, want 1h", cfg.PendingTTL)
	}
	if cfg.PrintRetry != 2*time.Minute {
		t.Errorf("PrintRetry = %v, want 2m", cfg.PrintRetry)
	}
	if cfg.GitHubRepo != "dinhdkhoa/printbot" {
		t.Errorf("GitHubRepo = %q, want dinhdkhoa/printbot", cfg.GitHubRepo)
	}
	if cfg.GitHubAPIBase != "https://api.github.com" {
		t.Errorf("GitHubAPIBase = %q, want https://api.github.com", cfg.GitHubAPIBase)
	}
	if cfg.TelegramAPIBase != "https://api.telegram.org" {
		t.Errorf("TelegramAPIBase = %q, want https://api.telegram.org", cfg.TelegramAPIBase)
	}
	if cfg.ConfigPath != cfgPath || cfg.SecretsPath != secretsPath {
		t.Errorf("paths = (%q, %q), want (%q, %q)", cfg.ConfigPath, cfg.SecretsPath, cfgPath, secretsPath)
	}
	if cfg.BotToken != "123456:ABC-DEF_test" {
		t.Errorf("BotToken = %q, want 123456:ABC-DEF_test", cfg.BotToken)
	}
}

func TestLoadExplicitOverridesAndEnvToken(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "env-token-999")

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(`
printer_url = "http://127.0.0.1:6310/ipp/print"
group_id = -42
pending_ttl = "30m"
print_retry = "45s"
github_repo = "someone/fork"
github_api_base = "http://127.0.0.1:9090/"
telegram_api_base = "http://127.0.0.1:8080"
state_dir = "/var/lib/printbot"
`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, "")
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}

	if cfg.PendingTTL != 30*time.Minute {
		t.Errorf("PendingTTL = %v, want 30m", cfg.PendingTTL)
	}
	if cfg.PrintRetry != 45*time.Second {
		t.Errorf("PrintRetry = %v, want 45s", cfg.PrintRetry)
	}
	if cfg.GitHubRepo != "someone/fork" {
		t.Errorf("GitHubRepo = %q, want someone/fork", cfg.GitHubRepo)
	}
	if cfg.GitHubAPIBase != "http://127.0.0.1:9090" {
		t.Errorf("GitHubAPIBase = %q, want http://127.0.0.1:9090", cfg.GitHubAPIBase)
	}
	if cfg.TelegramAPIBase != "http://127.0.0.1:8080" {
		t.Errorf("TelegramAPIBase = %q, want http://127.0.0.1:8080", cfg.TelegramAPIBase)
	}
	if cfg.StateDir != "/var/lib/printbot" {
		t.Errorf("StateDir = %q, want /var/lib/printbot", cfg.StateDir)
	}
	if cfg.BotToken != "env-token-999" {
		t.Errorf("BotToken = %q, want env-token-999", cfg.BotToken)
	}
}

func TestLoadValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		toml    string
		secrets string
		envTok  string
	}{
		{
			name:   "missing printer_url",
			toml:   `group_id = -1001`,
			envTok: "tok",
		},
		{
			name: "invalid printer_url scheme",
			toml: `
printer_url = "ftp://192.168.2.165/ipp"
group_id = -1001
`,
			envTok: "tok",
		},
		{
			name:   "missing group_id",
			toml:   `printer_url = "ipp://192.168.2.165/ipp/print"`,
			envTok: "tok",
		},
		{
			name: "missing bot token",
			toml: `
printer_url = "ipp://192.168.2.165/ipp/print"
group_id = -1001
`,
		},
		{
			name: "invalid pending_ttl",
			toml: `
printer_url = "ipp://192.168.2.165/ipp/print"
group_id = -1001
pending_ttl = "notaduration"
`,
			envTok: "tok",
		},
		{
			name: "non-positive pending_ttl",
			toml: `
printer_url = "ipp://192.168.2.165/ipp/print"
group_id = -1001
pending_ttl = "0s"
`,
			envTok: "tok",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TELEGRAM_BOT_TOKEN", tc.envTok)
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "config.toml")
			if err := os.WriteFile(cfgPath, []byte(tc.toml), 0o644); err != nil {
				t.Fatal(err)
			}
			secretsPath := ""
			if tc.secrets != "" {
				secretsPath = filepath.Join(dir, "secrets.env")
				if err := os.WriteFile(secretsPath, []byte(tc.secrets), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := config.Load(cfgPath, secretsPath); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}
