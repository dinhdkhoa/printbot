package app

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"time"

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

// Options configures optional runtime and updater dependencies for RunWithOptions.
type Options struct {
	Version        string
	HTTPClient     *http.Client
	BinaryPath     string
	MarkerPath     string
	SelftestRunner update.SelftestRunner
	ExitFn         update.ExitFunc
	Now            func() time.Time
	Sleep          func(context.Context, time.Duration) error
	AlbumWait      time.Duration
	Logger         *log.Logger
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
	return RunWithOptions(ctx, cfg, httpClient, Options{})
}

// RunWithOptions wires config and dependencies with optional runtime and updater overrides.
func RunWithOptions(ctx context.Context, cfg config.Config, httpClient *http.Client, opts Options) error {
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	hc := opts.HTTPClient
	if hc == nil {
		hc = httpClient
	}

	tg, err := bot.NewClient(cfg.TelegramAPIBase, cfg.BotToken, hc)
	if err != nil {
		return fmt.Errorf("init telegram client: %w", err)
	}

	ippOpts := []ipp.Option{ipp.WithRetryTimeout(cfg.PrintRetry)}
	if opts.Now != nil {
		ippOpts = append(ippOpts, ipp.WithClock(opts.Now))
	}
	if opts.Sleep != nil {
		ippOpts = append(ippOpts, ipp.WithSleep(opts.Sleep))
	}
	printer, err := ipp.NewClient(cfg.PrinterURL, hc, ippOpts...)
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
		HTTPClient:     hc,
		SelftestRunner: opts.SelftestRunner,
		ExitFn:         opts.ExitFn,
	})
	if err != nil {
		return fmt.Errorf("init updater: %w", err)
	}

	logger := opts.Logger
	if logger == nil {
		logger = log.Default()
	}

	probeCtx, probeCancel := context.WithTimeout(ctx, 3*time.Second)
	if attrs, err := printer.GetPrinterAttributes(probeCtx); err != nil {
		logger.Printf("startup printer probe (%s): %v", cfg.PrinterURL, err)
	} else {
		logger.Printf("startup printer probe: %q state=%s formats=%s", attrs.Name, attrs.StateString(), strings.Join(attrs.DocumentFormatsSupported, ","))
	}
	probeCancel()

	store := job.NewStore(cfg.PendingTTL, opts.Now)
	dispatcher := bot.NewDispatcher(tg, cfg.GroupID, store, printer, logger)
	dispatcher.SetUpdater(updater)
	if cfg.PendingTTL > 0 {
		dispatcher.SetPendingTTL(cfg.PendingTTL)
	}
	if opts.Now != nil {
		dispatcher.SetClock(opts.Now)
	}
	if opts.AlbumWait > 0 {
		dispatcher.SetAlbumWait(opts.AlbumWait)
	}
	return dispatcher.Run(ctx)
}
