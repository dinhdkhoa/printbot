package config

import (
	"bufio"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

const (
	DefaultPendingTTL      = time.Hour
	DefaultPrintRetry      = 2 * time.Minute
	DefaultGitHubRepo      = "dinhdkhoa/printbot"
	DefaultGitHubAPIBase   = "https://api.github.com"
	DefaultTelegramAPIBase = "https://api.telegram.org"
)

// Config holds validated runtime configuration for printbot.
type Config struct {
	PrinterURL      string
	GroupID         int64
	PendingTTL      time.Duration
	PrintRetry      time.Duration
	GitHubRepo      string
	GitHubAPIBase   string
	TelegramAPIBase string
	StateDir        string
	BotToken        string
	ConfigPath      string
	SecretsPath     string
}

type rawConfig struct {
	PrinterURL      string  `toml:"printer_url"`
	GroupID         int64   `toml:"group_id"`
	PendingTTL      *string `toml:"pending_ttl"`
	PrintRetry      *string `toml:"print_retry"`
	GitHubRepo      string  `toml:"github_repo"`
	GitHubAPIBase   string  `toml:"github_api_base"`
	TelegramAPIBase string  `toml:"telegram_api_base"`
	StateDir        string  `toml:"state_dir"`
}

// Load reads TOML configuration from configPath and TELEGRAM_BOT_TOKEN from
// the environment or secretsPath.
func Load(configPath, secretsPath string) (Config, error) {
	if configPath == "" {
		return Config{}, errors.New("config path is required")
	}

	var raw rawConfig
	if _, err := toml.DecodeFile(configPath, &raw); err != nil {
		return Config{}, fmt.Errorf("decode config %s: %w", configPath, err)
	}

	cfg := Config{
		PrinterURL:      strings.TrimSpace(raw.PrinterURL),
		GroupID:         raw.GroupID,
		PendingTTL:      DefaultPendingTTL,
		PrintRetry:      DefaultPrintRetry,
		GitHubRepo:      strings.TrimSpace(raw.GitHubRepo),
		GitHubAPIBase:   strings.TrimSpace(raw.GitHubAPIBase),
		TelegramAPIBase: strings.TrimSpace(raw.TelegramAPIBase),
		StateDir:        strings.TrimSpace(raw.StateDir),
		ConfigPath:      configPath,
		SecretsPath:     secretsPath,
	}

	if cfg.GitHubRepo == "" {
		cfg.GitHubRepo = DefaultGitHubRepo
	}
	if cfg.GitHubAPIBase == "" {
		cfg.GitHubAPIBase = DefaultGitHubAPIBase
	} else {
		cfg.GitHubAPIBase = strings.TrimRight(cfg.GitHubAPIBase, "/")
	}
	if cfg.TelegramAPIBase == "" {
		cfg.TelegramAPIBase = DefaultTelegramAPIBase
	} else {
		cfg.TelegramAPIBase = strings.TrimRight(cfg.TelegramAPIBase, "/")
	}

	if raw.PendingTTL != nil {
		d, err := time.ParseDuration(strings.TrimSpace(*raw.PendingTTL))
		if err != nil {
			return Config{}, fmt.Errorf("invalid pending_ttl %q: %w", *raw.PendingTTL, err)
		}
		cfg.PendingTTL = d
	}

	if raw.PrintRetry != nil {
		d, err := time.ParseDuration(strings.TrimSpace(*raw.PrintRetry))
		if err != nil {
			return Config{}, fmt.Errorf("invalid print_retry %q: %w", *raw.PrintRetry, err)
		}
		cfg.PrintRetry = d
	}

	token, err := loadBotToken(secretsPath)
	if err != nil {
		return Config{}, err
	}
	cfg.BotToken = token

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks required fields and value constraints on Config.
func (c Config) Validate() error {
	if c.PrinterURL == "" {
		return errors.New("printer_url is required")
	}
	u, err := url.Parse(c.PrinterURL)
	if err != nil {
		return fmt.Errorf("invalid printer_url: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "ipp", "ipps", "http", "https":
	default:
		return fmt.Errorf("unsupported printer_url scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return errors.New("printer_url host is required")
	}

	if c.GroupID == 0 {
		return errors.New("group_id is required and must be non-zero")
	}
	if c.PendingTTL <= 0 {
		return errors.New("pending_ttl must be positive")
	}
	if c.PrintRetry < 0 {
		return errors.New("print_retry must be non-negative")
	}
	if c.GitHubRepo == "" {
		return errors.New("github_repo is required")
	}
	if c.TelegramAPIBase == "" {
		return errors.New("telegram_api_base is required")
	}
	if c.BotToken == "" {
		return errors.New("TELEGRAM_BOT_TOKEN is required")
	}
	return nil
}

func loadBotToken(secretsPath string) (string, error) {
	if envTok := strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN")); envTok != "" {
		return envTok, nil
	}
	if secretsPath == "" {
		return "", errors.New("TELEGRAM_BOT_TOKEN not set and no secrets file provided")
	}
	vals, err := parseEnvFile(secretsPath)
	if err != nil {
		return "", fmt.Errorf("read secrets file %s: %w", secretsPath, err)
	}
	tok := strings.TrimSpace(vals["TELEGRAM_BOT_TOKEN"])
	if tok == "" {
		return "", fmt.Errorf("TELEGRAM_BOT_TOKEN missing in %s", secretsPath)
	}
	return tok, nil
}

func parseEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	out := make(map[string]string)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		out[k] = v
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
