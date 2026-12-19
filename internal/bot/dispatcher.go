package bot

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dinhdkhoa/printbot/internal/ipp"
	"github.com/dinhdkhoa/printbot/internal/job"
	"github.com/dinhdkhoa/printbot/internal/layout"
	"github.com/dinhdkhoa/printbot/internal/render"
	"github.com/dinhdkhoa/printbot/internal/update"
)

const (
	pollTimeoutSec     = 30
	defaultAlbumWait   = 2 * time.Second
	printCallbackPfx   = "print:"
	modeCallbackPfx    = "mode:"
	copiesCallbackPfx  = "copies:"
	duplexCallbackPfx  = "duplex:"
	retryCallbackPfx   = "retry:"
	updateCallbackPfx  = "update:"
	lowResPhotoWarning = "⚠️ Sent as photo — barcode may blur. Resend as File for best quality."
	minBarcodeLongPx   = 1200
	minBarcodeShortPx  = 800
)

const helpGuideText = `🖨 printbot — Help

How to print:
• Single file: Send a PDF or image with /print in the caption
• Earlier message: Reply /print to any PDF, photo, or album
• Album: Send up to 10 files/images with /print in the caption

Inline buttons:
• ¼ Label / Full A4 — Switch layout mode (100% scale ¼-A4 label vs Full A4)
• Copies / Double-sided — Adjust Full A4 print options
• 🖨 Print — Send the job to the printer
• 🔄 Retry — Retry if the printer was busy or had an error

Admin commands:
• /update — Check for a new release and update (group admins only)`

// Printer submits PDF jobs to an IPP printer.
type Printer interface {
	PrintJobWithOptions(ctx context.Context, jobName string, pdfBytes []byte, opts ipp.PrintOptions) (ipp.PrintResult, error)
}

type pendingAlbum struct {
	chatID       int64
	userID       int64
	replyMsgID   int
	mediaGroupID string
	resetCh      chan struct{}
}

// Dispatcher handles Telegram long polling and routes allowed-group commands and callbacks.
type Dispatcher struct {
	client      *Client
	groupID     int64
	botUsername string
	jobs        *job.Store
	mediaIdx    *mediaIndex
	printer     Printer
	updater     *update.Updater
	logger      *log.Logger

	mu             sync.Mutex
	albumWait      time.Duration
	pendingAlbums  map[string]*pendingAlbum
	wg             sync.WaitGroup
	inRunLoop      bool
	pendingRestart bool
	updating       bool
}

// NewDispatcher creates a bot dispatcher for a single allowed Telegram group.
func NewDispatcher(client *Client, groupID int64, jobs *job.Store, printer Printer, logger *log.Logger) *Dispatcher {
	if logger == nil {
		logger = log.Default()
	}
	return &Dispatcher{
		client:        client,
		groupID:       groupID,
		jobs:          jobs,
		mediaIdx:      newMediaIndex(defaultMediaTTL, nil),
		printer:       printer,
		logger:        logger,
		albumWait:     defaultAlbumWait,
		pendingAlbums: make(map[string]*pendingAlbum),
	}
}

// SetUpdater attaches a self-updater for /update and post-restart notifications.
func (d *Dispatcher) SetUpdater(u *update.Updater) {
	d.updater = u
}

// SetAlbumWait overrides the settle delay used to gather sibling items of an album.
func (d *Dispatcher) SetAlbumWait(wait time.Duration) {
	if wait < 0 {
		wait = 0
	}
	d.mu.Lock()
	d.albumWait = wait
	d.mu.Unlock()
}

// SetPendingTTL configures the retention TTL for the in-memory media & album index.
func (d *Dispatcher) SetPendingTTL(ttl time.Duration) {
	d.mediaIdx.setTTL(ttl)
}

// SetClock configures the clock function used by the in-memory media & album index.
func (d *Dispatcher) SetClock(nowFn func() time.Time) {
	d.mediaIdx.setClock(nowFn)
}

// Wait blocks until all in-flight asynchronous album gatherers have finished.
func (d *Dispatcher) Wait() {
	d.wg.Wait()
}

// Run fetches bot identity, sends any pending post-update confirmation, and long-polls Telegram updates.
func (d *Dispatcher) Run(ctx context.Context) error {
	me, err := d.client.GetMe(ctx)
	if err != nil {
		return fmt.Errorf("telegram getMe: %w", err)
	}
	d.botUsername = me.Username

	if err := d.notifyIfUpdated(ctx); err != nil {
		d.logger.Printf("post-update notification error: %v", err)
	}

	runCtx, cancelRun := context.WithCancel(ctx)

	d.mu.Lock()
	d.inRunLoop = true
	d.pendingRestart = false
	d.mu.Unlock()
	defer func() {
		cancelRun()
		d.wg.Wait()
		d.mu.Lock()
		d.inRunLoop = false
		d.mu.Unlock()
	}()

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
			if err := d.HandleUpdate(runCtx, upd); err != nil && ctx.Err() == nil {
				d.logger.Printf("handle update %d error: %v", upd.UpdateID, err)
			}
			if d.consumeRestartRequested() {
				if offset > 0 {
					confirmCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
					_, _ = d.client.GetUpdates(confirmCtx, offset, 0)
					cancel()
				}
				d.updater.TriggerRestart()
				return nil
			}
		}
	}
}

