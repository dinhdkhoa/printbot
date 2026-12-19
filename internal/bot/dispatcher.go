package bot

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/dinhdkhoa/printbot/internal/ipp"
	"github.com/dinhdkhoa/printbot/internal/job"
	"github.com/dinhdkhoa/printbot/internal/render"
)

const (
	pollTimeoutSec   = 30
	printCallbackPfx = "print:"
	retryCallbackPfx = "retry:"
)

// Printer submits PDF jobs to an IPP printer.
type Printer interface {
	PrintJob(ctx context.Context, jobName string, pdfBytes []byte) (ipp.PrintResult, error)
}

// Dispatcher handles Telegram long polling and routes allowed-group /print flows.
type Dispatcher struct {
	client      *Client
	groupID     int64
	botUsername string
	jobs        *job.Store
	printer     Printer
	logger      *log.Logger
}

// NewDispatcher creates a bot dispatcher for a single allowed Telegram group.
func NewDispatcher(client *Client, groupID int64, jobs *job.Store, printer Printer, logger *log.Logger) *Dispatcher {
	if logger == nil {
		logger = log.Default()
	}
	return &Dispatcher{
		client:  client,
		groupID: groupID,
		jobs:    jobs,
		printer: printer,
		logger:  logger,
	}
}

// Run fetches bot identity and long-polls Telegram updates until ctx is canceled.
func (d *Dispatcher) Run(ctx context.Context) error {
	me, err := d.client.GetMe(ctx)
	if err != nil {
		return fmt.Errorf("telegram getMe: %w", err)
	}
	d.botUsername = me.Username

	var offset int64
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		updates, err := d.client.GetUpdates(ctx, offset, pollTimeoutSec)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			d.logger.Printf("getUpdates error: %v", err)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Second):
			}
			continue
		}
		for _, upd := range updates {
			if upd.UpdateID >= offset {
				offset = upd.UpdateID + 1
			}
			if err := d.HandleUpdate(ctx, upd); err != nil && ctx.Err() == nil {
				d.logger.Printf("handle update %d error: %v", upd.UpdateID, err)
			}
		}
	}
}

// HandleUpdate processes a single Telegram Update, ignoring unauthorized chats and non-/print messages.
func (d *Dispatcher) HandleUpdate(ctx context.Context, upd Update) error {
	if upd.Message != nil {
		return d.handleMessage(ctx, upd.Message)
	}
	if upd.CallbackQuery != nil {
		return d.handleCallback(ctx, upd.CallbackQuery)
	}
	return nil
}

func (d *Dispatcher) handleMessage(ctx context.Context, msg *Message) error {
	if msg.Chat.ID != d.groupID {
		return nil
	}

	doc, ok := extractPrintPDF(msg, d.botUsername)
	if !ok {
		return nil
	}

	fileMeta, err := d.client.GetFile(ctx, doc.FileID)
	if err != nil {
		return fmt.Errorf("getFile: %w", err)
	}
	pdfBytes, err := d.client.DownloadFile(ctx, fileMeta.FilePath)
	if err != nil {
		return fmt.Errorf("download PDF: %w", err)
	}

	pngBytes, err := render.PreviewPNG(ctx, pdfBytes)
	if err != nil {
		_, _ = d.client.SendMessage(ctx, msg.Chat.ID, msg.MessageID, fmt.Sprintf("❌ Failed to render PDF preview: %v", err), nil)
		return fmt.Errorf("render preview: %w", err)
	}

	var userID int64
	if msg.From != nil {
		userID = msg.From.ID
	}
	fileName := doc.FileName
	if fileName == "" {
		fileName = "document.pdf"
	}

	pending, err := d.jobs.Create(msg.Chat.ID, userID, fileName, pdfBytes)
	if err != nil {
		return fmt.Errorf("create pending job: %w", err)
	}

	markup := &InlineKeyboardMarkup{
		InlineKeyboard: [][]InlineKeyboardButton{
			{{
				Text:         "🖨 Print",
				CallbackData: printCallbackPfx + pending.ID,
			}},
		},
	}

	caption := fmt.Sprintf("📄 %s — Full A4", fileName)
	sent, err := d.client.SendPhoto(ctx, msg.Chat.ID, msg.MessageID, pngBytes, "preview.png", caption, markup)
	if err != nil {
		return fmt.Errorf("send preview photo: %w", err)
	}
	d.jobs.SetPreviewMsgID(pending.ID, sent.MessageID)
	return nil
}

