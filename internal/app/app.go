package app

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/dinhdkhoa/printbot/internal/bot"
	"github.com/dinhdkhoa/printbot/internal/config"
	"github.com/dinhdkhoa/printbot/internal/ipp"
	"github.com/dinhdkhoa/printbot/internal/job"
)

// SelftestResult summarizes Telegram and IPP connectivity checks.
type SelftestResult struct {
	BotUsername  string
	PrinterName  string
	PrinterState string
	StateReasons []string
	Formats      []string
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

// Options configures optional runtime dependencies for RunWithOptions.
type Options struct {
	Now    func() time.Time
	Sleep  func(context.Context, time.Duration) error
	Logger *log.Logger
}

// Run wires config, Telegram bot, job store, and IPP client and runs until ctx is canceled.
func Run(ctx context.Context, cfg config.Config, httpClient *http.Client) error {
	return RunWithOptions(ctx, cfg, httpClient, Options{})
}

// RunWithOptions wires config and dependencies with optional clock, sleep, and logger overrides.
func RunWithOptions(ctx context.Context, cfg config.Config, httpClient *http.Client, opts Options) error {
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	tg, err := bot.NewClient(cfg.TelegramAPIBase, cfg.BotToken, httpClient)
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
	printer, err := ipp.NewClient(cfg.PrinterURL, httpClient, ippOpts...)
	if err != nil {
		return fmt.Errorf("init IPP client: %w", err)
	}

	logger := opts.Logger
	if logger == nil {
		logger = log.Default()
	}

	store := job.NewStore(cfg.PendingTTL, opts.Now)
	dispatcher := bot.NewDispatcher(tg, cfg.GroupID, store, printer, logger)
	return dispatcher.Run(ctx)
}