func (d *Dispatcher) notifyIfUpdated(ctx context.Context) error {
	if d.updater == nil {
		return nil
	}
	ver, ok, err := d.updater.ReadMarker()
	if err != nil {
		return fmt.Errorf("read update marker: %w", err)
	}
	if !ok {
		return nil
	}
	if _, err := d.client.SendMessage(ctx, d.groupID, 0, fmt.Sprintf("✅ Updated to %s", ver), nil); err != nil {
		return fmt.Errorf("send post-update confirmation: %w", err)
	}
	return d.updater.ClearMarker()
}

func (d *Dispatcher) requestRestart() {
	d.mu.Lock()
	inLoop := d.inRunLoop
	if inLoop {
		d.pendingRestart = true
	}
	d.mu.Unlock()
	if !inLoop && d.updater != nil {
		d.updater.TriggerRestart()
	}
}

func (d *Dispatcher) consumeRestartRequested() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.pendingRestart {
		return false
	}
	d.pendingRestart = false
	return true
}

// HandleUpdate processes a single Telegram Update, ignoring unauthorized chats and non-command messages.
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

	if isBotCommand(msg.Text, "help", d.botUsername) {
		_, err := d.client.SendMessage(ctx, msg.Chat.ID, msg.MessageID, helpGuideText, nil)
		return err
	}
	if isBotCommand(msg.Text, "update", d.botUsername) {
		return d.handleUpdateCommand(ctx, msg)
	}

	in, hasMedia := mediaFromMessage(msg)
	if hasMedia {
		d.mediaIdx.record(msg, in)
		if msg.MediaGroupID != "" {
			d.resetPendingAlbum(msg.MediaGroupID)
		}
	}

	var userID int64
	if msg.From != nil {
		userID = msg.From.ID
	}

	if isBotCommand(msg.Caption, "print", d.botUsername) && hasMedia {
		if msg.MediaGroupID != "" {
			d.triggerAlbumPrint(ctx, msg, userID)
			return nil
		}
		item := itemFromInput(msg.MessageID, "", in)
		return d.processBatch(ctx, msg.Chat.ID, userID, msg.MessageID, []cachedMediaItem{item})
	}

	if msg.ReplyToMessage != nil && isBotCommand(msg.Text, "print", d.botUsername) {
		items := d.mediaIdx.resolveReply(msg.ReplyToMessage)
		if len(items) == 0 {
			return nil
		}
		return d.processBatch(ctx, msg.Chat.ID, userID, msg.MessageID, items)
	}

	return nil
}

func (d *Dispatcher) resetPendingAlbum(mediaGroupID string) {
	d.mu.Lock()
	pa := d.pendingAlbums[mediaGroupID]
	d.mu.Unlock()
	if pa != nil {
		select {
		case pa.resetCh <- struct{}{}:
		default:
		}
	}
}

func (d *Dispatcher) triggerAlbumPrint(ctx context.Context, msg *Message, userID int64) {
	d.mu.Lock()
	if pa, exists := d.pendingAlbums[msg.MediaGroupID]; exists {
		d.mu.Unlock()
		select {
		case pa.resetCh <- struct{}{}:
		default:
		}
		return
	}
	pa := &pendingAlbum{
		chatID:       msg.Chat.ID,
		userID:       userID,
		replyMsgID:   msg.MessageID,
		mediaGroupID: msg.MediaGroupID,
		resetCh:      make(chan struct{}, 1),
	}
	wait := d.albumWait
	d.pendingAlbums[msg.MediaGroupID] = pa
	d.wg.Add(1)
	d.mu.Unlock()

	go d.waitAndProcessAlbum(ctx, pa, wait)
}

func (d *Dispatcher) removePendingAlbum(mediaGroupID string, pa *pendingAlbum) {
	d.mu.Lock()
	if cur, ok := d.pendingAlbums[mediaGroupID]; ok && cur == pa {
		delete(d.pendingAlbums, mediaGroupID)
	}
	d.mu.Unlock()
}

func (d *Dispatcher) waitAndProcessAlbum(ctx context.Context, pa *pendingAlbum, wait time.Duration) {
	defer d.wg.Done()
	timer := time.NewTimer(wait)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			d.removePendingAlbum(pa.mediaGroupID, pa)
			return
		case <-pa.resetCh:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(wait)
		case <-timer.C:
			d.removePendingAlbum(pa.mediaGroupID, pa)
			items := d.mediaIdx.getGroup(pa.mediaGroupID)
			if len(items) == 0 {
				return
			}
			if err := d.processBatch(ctx, pa.chatID, pa.userID, pa.replyMsgID, items); err != nil && ctx.Err() == nil {
				d.logger.Printf("process album %s error: %v", pa.mediaGroupID, err)
			}
			return
		}
	}
}

