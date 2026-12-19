package app

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"path/filepath"

	"github.com/dinhdkhoa/printbot/internal/bot"
	"github.com/dinhdkhoa/printbot/internal/config"
	"github.com/dinhdkhoa/printbot/internal/ipp"
	"github.com/dinhdkhoa/printbot/internal/job"
	"github.com/dinhdkhoa/printbot/internal/update"
)

// SelftestResult summarizes Telegram and IPP connectivity checks.
type SelftestResult struct {
	BotUsername  string
	PrinterName  string
	PrinterState string
	StateReasons []string
	Formats      []string
}

// Options customizes runtime dependencies for app.RunWithOptions (used by CLI and tests).
type Options struct {
	Version        string
	HTTPClient     *http.Client
	BinaryPath     string
	MarkerPath     string
	SelftestRunner update.SelftestRunner
	ExitFn         update.ExitFunc
}

// Selftest validates configuration, Telegram getMe, and IPP Get-Printer-Attributes.
func Selftest(ctx context.Context, cfg config.Config, httpClient *http.Client) (SelftestResult, error) {
	if err := cfg.Validate(); err != nil {
		return SelftestResult{}, fmt.Errorf("config validation: %w", err)
	}

	tg, err := bot.NewClient(cfg.TelegramAPIBase, cfg.BotToken, httpClient)
	if err != nil {
		return SelftestResult{}, fmt.Errorf("init telegram client: %w", err)
	}
	me, err := tg.GetMe(ctx)
	if err != nil {
		return SelftestResult{}, fmt.Errorf("telegram getMe: %w", err)
	}

	printer, err := ipp.NewClient(cfg.PrinterURL, httpClient)
	if err != nil {
		return SelftestResult{}, fmt.Errorf("init IPP client: %w", err)
	}
	attrs, err := printer.GetPrinterAttributes(ctx)
	if err != nil {
		return SelftestResult{}, fmt.Errorf("IPP Get-Printer-Attributes: %w", err)
	}

	return SelftestResult{
		BotUsername:  me.Username,
		PrinterName:  attrs.Name,
		PrinterState: attrs.StateString(),
		StateReasons: attrs.StateReasons,
		Formats:      attrs.DocumentFormatsSupported,
	}, nil
}

// Run wires config, Telegram bot, job store, and IPP client and runs until ctx is canceled.
func Run(ctx context.Context, cfg config.Config, httpClient *http.Client) error {
	return RunWithOptions(ctx, cfg, Options{HTTPClient: httpClient})
}

// RunWithOptions runs printbot with explicit runtime/updater options.
func RunWithOptions(ctx context.Context, cfg config.Config, opts Options) error {
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	tg, err := bot.NewClient(cfg.TelegramAPIBase, cfg.BotToken, opts.HTTPClient)
	if err != nil {
		return fmt.Errorf("init telegram client: %w", err)
	}

	printer, err := ipp.NewClient(cfg.PrinterURL, opts.HTTPClient)
	if err != nil {
		return fmt.Errorf("init IPP client: %w", err)
	}

	markerPath := opts.MarkerPath
	if markerPath == "" && cfg.StateDir != "" {
		markerPath = filepath.Join(cfg.StateDir, "update-marker")
	}

	updater, err := update.New(update.Options{
		Repo:           cfg.GitHubRepo,
		CurrentVersion: opts.Version,
		APIBase:        cfg.GitHubAPIBase,
		BinaryPath:     opts.BinaryPath,
		ConfigPath:     cfg.ConfigPath,
		SecretsPath:    cfg.SecretsPath,
		MarkerPath:     markerPath,
		HTTPClient:     opts.HTTPClient,
		SelftestRunner: opts.SelftestRunner,
		ExitFn:         opts.ExitFn,
	})
	if err != nil {
		return fmt.Errorf("init updater: %w", err)
	}

	store := job.NewStore(cfg.PendingTTL, nil)
	dispatcher := bot.NewDispatcher(tg, cfg.GroupID, store, printer, log.Default())
	dispatcher.SetUpdater(updater)
	return dispatcher.Run(ctx)
}
