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
	"github.com/dinhdkhoa/printbot/internal/layout"
	"github.com/dinhdkhoa/printbot/internal/render"
)

const (
	pollTimeoutSec   = 30
	printCallbackPfx = "print:"
	modeCallbackPfx  = "mode:"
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

	page1PNG, err := render.PreviewPNG(ctx, pdfBytes)
	if err != nil {
		_, _ = d.client.SendMessage(ctx, msg.Chat.ID, msg.MessageID, fmt.Sprintf("❌ Failed to render PDF preview: %v", err), nil)
		return fmt.Errorf("render preview: %w", err)
	}

	mode, err := layout.GuessModeWithPNG(pdfBytes, page1PNG)
	if err != nil {
		_, _ = d.client.SendMessage(ctx, msg.Chat.ID, msg.MessageID, fmt.Sprintf("❌ Failed to inspect PDF: %v", err), nil)
		return fmt.Errorf("guess mode: %w", err)
	}

	previewPNG := page1PNG
	var labelPDF []byte
	if mode == job.ModeLabel {
		labelPDF, err = layout.LayoutQuarterLabelWithPNG(ctx, pdfBytes, page1PNG)
		if err != nil {
			_, _ = d.client.SendMessage(ctx, msg.Chat.ID, msg.MessageID, fmt.Sprintf("❌ Failed to lay out label: %v", err), nil)
			return fmt.Errorf("layout label: %w", err)
		}
		previewPNG, err = render.PreviewPNG(ctx, labelPDF)
		if err != nil {
			_, _ = d.client.SendMessage(ctx, msg.Chat.ID, msg.MessageID, fmt.Sprintf("❌ Failed to render PDF preview: %v", err), nil)
			return fmt.Errorf("render label preview: %w", err)
		}
	}

	var userID int64
	if msg.From != nil {
		userID = msg.From.ID
	}
	fileName := doc.FileName
	if fileName == "" {
		fileName = "document.pdf"
	}

	pending, err := d.jobs.CreateWithMode(msg.Chat.ID, userID, fileName, mode, pdfBytes, labelPDF)
	if err != nil {
		return fmt.Errorf("create pending job: %w", err)
	}

	markup := buildJobMarkup(pending.ID, mode)
	caption := captionForMode(fileName, mode)
	sent, err := d.client.SendPhoto(ctx, msg.Chat.ID, msg.MessageID, previewPNG, "preview.png", caption, markup)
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
	switch {
	case strings.HasPrefix(cq.Data, printCallbackPfx):
		return d.handlePrintCallback(ctx, cq, strings.TrimPrefix(cq.Data, printCallbackPfx))
	case strings.HasPrefix(cq.Data, retryCallbackPfx):
		return d.handlePrintCallback(ctx, cq, strings.TrimPrefix(cq.Data, retryCallbackPfx))
	case strings.HasPrefix(cq.Data, modeCallbackPfx):
		return d.handleModeCallback(ctx, cq, strings.TrimPrefix(cq.Data, modeCallbackPfx))
	default:
		return nil
	}
}

func (d *Dispatcher) getActiveJobForCallback(ctx context.Context, cq *CallbackQuery, jobID string) (*job.Job, bool, error) {
	j, err := d.jobs.Get(jobID)
	if errors.Is(err, job.ErrExpired) || errors.Is(err, job.ErrNotFound) {
		return nil, false, d.client.AnswerCallbackQuery(ctx, cq.ID, "This print job has expired. Please send /print again.", true)
	}
	if err != nil {
		return nil, false, err
	}
	if j.Printed {
		return nil, false, d.client.AnswerCallbackQuery(ctx, cq.ID, "Already printed.", false)
	}
	return j, true, nil
}

func (d *Dispatcher) handlePrintCallback(ctx context.Context, cq *CallbackQuery, jobID string) error {
	j, ok, err := d.getActiveJobForCallback(ctx, cq, jobID)
	if !ok || err != nil {
		return err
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

func (d *Dispatcher) handleModeCallback(ctx context.Context, cq *CallbackQuery, payload string) error {
	modeStr, jobID, ok := strings.Cut(payload, ":")
	if !ok || jobID == "" {
		return nil
	}
	var targetMode job.Mode
	switch job.Mode(modeStr) {
	case job.ModeLabel:
		targetMode = job.ModeLabel
	case job.ModeA4:
		targetMode = job.ModeA4
	default:
		return nil
	}

	j, active, err := d.getActiveJobForCallback(ctx, cq, jobID)
	if !active || err != nil {
		return err
	}
	if j.Mode == targetMode {
		return d.client.AnswerCallbackQuery(ctx, cq.ID, "Already selected.", false)
	}

	var outputPDF []byte
	switch targetMode {
	case job.ModeLabel:
		if len(j.LabelPDFBytes) > 0 {
			outputPDF = j.LabelPDFBytes
		} else {
			outputPDF, err = layout.LayoutQuarterLabel(ctx, j.RawPDFBytes)
			if err != nil {
				_ = d.client.AnswerCallbackQuery(ctx, cq.ID, fmt.Sprintf("Failed to lay out label: %v", err), true)
				return fmt.Errorf("layout label for %s: %w", j.ID, err)
			}
		}
	case job.ModeA4:
		outputPDF = j.RawPDFBytes
	}

	previewPNG, err := render.PreviewPNG(ctx, outputPDF)
	if err != nil {
		_ = d.client.AnswerCallbackQuery(ctx, cq.ID, fmt.Sprintf("Failed to render preview: %v", err), true)
		return fmt.Errorf("render preview for %s: %w", j.ID, err)
	}

	if _, err := d.jobs.SetMode(j.ID, targetMode, outputPDF); err != nil {
		if errors.Is(err, job.ErrExpired) || errors.Is(err, job.ErrNotFound) {
			return d.client.AnswerCallbackQuery(ctx, cq.ID, "This print job has expired. Please send /print again.", true)
		}
		return err
	}

	msgID := j.PreviewMsgID
	if msgID == 0 && cq.Message != nil {
		msgID = cq.Message.MessageID
	}
	if _, err := d.client.EditMessageMedia(ctx, j.ChatID, msgID, previewPNG, "preview.png", captionForMode(j.FileName, targetMode), buildJobMarkup(j.ID, targetMode)); err != nil {
		return fmt.Errorf("edit preview media: %w", err)
	}

	label := "Switched to Full A4"
	if targetMode == job.ModeLabel {
		label = "Switched to ¼ Label"
	}
	return d.client.AnswerCallbackQuery(ctx, cq.ID, label, false)
}

func buildJobMarkup(jobID string, active job.Mode) *InlineKeyboardMarkup {
	labelText := "¼ Label"
	a4Text := "Full A4"
	if active == job.ModeLabel {
		labelText = "✓ " + labelText
	} else {
		a4Text = "✓ " + a4Text
	}
	return &InlineKeyboardMarkup{
		InlineKeyboard: [][]InlineKeyboardButton{
			{
				{
					Text:         labelText,
					CallbackData: modeCallbackPfx + string(job.ModeLabel) + ":" + jobID,
				},
				{
					Text:         a4Text,
					CallbackData: modeCallbackPfx + string(job.ModeA4) + ":" + jobID,
				},
			},
			{
				{
					Text:         "🖨 Print",
					CallbackData: printCallbackPfx + jobID,
				},
			},
		},
	}
}

func captionForMode(fileName string, mode job.Mode) string {
	if mode == job.ModeLabel {
		return fmt.Sprintf("📄 %s — ¼ Label", fileName)
	}
	return fmt.Sprintf("📄 %s — Full A4", fileName)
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
