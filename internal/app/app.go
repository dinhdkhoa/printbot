package app

import (
	"context"
	"fmt"
	"log"
	"net/http"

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

// Run wires config, Telegram bot, job store, and IPP client and runs until ctx is canceled.
func Run(ctx context.Context, cfg config.Config, httpClient *http.Client) error {
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	tg, err := bot.NewClient(cfg.TelegramAPIBase, cfg.BotToken, httpClient)
	if err != nil {
		return fmt.Errorf("init telegram client: %w", err)
	}

	printer, err := ipp.NewClient(cfg.PrinterURL, httpClient)
	if err != nil {
		return fmt.Errorf("init IPP client: %w", err)
	}

	store := job.NewStore(cfg.PendingTTL, nil)
	dispatcher := bot.NewDispatcher(tg, cfg.GroupID, store, printer, log.Default())
	return dispatcher.Run(ctx)
}