func (d *Dispatcher) processBatch(ctx context.Context, chatID, userID int64, replyMsgID int, items []cachedMediaItem) error {
	if len(items) == 0 {
		return nil
	}
	if len(items) == 1 {
		return d.processSingleItem(ctx, chatID, userID, replyMsgID, items[0])
	}
	return d.processAlbumItems(ctx, chatID, userID, replyMsgID, items)
}

func (d *Dispatcher) downloadMediaItem(ctx context.Context, item cachedMediaItem) ([]byte, error) {
	fileMeta, err := d.client.GetFile(ctx, item.fileID)
	if err != nil {
		return nil, fmt.Errorf("getFile: %w", err)
	}
	rawBytes, err := d.client.DownloadFile(ctx, fileMeta.FilePath)
	if err != nil {
		return nil, fmt.Errorf("download media: %w", err)
	}
	return rawBytes, nil
}

func (d *Dispatcher) processSingleItem(ctx context.Context, chatID, userID int64, replyMsgID int, item cachedMediaItem) error {
	rawBytes, err := d.downloadMediaItem(ctx, item)
	if err != nil {
		return err
	}

	var (
		params     job.CreateParams
		previewPNG []byte
	)
	if item.isImage {
		in := printInput{
			fileID:            item.fileID,
			fileName:          item.fileName,
			mimeType:          item.mimeType,
			isImage:           true,
			isCompressedPhoto: item.isCompressedPhoto,
			photoWidth:        item.photoWidth,
			photoHeight:       item.photoHeight,
		}
		params, previewPNG, err = d.prepareImageJob(ctx, chatID, userID, replyMsgID, in, rawBytes)
	} else {
		params, previewPNG, err = d.preparePDFJob(ctx, chatID, userID, replyMsgID, item.fileName, rawBytes)
	}
	if err != nil {
		return err
	}
	return d.publishPendingJob(ctx, chatID, replyMsgID, params, previewPNG)
}

func (d *Dispatcher) processAlbumItems(ctx context.Context, chatID, userID int64, replyMsgID int, items []cachedMediaItem) error {
	if len(items) > maxAlbumItems {
		items = items[:maxAlbumItems]
	}

	batchItems := make([]job.BatchItem, 0, len(items))
	page1PNGs := make([][]byte, 0, len(items))
	a4PDFs := make([][]byte, 0, len(items))
	var (
		labelVotes int
		lowRes     bool
	)

	for _, item := range items {
		rawBytes, err := d.downloadMediaItem(ctx, item)
		if err != nil {
			_, _ = d.client.SendMessage(ctx, chatID, replyMsgID, fmt.Sprintf("❌ Failed to download %s: %v", item.fileName, err), nil)
			return err
		}

		batchItems = append(batchItems, job.BatchItem{
			FileName: item.fileName,
			RawBytes: rawBytes,
			IsImage:  item.isImage,
		})

		if item.isImage {
			page1PNGs = append(page1PNGs, nil)
			norm, err := layout.DecodeImage(rawBytes)
			if err != nil {
				_, _ = d.client.SendMessage(ctx, chatID, replyMsgID, fmt.Sprintf("❌ Failed to decode image %s: %v", item.fileName, err), nil)
				return fmt.Errorf("decode image %s: %w", item.fileName, err)
			}
			a4PDF, err := norm.ToA4PDF()
			if err != nil {
				_, _ = d.client.SendMessage(ctx, chatID, replyMsgID, fmt.Sprintf("❌ Failed to prepare image %s: %v", item.fileName, err), nil)
				return fmt.Errorf("image to A4 PDF %s: %w", item.fileName, err)
			}
			a4PDFs = append(a4PDFs, a4PDF)
			if norm.GuessMode() == job.ModeLabel {
				labelVotes++
			}
			if item.isCompressedPhoto && isLowResPhoto(item.photoWidth, item.photoHeight, norm.Width, norm.Height) {
				lowRes = true
			}
			continue
		}

		a4PDFs = append(a4PDFs, rawBytes)
		p1PNG, err := render.PreviewPNG(ctx, rawBytes)
		if err != nil {
			_, _ = d.client.SendMessage(ctx, chatID, replyMsgID, fmt.Sprintf("❌ Failed to render PDF %s: %v", item.fileName, err), nil)
			return fmt.Errorf("render preview %s: %w", item.fileName, err)
		}
		page1PNGs = append(page1PNGs, p1PNG)
		m, err := layout.GuessModeWithPNG(rawBytes, p1PNG)
		if err != nil {
			_, _ = d.client.SendMessage(ctx, chatID, replyMsgID, fmt.Sprintf("❌ Failed to inspect PDF %s: %v", item.fileName, err), nil)
			return fmt.Errorf("guess mode %s: %w", item.fileName, err)
		}
		if m == job.ModeLabel {
			labelVotes++
		}
	}

	rawMergedPDF, err := layout.MergePDFs(a4PDFs)
	if err != nil {
		_, _ = d.client.SendMessage(ctx, chatID, replyMsgID, fmt.Sprintf("❌ Failed to combine album PDFs: %v", err), nil)
		return fmt.Errorf("merge album PDFs: %w", err)
	}

	mode := job.ModeA4
	if labelVotes*2 >= len(items) {
		mode = job.ModeLabel
	}

	var (
		labelPDF   []byte
		previewPDF = rawMergedPDF
	)
	if mode == job.ModeLabel {
		labelPDF, err = layoutBatchQuarterLabels(ctx, batchItems, page1PNGs)
		if err != nil {
			_, _ = d.client.SendMessage(ctx, chatID, replyMsgID, fmt.Sprintf("❌ Failed to lay out album labels: %v", err), nil)
			return fmt.Errorf("layout album labels: %w", err)
		}
		previewPDF = labelPDF
	}

	previewPNG, err := render.PreviewAllPagesPNG(ctx, previewPDF)
	if err != nil {
		_, _ = d.client.SendMessage(ctx, chatID, replyMsgID, fmt.Sprintf("❌ Failed to render album preview: %v", err), nil)
		return fmt.Errorf("render album preview: %w", err)
	}

	params := job.CreateParams{
		ChatID:        chatID,
		UserID:        userID,
		FileName:      fmt.Sprintf("Album (%d items)", len(items)),
		Mode:          mode,
		LowResPhoto:   lowRes,
		BatchItems:    batchItems,
		RawPDFBytes:   rawMergedPDF,
		LabelPDFBytes: labelPDF,
	}
	return d.publishPendingJob(ctx, chatID, replyMsgID, params, previewPNG)
}