func (d *Dispatcher) handleCallback(ctx context.Context, cq *CallbackQuery) error {
	if cq.Message == nil || cq.Message.Chat.ID != d.groupID {
		return nil
	}
	jobID, ok := parseJobCallback(cq.Data)
	if !ok {
		return nil
	}

	j, err := d.jobs.Get(jobID)
	if errors.Is(err, job.ErrExpired) || errors.Is(err, job.ErrNotFound) {
		return d.client.AnswerCallbackQuery(ctx, cq.ID, "This print job has expired. Please send /print again.", true)
	}
	if err != nil {
		return err
	}
	if j.Printed {
		return d.client.AnswerCallbackQuery(ctx, cq.ID, "Already printed.", false)
	}

	res, err := d.printer.PrintJob(ctx, j.FileName, j.PDFBytes)
	if err != nil {
		_ = d.client.AnswerCallbackQuery(ctx, cq.ID, "Print failed", true)
		retryMarkup := &InlineKeyboardMarkup{
			InlineKeyboard: [][]InlineKeyboardButton{
				{{
					Text:         "🔄 Retry",
					CallbackData: retryCallbackPfx + j.ID,
				}},
			},
		}
		_, _ = d.client.SendMessage(ctx, j.ChatID, j.PreviewMsgID, formatPrintError(err), retryMarkup)
		return fmt.Errorf("print job %s: %w", j.ID, err)
	}

	_ = d.jobs.MarkPrinted(j.ID)
	if err := d.client.AnswerCallbackQuery(ctx, cq.ID, "Printed!", false); err != nil {
		d.logger.Printf("answerCallbackQuery error: %v", err)
	}
	msg := "✅ Printed"
	if res.TonerLow {
		msg = "✅ Printed (⚠️ toner low)"
	}
	_, err = d.client.SendMessage(ctx, j.ChatID, j.PreviewMsgID, msg, nil)
	return err
}

func parseJobCallback(data string) (string, bool) {
	switch {
	case strings.HasPrefix(data, printCallbackPfx):
		return strings.TrimPrefix(data, printCallbackPfx), true
	case strings.HasPrefix(data, retryCallbackPfx):
		return strings.TrimPrefix(data, retryCallbackPfx), true
	default:
		return "", false
	}
}

func formatPrintError(err error) string {
	var pe *ipp.PrinterError
	if errors.As(err, &pe) && pe.Reason != "" {
		return "❌ " + pe.Reason
	}
	return fmt.Sprintf("❌ Print failed: %v", err)
}

func extractPrintPDF(msg *Message, botUsername string) (*Document, bool) {
	if msg.Document != nil && isPDF(msg.Document) && isPrintCommand(msg.Caption, botUsername) {
		return msg.Document, true
	}
	if msg.ReplyToMessage != nil && msg.ReplyToMessage.Document != nil && isPDF(msg.ReplyToMessage.Document) && isPrintCommand(msg.Text, botUsername) {
		return msg.ReplyToMessage.Document, true
	}
	return nil, false
}

func isPDF(doc *Document) bool {
	if doc == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(doc.MimeType), "application/pdf") {
		return true
	}
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(doc.FileName)), ".pdf")
}

func isPrintCommand(raw, botUsername string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n") {
		return false
	}
	if strings.EqualFold(trimmed, "/print") {
		return true
	}
	if botUsername != "" && strings.EqualFold(trimmed, "/print@"+botUsername) {
		return true
	}
	return false
}