func (d *Dispatcher) publishPendingJob(ctx context.Context, chatID int64, replyMsgID int, params job.CreateParams, previewPNG []byte) error {
	pending, err := d.jobs.CreateWithParams(params)
	if err != nil {
		return fmt.Errorf("create pending job: %w", err)
	}

	markup := buildJobMarkup(pending)
	caption := captionForJob(pending)
	sent, err := d.client.SendPhoto(ctx, chatID, replyMsgID, previewPNG, "preview.png", caption, markup)
	if err != nil {
		return fmt.Errorf("send preview photo: %w", err)
	}
	d.jobs.SetPreviewMsgID(pending.ID, sent.MessageID)
	return nil
}

func layoutBatchQuarterLabels(ctx context.Context, items []job.BatchItem, page1PNGs [][]byte) ([]byte, error) {
	labels := make([]layout.PreparedLabel, 0, len(items))
	for i, item := range items {
		if item.IsImage {
			lbl, err := layout.PrepareImageForLabel(item.RawBytes)
			if err != nil {
				return nil, fmt.Errorf("prepare image %s: %w", item.FileName, err)
			}
			labels = append(labels, lbl)
			continue
		}
		var page1PNG []byte
		if i < len(page1PNGs) {
			page1PNG = page1PNGs[i]
		}
		pdfLabels, err := layout.PrepareLabelPages(ctx, item.RawBytes, page1PNG)
		if err != nil {
			return nil, fmt.Errorf("prepare PDF %s: %w", item.FileName, err)
		}
		labels = append(labels, pdfLabels...)
	}
	return layout.BuildLabelSheets(labels)
}

func (d *Dispatcher) preparePDFJob(ctx context.Context, chatID, userID int64, replyMsgID int, fileName string, pdfBytes []byte) (job.CreateParams, []byte, error) {
	page1PNG, err := render.PreviewPNG(ctx, pdfBytes)
	if err != nil {
		_, _ = d.client.SendMessage(ctx, chatID, replyMsgID, fmt.Sprintf("❌ Failed to render PDF preview: %v", err), nil)
		return job.CreateParams{}, nil, fmt.Errorf("render preview: %w", err)
	}

	mode, err := layout.GuessModeWithPNG(pdfBytes, page1PNG)
	if err != nil {
		_, _ = d.client.SendMessage(ctx, chatID, replyMsgID, fmt.Sprintf("❌ Failed to inspect PDF: %v", err), nil)
		return job.CreateParams{}, nil, fmt.Errorf("guess mode: %w", err)
	}

	previewPNG := page1PNG
	var labelPDF []byte
	if mode == job.ModeLabel {
		labelPDF, err = layout.LayoutQuarterLabelWithPNG(ctx, pdfBytes, page1PNG)
		if err != nil {
			_, _ = d.client.SendMessage(ctx, chatID, replyMsgID, fmt.Sprintf("❌ Failed to lay out label: %v", err), nil)
			return job.CreateParams{}, nil, fmt.Errorf("layout label: %w", err)
		}
		previewPNG, err = render.PreviewAllPagesPNG(ctx, labelPDF)
		if err != nil {
			_, _ = d.client.SendMessage(ctx, chatID, replyMsgID, fmt.Sprintf("❌ Failed to render PDF preview: %v", err), nil)
			return job.CreateParams{}, nil, fmt.Errorf("render label preview: %w", err)
		}
	} else {
		previewPNG, err = render.PreviewAllPagesPNG(ctx, pdfBytes)
		if err != nil {
			_, _ = d.client.SendMessage(ctx, chatID, replyMsgID, fmt.Sprintf("❌ Failed to render PDF preview: %v", err), nil)
			return job.CreateParams{}, nil, fmt.Errorf("render PDF preview: %w", err)
		}
	}

	return job.CreateParams{
		ChatID:        chatID,
		UserID:        userID,
		FileName:      fileName,
		Mode:          mode,
		RawPDFBytes:   pdfBytes,
		LabelPDFBytes: labelPDF,
	}, previewPNG, nil
}

func (d *Dispatcher) prepareImageJob(ctx context.Context, chatID, userID int64, replyMsgID int, input printInput, imgBytes []byte) (job.CreateParams, []byte, error) {
	norm, err := layout.DecodeImage(imgBytes)
	if err != nil {
		_, _ = d.client.SendMessage(ctx, chatID, replyMsgID, fmt.Sprintf("❌ Failed to decode image: %v", err), nil)
		return job.CreateParams{}, nil, fmt.Errorf("decode image: %w", err)
	}

	a4PDF, err := norm.ToA4PDF()
	if err != nil {
		_, _ = d.client.SendMessage(ctx, chatID, replyMsgID, fmt.Sprintf("❌ Failed to prepare image: %v", err), nil)
		return job.CreateParams{}, nil, fmt.Errorf("image to A4 PDF: %w", err)
	}

	mode := norm.GuessMode()
	var (
		labelPDF   []byte
		previewPDF = a4PDF
	)
	if mode == job.ModeLabel {
		lbl, err := norm.PrepareForLabel()
		if err != nil {
			_, _ = d.client.SendMessage(ctx, chatID, replyMsgID, fmt.Sprintf("❌ Failed to lay out label: %v", err), nil)
			return job.CreateParams{}, nil, fmt.Errorf("prepare image label: %w", err)
		}
		labelPDF, err = layout.BuildLabelSheets([]layout.PreparedLabel{lbl})
		if err != nil {
			_, _ = d.client.SendMessage(ctx, chatID, replyMsgID, fmt.Sprintf("❌ Failed to lay out label: %v", err), nil)
			return job.CreateParams{}, nil, fmt.Errorf("layout image label: %w", err)
		}
		previewPDF = labelPDF
	}

	previewPNG, err := render.PreviewPNG(ctx, previewPDF)
	if err != nil {
		_, _ = d.client.SendMessage(ctx, chatID, replyMsgID, fmt.Sprintf("❌ Failed to render preview: %v", err), nil)
		return job.CreateParams{}, nil, fmt.Errorf("render image preview: %w", err)
	}

	lowRes := input.isCompressedPhoto && isLowResPhoto(input.photoWidth, input.photoHeight, norm.Width, norm.Height)

	return job.CreateParams{
		ChatID:           chatID,
		UserID:           userID,
		FileName:         input.fileName,
		Mode:             mode,
		LowResPhoto:      lowRes,
		SourceImageBytes: imgBytes,
		RawPDFBytes:      a4PDF,
		LabelPDFBytes:    labelPDF,
	}, previewPNG, nil
}

func (d *Dispatcher) handleUpdateCommand(ctx context.Context, msg *Message) error {
	if d.updater == nil {
		_, err := d.client.SendMessage(ctx, msg.Chat.ID, msg.MessageID, "⚠️ Self-update is not configured.", nil)
		return err
	}

	isAdmin, err := d.isGroupAdmin(ctx, msg.From)
	if err != nil {
		_, _ = d.client.SendMessage(ctx, msg.Chat.ID, msg.MessageID, fmt.Sprintf("❌ Failed to verify permissions: %v", err), nil)
		return err
	}
	if !isAdmin {
		_, err := d.client.SendMessage(ctx, msg.Chat.ID, msg.MessageID, "⛔ Only group administrators can run /update.", nil)
		return err
	}

	check, err := d.updater.CheckLatest(ctx)
	if err != nil {
		_, _ = d.client.SendMessage(ctx, msg.Chat.ID, msg.MessageID, fmt.Sprintf("❌ Update check failed: %v", err), nil)
		return err
	}
	if !check.UpdateAvailable {
		_, err := d.client.SendMessage(ctx, msg.Chat.ID, msg.MessageID, fmt.Sprintf("✅ Up to date (%s)", check.CurrentVersion), nil)
		return err
	}

	markup := &InlineKeyboardMarkup{
		InlineKeyboard: [][]InlineKeyboardButton{
			{{
				Text:         "⬆️ Update",
				CallbackData: updateCallbackPfx + check.LatestVersion,
			}},
		},
	}
	text := fmt.Sprintf("Current %s → latest %s", check.CurrentVersion, check.LatestVersion)
	_, err = d.client.SendMessage(ctx, msg.Chat.ID, msg.MessageID, text, markup)
	return err
}

func (d *Dispatcher) isGroupAdmin(ctx context.Context, user *User) (bool, error) {
	if user == nil || user.ID == 0 {
		return false, nil
	}
	member, err := d.client.GetChatMember(ctx, d.groupID, user.ID)
	if err != nil {
		return false, fmt.Errorf("getChatMember: %w", err)
	}
	switch strings.ToLower(strings.TrimSpace(member.Status)) {
	case "creator", "administrator":
		return true, nil
	default:
		return false, nil
	}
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
	case strings.HasPrefix(cq.Data, copiesCallbackPfx):
		return d.handleCopiesCallback(ctx, cq, strings.TrimPrefix(cq.Data, copiesCallbackPfx))
	case strings.HasPrefix(cq.Data, duplexCallbackPfx):
		return d.handleDuplexCallback(ctx, cq, strings.TrimPrefix(cq.Data, duplexCallbackPfx))
	case strings.HasPrefix(cq.Data, updateCallbackPfx):
		return d.handleUpdateCallback(ctx, cq)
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

	opts := ipp.PrintOptions{Copies: 1, Duplex: false}
	if j.Mode == job.ModeA4 {
		if j.Copies >= 1 {
			opts.Copies = j.Copies
		}
		opts.Duplex = j.Duplex
	}
	res, err := d.printer.PrintJobWithOptions(ctx, j.FileName, j.PDFBytes, opts)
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
		} else if len(j.BatchItems) > 0 {
			outputPDF, err = layoutBatchQuarterLabels(ctx, j.BatchItems, nil)
			if err != nil {
				_ = d.client.AnswerCallbackQuery(ctx, cq.ID, fmt.Sprintf("Failed to lay out label: %v", err), true)
				return fmt.Errorf("layout batch labels for %s: %w", j.ID, err)
			}
		} else if len(j.SourceImageBytes) > 0 {
			outputPDF, err = layout.ImageToLabelPDF(ctx, j.SourceImageBytes)
			if err != nil {
				_ = d.client.AnswerCallbackQuery(ctx, cq.ID, fmt.Sprintf("Failed to lay out label: %v", err), true)
				return fmt.Errorf("layout image label for %s: %w", j.ID, err)
			}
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

	previewPNG, err := render.PreviewAllPagesPNG(ctx, outputPDF)
	if err != nil {
		_ = d.client.AnswerCallbackQuery(ctx, cq.ID, fmt.Sprintf("Failed to render preview: %v", err), true)
		return fmt.Errorf("render preview for %s: %w", j.ID, err)
	}

	updated, err := d.jobs.SetMode(j.ID, targetMode, outputPDF)
	if err != nil {
		if errors.Is(err, job.ErrExpired) || errors.Is(err, job.ErrNotFound) {
			return d.client.AnswerCallbackQuery(ctx, cq.ID, "This print job has expired. Please send /print again.", true)
		}
		return err
	}

	msgID := previewMessageID(updated, cq)
	if _, err := d.client.EditMessageMedia(ctx, updated.ChatID, msgID, previewPNG, "preview.png", captionForJob(updated), buildJobMarkup(updated)); err != nil {
		return fmt.Errorf("edit preview media: %w", err)
	}

	label := "Switched to Full A4"
	if targetMode == job.ModeLabel {
		label = "Switched to ¼ Label"
	}
	return d.client.AnswerCallbackQuery(ctx, cq.ID, label, false)
}

func (d *Dispatcher) handleCopiesCallback(ctx context.Context, cq *CallbackQuery, payload string) error {
	countStr, jobID, ok := strings.Cut(payload, ":")
	if !ok || jobID == "" {
		return nil
	}
	copies, err := strconv.Atoi(countStr)
	if err != nil || copies < 1 || copies > 3 {
		return nil
	}

	j, active, err := d.getActiveJobForCallback(ctx, cq, jobID)
	if !active || err != nil {
		return err
	}
	if j.Mode != job.ModeA4 {
		return d.client.AnswerCallbackQuery(ctx, cq.ID, "Switch to Full A4 to change copies.", false)
	}
	if j.Copies == copies {
		return d.client.AnswerCallbackQuery(ctx, cq.ID, "Already selected.", false)
	}

	updated, err := d.jobs.SetOptions(j.ID, copies, j.Duplex)
	if err != nil {
		return d.handleOptionsError(ctx, cq, err)
	}
	if _, err := d.client.EditMessageReplyMarkup(ctx, updated.ChatID, previewMessageID(updated, cq), buildJobMarkup(updated)); err != nil {
		return fmt.Errorf("edit reply markup: %w", err)
	}
	return d.client.AnswerCallbackQuery(ctx, cq.ID, fmt.Sprintf("Copies: %d", copies), false)
}

func (d *Dispatcher) handleDuplexCallback(ctx context.Context, cq *CallbackQuery, payload string) error {
	stateStr, jobID, ok := strings.Cut(payload, ":")
	if !ok || jobID == "" {
		return nil
	}
	var duplex bool
	switch stateStr {
	case "on":
		duplex = true
	case "off":
		duplex = false
	default:
		return nil
	}

	j, active, err := d.getActiveJobForCallback(ctx, cq, jobID)
	if !active || err != nil {
		return err
	}
	if j.Mode != job.ModeA4 {
		return d.client.AnswerCallbackQuery(ctx, cq.ID, "Switch to Full A4 to change double-sided.", false)
	}
	if j.Duplex == duplex {
		return d.client.AnswerCallbackQuery(ctx, cq.ID, "Already selected.", false)
	}

	updated, err := d.jobs.SetOptions(j.ID, j.Copies, duplex)
	if err != nil {
		return d.handleOptionsError(ctx, cq, err)
	}
	if _, err := d.client.EditMessageReplyMarkup(ctx, updated.ChatID, previewMessageID(updated, cq), buildJobMarkup(updated)); err != nil {
		return fmt.Errorf("edit reply markup: %w", err)
	}
	label := "Double-sided: Off"
	if duplex {
		label = "Double-sided: On"
	}
	return d.client.AnswerCallbackQuery(ctx, cq.ID, label, false)
}

func (d *Dispatcher) handleOptionsError(ctx context.Context, cq *CallbackQuery, err error) error {
	if errors.Is(err, job.ErrExpired) || errors.Is(err, job.ErrNotFound) {
		return d.client.AnswerCallbackQuery(ctx, cq.ID, "This print job has expired. Please send /print again.", true)
	}
	if errors.Is(err, job.ErrAlreadyPrinted) {
		return d.client.AnswerCallbackQuery(ctx, cq.ID, "Already printed.", false)
	}
	return err
}

func previewMessageID(j *job.Job, cq *CallbackQuery) int {
	if j.PreviewMsgID != 0 {
		return j.PreviewMsgID
	}
	if cq.Message != nil {
		return cq.Message.MessageID
	}
	return 0
}

func buildJobMarkup(j *job.Job) *InlineKeyboardMarkup {
	labelText := "¼ Label"
	a4Text := "Full A4"
	if j.Mode == job.ModeLabel {
		labelText = "✓ " + labelText
	} else {
		a4Text = "✓ " + a4Text
	}

	rows := [][]InlineKeyboardButton{
		{
			{
				Text:         labelText,
				CallbackData: modeCallbackPfx + string(job.ModeLabel) + ":" + j.ID,
			},
			{
				Text:         a4Text,
				CallbackData: modeCallbackPfx + string(job.ModeA4) + ":" + j.ID,
			},
		},
	}

	if j.Mode == job.ModeA4 {
		copies := j.Copies
		if copies < 1 || copies > 3 {
			copies = 1
		}
		optRow := make([]InlineKeyboardButton, 0, 4)
		for n := 1; n <= 3; n++ {
			txt := strconv.Itoa(n)
			if copies == n {
				txt = "✓ " + txt
			}
			optRow = append(optRow, InlineKeyboardButton{
				Text:         txt,
				CallbackData: fmt.Sprintf("%s%d:%s", copiesCallbackPfx, n, j.ID),
			})
		}
		duplexText := "Double-sided: Off"
		duplexData := duplexCallbackPfx + "on:" + j.ID
		if j.Duplex {
			duplexText = "Double-sided: On"
			duplexData = duplexCallbackPfx + "off:" + j.ID
		}
		optRow = append(optRow, InlineKeyboardButton{
			Text:         duplexText,
			CallbackData: duplexData,
		})
		rows = append(rows, optRow)
	}

	rows = append(rows, []InlineKeyboardButton{
		{
			Text:         "🖨 Print",
			CallbackData: printCallbackPfx + j.ID,
		},
	})

	return &InlineKeyboardMarkup{InlineKeyboard: rows}
}

func captionForJob(j *job.Job) string {
	var base string
	if j.Mode == job.ModeLabel {
		base = fmt.Sprintf("📄 %s — ¼ Label", j.FileName)
	} else {
		base = fmt.Sprintf("📄 %s — Full A4", j.FileName)
	}
	if j.LowResPhoto {
		return base + "\n" + lowResPhotoWarning
	}
	return base
}

func formatPrintError(err error) string {
	var pe *ipp.PrinterError
	if errors.As(err, &pe) && pe.Reason != "" {
		return "❌ " + pe.Reason
	}
	return fmt.Sprintf("❌ Print failed: %v", err)
}

func (d *Dispatcher) handleUpdateCallback(ctx context.Context, cq *CallbackQuery) error {
	if d.updater == nil {
		return d.client.AnswerCallbackQuery(ctx, cq.ID, "Self-update is not configured.", true)
	}

	from := cq.From
	isAdmin, err := d.isGroupAdmin(ctx, &from)
	if err != nil {
		_ = d.client.AnswerCallbackQuery(ctx, cq.ID, "Failed to verify admin permissions.", true)
		return err
	}
	if !isAdmin {
		return d.client.AnswerCallbackQuery(ctx, cq.ID, "⛔ Only group administrators can run /update.", true)
	}

	d.mu.Lock()
	if d.updating {
		d.mu.Unlock()
		return d.client.AnswerCallbackQuery(ctx, cq.ID, "Update already in progress.", false)
	}
	d.updating = true
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.updating = false
		d.mu.Unlock()
	}()

	targetTag := strings.TrimPrefix(cq.Data, updateCallbackPfx)
	if err := d.client.AnswerCallbackQuery(ctx, cq.ID, fmt.Sprintf("Updating to %s...", targetTag), false); err != nil {
		d.logger.Printf("answerCallbackQuery error: %v", err)
	}

	res, err := d.updater.ApplyUpdate(ctx, targetTag)
	if err != nil {
		_, _ = d.client.SendMessage(ctx, cq.Message.Chat.ID, cq.Message.MessageID,
			fmt.Sprintf("❌ Update to %s failed: %v\nRunning version (%s) left untouched.", targetTag, err, d.updater.CurrentVersion()), nil)
		return err
	}

	_, sendErr := d.client.SendMessage(ctx, cq.Message.Chat.ID, cq.Message.MessageID,
		fmt.Sprintf("🔄 Updated to %s, restarting...", res.NewVersion), nil)
	d.requestRestart()
	return sendErr
}

type printInput struct {
	fileID            string
	fileName          string
	mimeType          string
	isImage           bool
	isCompressedPhoto bool
	photoWidth        int
	photoHeight       int
}

func mediaFromMessage(msg *Message) (printInput, bool) {
	if msg == nil {
		return printInput{}, false
	}
	if msg.Document != nil {
		if isPDF(msg.Document) {
			name := msg.Document.FileName
			if name == "" {
				name = "document.pdf"
			}
			return printInput{fileID: msg.Document.FileID, fileName: name, mimeType: msg.Document.MimeType}, true
		}
		if isSupportedImageDoc(msg.Document) {
			name := msg.Document.FileName
			if name == "" {
				name = defaultImageFileName(msg.Document.MimeType)
			}
			return printInput{fileID: msg.Document.FileID, fileName: name, mimeType: msg.Document.MimeType, isImage: true}, true
		}
	}
	if len(msg.Photo) > 0 {
		best := largestPhotoSize(msg.Photo)
		return printInput{
			fileID:            best.FileID,
			fileName:          "photo.jpg",
			mimeType:          "image/jpeg",
			isImage:           true,
			isCompressedPhoto: true,
			photoWidth:        best.Width,
			photoHeight:       best.Height,
		}, true
	}
	return printInput{}, false
}

func largestPhotoSize(photos []PhotoSize) PhotoSize {
	best := photos[0]
	bestArea := int64(best.Width) * int64(best.Height)
	for _, p := range photos[1:] {
		area := int64(p.Width) * int64(p.Height)
		switch {
		case area > bestArea:
			best, bestArea = p, area
		case area == bestArea && p.FileSize >= best.FileSize:
			best = p
		}
	}
	return best
}

func isLowResPhoto(photoW, photoH, decodedW, decodedH int) bool {
	w, h := photoW, photoH
	if w <= 0 || h <= 0 {
		w, h = decodedW, decodedH
	}
	if w <= 0 || h <= 0 {
		return true
	}
	longSide, shortSide := w, h
	if shortSide > longSide {
		longSide, shortSide = shortSide, longSide
	}
	return longSide < minBarcodeLongPx || shortSide < minBarcodeShortPx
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

func isSupportedImageDoc(doc *Document) bool {
	if doc == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(doc.MimeType)) {
	case "image/jpeg", "image/jpg", "image/png", "image/webp":
		return true
	}
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(doc.FileName))) {
	case ".jpg", ".jpeg", ".png", ".webp":
		return true
	default:
		return false
	}
}

func defaultImageFileName(mime string) string {
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "image/png":
		return "image.png"
	case "image/webp":
		return "image.webp"
	default:
		return "image.jpg"
	}
}

func isBotCommand(raw, cmd, botUsername string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n") {
		return false
	}
	slashCmd := "/" + cmd
	if strings.EqualFold(trimmed, slashCmd) {
		return true
	}
	if botUsername != "" && strings.EqualFold(trimmed, slashCmd+"@"+botUsername) {
		return true
	}
	return false
}
