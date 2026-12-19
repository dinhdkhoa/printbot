package app_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dinhdkhoa/printbot/internal/app"
	"github.com/dinhdkhoa/printbot/internal/config"
	"github.com/dinhdkhoa/printbot/internal/render"
	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
)

const mmToPt = 72.0 / 25.4

func buildTestPDF() []byte {
	return buildFullA4TestPDF(1)
}

func buildFullA4TestPDF(pages int) []byte {
	var specs []struct {
		w, h, llx, lly, rw, rh float64
	}
	for i := 0; i < pages; i++ {
		specs = append(specs, struct {
			w, h, llx, lly, rw, rh float64
		}{
			w: 210 * mmToPt, h: 297 * mmToPt,
			llx: 20 * mmToPt, lly: 30 * mmToPt,
			rw: 170 * mmToPt, rh: 240 * mmToPt,
		})
	}
	return buildCustomPDF(specs)
}

func buildLabelInCornerPDF(llxMM, llyMM, wMM, hMM float64) []byte {
	return buildCustomPDF([]struct {
		w, h, llx, lly, rw, rh float64
	}{{
		w: 210 * mmToPt, h: 297 * mmToPt,
		llx: llxMM * mmToPt, lly: llyMM * mmToPt,
		rw: wMM * mmToPt, rh: hMM * mmToPt,
	}})
}

func buildCustomPDF(pages []struct {
	w, h, llx, lly, rw, rh float64
}) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, 0, 2+len(pages)*2)
	w := func(id int, body string) {
		offsets = append(offsets, buf.Len())
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", id, body)
	}
	w(1, "<< /Type /Catalog /Pages 2 0 R >>")
	var kids bytes.Buffer
	for i := range pages {
		fmt.Fprintf(&kids, "%d 0 R ", 3+i*2)
	}
	w(2, fmt.Sprintf("<< /Type /Pages /Kids [ %s] /Count %d >>", kids.String(), len(pages)))
	for i, p := range pages {
		pageID := 3 + i*2
		contentID := pageID + 1
		w(pageID, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.2f %.2f] /Contents %d 0 R >>", p.w, p.h, contentID))
		stream := fmt.Sprintf("0 0 0 rg %.2f %.2f %.2f %.2f re f\n", p.llx, p.lly, p.rw, p.rh)
		w(contentID, fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(stream), stream))
	}
	xref := buf.Len()
	total := 1 + len(offsets)
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", total)
	for _, off := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", total, xref)
	return buf.Bytes()
}

type inlineButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data"`
}

type sentPhoto struct {
	MessageID    int
	ChatID       string
	ReplyToMsgID string
	Caption      string
	PhotoBytes   []byte
	Buttons      [][]inlineButton
}

func (p sentPhoto) findButton(substr string) (inlineButton, bool) {
	for _, row := range p.Buttons {
		for _, btn := range row {
			if strings.Contains(btn.Text, substr) {
				return btn, true
			}
		}
	}
	return inlineButton{}, false
}

type editedMedia struct {
	ChatID     string
	MessageID  string
	Caption    string
	PhotoBytes []byte
	Buttons    [][]inlineButton
}

func (e editedMedia) findButton(substr string) (inlineButton, bool) {
	for _, row := range e.Buttons {
		for _, btn := range row {
			if strings.Contains(btn.Text, substr) {
				return btn, true
			}
		}
	}
	return inlineButton{}, false
}

type editedMarkup struct {
	ChatID    int64            `json:"chat_id"`
	MessageID int              `json:"message_id"`
	Buttons   [][]inlineButton `json:"-"`
}

func (e editedMarkup) findButton(substr string) (inlineButton, bool) {
	for _, row := range e.Buttons {
		for _, btn := range row {
			if strings.Contains(btn.Text, substr) {
				return btn, true
			}
		}
	}
	return inlineButton{}, false
}

type sentMessage struct {
	ChatID       int64  `json:"chat_id"`
	ReplyToMsgID int    `json:"reply_to_message_id"`
	Text         string `json:"text"`
	ReplyMarkup  *struct {
		InlineKeyboard [][]struct {
			Text         string `json:"text"`
			CallbackData string `json:"callback_data"`
		} `json:"inline_keyboard"`
	} `json:"reply_markup"`
}

type answeredCB struct {
	CallbackQueryID string `json:"callback_query_id"`
	Text            string `json:"text"`
	ShowAlert       bool   `json:"show_alert"`
}

type mockTelegram struct {
	mu            sync.Mutex
	token         string
	botUsername   string
	files         map[string][]byte
	chatMembers   map[int64]string
	updates       []json.RawMessage
	getFileCalls  int
	downloads     int
	photos        []sentPhoto
	edited        []editedMedia
	editedMarkups []editedMarkup
	messages      []sentMessage
	callbacks     []answeredCB
	requestedIDs  []string
	failGetMe     bool
	nextMsgID     int
}

func newMockTelegram(token, username string) *mockTelegram {
	return &mockTelegram{
		token:       token,
		botUsername: username,
		files:       make(map[string][]byte),
		chatMembers: make(map[int64]string),
		nextMsgID:   100,
	}
}

func (m *mockTelegram) pushUpdate(raw any) {
	b, _ := json.Marshal(raw)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.updates = append(m.updates, b)
}

func (m *mockTelegram) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		filePrefix := "/file/bot" + m.token + "/"
		if len(r.URL.Path) > len(filePrefix) && r.URL.Path[:len(filePrefix)] == filePrefix {
			fp := r.URL.Path[len(filePrefix):]
			m.mu.Lock()
			m.downloads++
			data, ok := m.files[fp]
			m.mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
			return
		}

		apiPrefix := "/bot" + m.token + "/"
		if len(r.URL.Path) <= len(apiPrefix) || r.URL.Path[:len(apiPrefix)] != apiPrefix {
			http.NotFound(w, r)
			return
		}
		method := r.URL.Path[len(apiPrefix):]
		w.Header().Set("Content-Type", "application/json")

		switch method {
		case "getMe":
			m.mu.Lock()
			fail := m.failGetMe
			m.mu.Unlock()
			if fail {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"Unauthorized"}`))
				return
			}
			_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"id":99999,"is_bot":true,"first_name":"PrintBot","username":%q}}`, m.botUsername)

		case "getChatMember":
			var req struct {
				ChatID int64 `json:"chat_id"`
				UserID int64 `json:"user_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			m.mu.Lock()
			status := m.chatMembers[req.UserID]
			m.mu.Unlock()
			if status == "" {
				status = "member"
			}
			_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"status":%q,"user":{"id":%d}}}`, status, req.UserID)

		case "getUpdates":
			m.mu.Lock()
			batch := m.updates
			m.updates = nil
			m.mu.Unlock()
			if len(batch) == 0 {
				time.Sleep(15 * time.Millisecond)
				_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
				return
			}
			resp := struct {
				OK     bool              `json:"ok"`
				Result []json.RawMessage `json:"result"`
			}{OK: true, Result: batch}
			_ = json.NewEncoder(w).Encode(resp)

		case "getFile":
			var req struct {
				FileID string `json:"file_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			m.mu.Lock()
			m.getFileCalls++
			m.requestedIDs = append(m.requestedIDs, req.FileID)
			data, ok := m.files[req.FileID]
			m.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"ok":false,"description":"file not found"}`))
				return
			}
			_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"file_id":%q,"file_size":%d,"file_path":%q}}`, req.FileID, len(data), req.FileID)

		case "sendPhoto":
			if err := r.ParseMultipartForm(32 << 20); err != nil {
				tErr(w, err)
				return
			}
			f, _, err := r.FormFile("photo")
			if err != nil {
				tErr(w, err)
				return
			}
			photoBytes, _ := io.ReadAll(f)
			_ = f.Close()

			var markup struct {
				InlineKeyboard [][]inlineButton `json:"inline_keyboard"`
			}
			_ = json.Unmarshal([]byte(r.FormValue("reply_markup")), &markup)

			m.mu.Lock()
			m.nextMsgID++
			msgID := m.nextMsgID
			m.photos = append(m.photos, sentPhoto{
				MessageID:    msgID,
				ChatID:       r.FormValue("chat_id"),
				ReplyToMsgID: r.FormValue("reply_to_message_id"),
				Caption:      r.FormValue("caption"),
				PhotoBytes:   photoBytes,
				Buttons:      markup.InlineKeyboard,
			})
			m.mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, msgID)

		case "editMessageMedia":
			if err := r.ParseMultipartForm(32 << 20); err != nil {
				tErr(w, err)
				return
			}
			var mediaObj struct {
				Type    string `json:"type"`
				Media   string `json:"media"`
				Caption string `json:"caption"`
			}
			if err := json.Unmarshal([]byte(r.FormValue("media")), &mediaObj); err != nil {
				tErr(w, err)
				return
			}
			if !strings.HasPrefix(mediaObj.Media, "attach://") {
				tErr(w, fmt.Errorf("expected attach:// media field, got %q", mediaObj.Media))
				return
			}
			fieldName := strings.TrimPrefix(mediaObj.Media, "attach://")
			f, _, err := r.FormFile(fieldName)
			if err != nil {
				tErr(w, err)
				return
			}
			photoBytes, _ := io.ReadAll(f)
			_ = f.Close()

			var markup struct {
				InlineKeyboard [][]inlineButton `json:"inline_keyboard"`
			}
			_ = json.Unmarshal([]byte(r.FormValue("reply_markup")), &markup)

			m.mu.Lock()
			m.edited = append(m.edited, editedMedia{
				ChatID:     r.FormValue("chat_id"),
				MessageID:  r.FormValue("message_id"),
				Caption:    mediaObj.Caption,
				PhotoBytes: photoBytes,
				Buttons:    markup.InlineKeyboard,
			})
			m.mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%s}}`, r.FormValue("message_id"))

		case "editMessageReplyMarkup":
			var req struct {
				ChatID      int64 `json:"chat_id"`
				MessageID   int   `json:"message_id"`
				ReplyMarkup struct {
					InlineKeyboard [][]inlineButton `json:"inline_keyboard"`
				} `json:"reply_markup"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			m.mu.Lock()
			m.editedMarkups = append(m.editedMarkups, editedMarkup{
				ChatID:    req.ChatID,
				MessageID: req.MessageID,
				Buttons:   req.ReplyMarkup.InlineKeyboard,
			})
			m.mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, req.MessageID)

		case "sendMessage":
			var msg sentMessage
			_ = json.NewDecoder(r.Body).Decode(&msg)
			m.mu.Lock()
			m.nextMsgID++
			msgID := m.nextMsgID
			m.messages = append(m.messages, msg)
			m.mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, msgID)

		case "answerCallbackQuery":
			var cb answeredCB
			_ = json.NewDecoder(r.Body).Decode(&cb)
			m.mu.Lock()
			m.callbacks = append(m.callbacks, cb)
			m.mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))

		default:
			http.NotFound(w, r)
		}
	})
}

func tErr(w http.ResponseWriter, err error) {
	w.WriteHeader(http.StatusBadRequest)
	_, _ = fmt.Fprintf(w, `{"ok":false,"description":%q}`, err.Error())
}

type capturedPrintJob struct {
	DocFormat string
	Copies    int32
	Sides     string
	Payload   []byte
}

type mockIPPPrinter struct {
	mu                sync.Mutex
	formatsSupported  []string
	failAttrs         bool
	printerState      int32
	stateReasons      []string
	transient503Count int
	busyPrintCount    int
	totalRequests     int
	jobs              []capturedPrintJob
}

func (p *mockIPPPrinter) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		opID := binary.BigEndian.Uint16(body[2:4])
		reqID := binary.BigEndian.Uint32(body[4:8])

		p.mu.Lock()
		p.totalRequests++
		if p.transient503Count > 0 {
			p.transient503Count--
			p.mu.Unlock()
			http.Error(w, "waking up", http.StatusServiceUnavailable)
			return
		}
		fail := p.failAttrs
		formats := append([]string(nil), p.formatsSupported...)
		state := p.printerState
		if state == 0 {
			state = 3
		}
		reasons := append([]string(nil), p.stateReasons...)
		if len(reasons) == 0 {
			reasons = []string{"none"}
		}
		busy := opID == 0x0002 && p.busyPrintCount > 0
		if busy {
			p.busyPrintCount--
		}
		p.mu.Unlock()

		w.Header().Set("Content-Type", "application/ipp")
		if fail {
			_, _ = w.Write(buildIPPResp(reqID, 0x0500, nil, 0))
			return
		}
		if busy {
			_, _ = w.Write(buildIPPResp(reqID, 0x0507, nil, 0))
			return
		}

		switch opID {
		case 0x000B:
			_, _ = w.Write(buildIPPResp(reqID, 0x0000, map[string][]string{
				"printer-name":              {"Brother HL-L2360DW"},
				"printer-state-reasons":     reasons,
				"document-format-supported": formats,
			}, state))
		case 0x0002:
			docFmt, copies, sides, payload := extractPrintJob(body)
			p.mu.Lock()
			p.jobs = append(p.jobs, capturedPrintJob{
				DocFormat: docFmt,
				Copies:    copies,
				Sides:     sides,
				Payload:   payload,
			})
			p.mu.Unlock()
			_, _ = w.Write(buildIPPResp(reqID, 0x0000, nil, 0))
		}
	})
}

func extractPrintJob(data []byte) (string, int32, string, []byte) {
	pos := 8
	var curName, docFmt, sides string
	var copies int32
	for pos < len(data) {
		tag := data[pos]
		pos++
		if tag == 0x03 {
			break
		}
		if tag <= 0x0f {
			curName = ""
			continue
		}
		nLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		pos += 2
		if nLen > 0 {
			curName = string(data[pos : pos+nLen])
			pos += nLen
		}
		vLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		pos += 2
		val := data[pos : pos+vLen]
		pos += vLen
		switch curName {
		case "document-format":
			docFmt = string(val)
		case "copies":
			if len(val) == 4 {
				copies = int32(binary.BigEndian.Uint32(val))
			}
		case "sides":
			sides = string(val)
		}
	}
	return docFmt, copies, sides, data[pos:]
}

func buildIPPResp(reqID uint32, status uint16, attrs map[string][]string, state int32) []byte {
	var b bytes.Buffer
	b.Write([]byte{0x02, 0x00})
	_ = binary.Write(&b, binary.BigEndian, status)
	_ = binary.Write(&b, binary.BigEndian, reqID)
	b.WriteByte(0x01)
	writeAttr := func(tag byte, name, val string) {
		b.WriteByte(tag)
		_ = binary.Write(&b, binary.BigEndian, uint16(len(name)))
		b.WriteString(name)
		_ = binary.Write(&b, binary.BigEndian, uint16(len(val)))
		b.WriteString(val)
	}
	writeAttr(0x47, "attributes-charset", "utf-8")
	writeAttr(0x48, "attributes-natural-language", "en")

	if state != 0 || len(attrs) > 0 {
		b.WriteByte(0x04)
		if state != 0 {
			b.WriteByte(0x23)
			_ = binary.Write(&b, binary.BigEndian, uint16(len("printer-state")))
			b.WriteString("printer-state")
			_ = binary.Write(&b, binary.BigEndian, uint16(4))
			_ = binary.Write(&b, binary.BigEndian, state)
		}
		for name, vals := range attrs {
			tag := byte(0x49)
			if name == "printer-state-reasons" {
				tag = 0x44
			} else if name == "printer-name" {
				tag = 0x42
			}
			for i, v := range vals {
				b.WriteByte(tag)
				if i == 0 {
					_ = binary.Write(&b, binary.BigEndian, uint16(len(name)))
					b.WriteString(name)
				} else {
					_ = binary.Write(&b, binary.BigEndian, uint16(0))
				}
				_ = binary.Write(&b, binary.BigEndian, uint16(len(v)))
				b.WriteString(v)
			}
		}
	}
	b.WriteByte(0x03)
	return b.Bytes()
}

func waitUntil(t *testing.T, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func writeConfigFiles(t *testing.T, tgURL, ippURL string, groupID int64, token string) config.Config {
	return writeConfigFilesWithUpdate(t, tgURL, ippURL, "", "", groupID, token)
}

func writeConfigFilesWithUpdate(t *testing.T, tgURL, ippURL, ghURL, stateDir string, groupID int64, token string) config.Config {
	t.Helper()
	t.Setenv("TELEGRAM_BOT_TOKEN", "")
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	secPath := filepath.Join(dir, "secrets.env")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf(`
printer_url = %q
group_id = %d
telegram_api_base = %q
github_api_base = %q
state_dir = %q
`, ippURL, groupID, tgURL, ghURL, stateDir)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secPath, []byte(fmt.Sprintf("TELEGRAM_BOT_TOKEN=%q\n", token)), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath, secPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}

func TestEndToEnd_PrintCaption_PDFPrinter_AndFiltering(t *testing.T) {
	const token = "test-token"
	const allowedGroup int64 = -100123456

	pdfBytes := buildTestPDF()
	tg := newMockTelegram(token, "home_print_bot")
	tg.files["pdf-dm"] = pdfBytes
	tg.files["pdf-other-grp"] = pdfBytes
	tg.files["pdf-no-cmd"] = pdfBytes
	tg.files["pdf-allowed"] = pdfBytes

	tgSrv := httptest.NewServer(tg.handler())
	defer tgSrv.Close()

	printer := &mockIPPPrinter{
		formatsSupported: []string{"application/pdf", "image/pwg-raster"},
	}
	ippSrv := httptest.NewServer(printer.handler())
	defer ippSrv.Close()

	cfg := writeConfigFiles(t, tgSrv.URL, ippSrv.URL+"/ipp/print", allowedGroup, token)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- app.Run(ctx, cfg, nil)
	}()

	// 1. DM with /print + PDF (must be ignored silently)
	tg.pushUpdate(map[string]any{
		"update_id": 1,
		"message": map[string]any{
			"message_id": 10,
			"from":       map[string]any{"id": 111},
			"chat":       map[string]any{"id": 111, "type": "private"},
			"caption":    "/print",
			"document":   map[string]any{"file_id": "pdf-dm", "file_name": "dm.pdf", "mime_type": "application/pdf"},
		},
	})
	// 2. Other group with /print + PDF (must be ignored silently)
	tg.pushUpdate(map[string]any{
		"update_id": 2,
		"message": map[string]any{
			"message_id": 11,
			"from":       map[string]any{"id": 111},
			"chat":       map[string]any{"id": -999999, "type": "supergroup"},
			"caption":    "/print",
			"document":   map[string]any{"file_id": "pdf-other-grp", "file_name": "other.pdf", "mime_type": "application/pdf"},
		},
	})
	// 3. Allowed group PDF without /print (must be ignored silently)
	tg.pushUpdate(map[string]any{
		"update_id": 3,
		"message": map[string]any{
			"message_id": 12,
			"from":       map[string]any{"id": 111},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"document":   map[string]any{"file_id": "pdf-no-cmd", "file_name": "chat.pdf", "mime_type": "application/pdf"},
		},
	})
	// 4. Allowed group PDF with /print caption (must trigger preview!)
	tg.pushUpdate(map[string]any{
		"update_id": 4,
		"message": map[string]any{
			"message_id": 13,
			"from":       map[string]any{"id": 111},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"caption":    "/print",
			"document":   map[string]any{"file_id": "pdf-allowed", "file_name": "invoice.pdf", "mime_type": "application/pdf"},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.photos) == 1
	}, "preview PNG photo")

	tg.mu.Lock()
	if tg.getFileCalls != 1 || tg.downloads != 1 {
		t.Fatalf("expected exactly 1 getFile and 1 download (ignored messages must not download), got getFile=%d downloads=%d", tg.getFileCalls, tg.downloads)
	}
	photo := tg.photos[0]
	tg.mu.Unlock()

	printBtn, ok := photo.findButton("Print")
	if !ok || printBtn.CallbackData == "" {
		t.Fatalf("expected inline Print button, got %+v", photo.Buttons)
	}
	if _, ok := photo.findButton("✓ Full A4"); !ok {
		t.Fatalf("expected full A4 document to default to [✓ Full A4], got %+v", photo.Buttons)
	}
	if _, ok := photo.findButton("¼ Label"); !ok {
		t.Fatalf("expected [¼ Label] toggle button, got %+v", photo.Buttons)
	}
	if _, err := png.Decode(bytes.NewReader(photo.PhotoBytes)); err != nil {
		t.Fatalf("preview is not valid PNG: %v", err)
	}

	// 5. User taps Print inline button
	tg.pushUpdate(map[string]any{
		"update_id": 5,
		"callback_query": map[string]any{
			"id":   "cb-1",
			"from": map[string]any{"id": 111},
			"data": printBtn.CallbackData,
			"message": map[string]any{
				"message_id": photo.MessageID,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.messages) == 1 && len(tg.callbacks) == 1
	}, "printed confirmation and callback answer")

	printer.mu.Lock()
	if len(printer.jobs) != 1 {
		t.Fatalf("expected 1 IPP job, got %d", len(printer.jobs))
	}
	job := printer.jobs[0]
	printer.mu.Unlock()

	if job.DocFormat != "application/pdf" {
		t.Errorf("DocFormat = %q, want application/pdf", job.DocFormat)
	}
	if !bytes.Equal(job.Payload, pdfBytes) {
		t.Errorf("IPP Print-Job payload mismatch")
	}

	tg.mu.Lock()
	if tg.messages[0].Text != "✅ Sent to printer" {
		t.Errorf("reply text = %q, want ✅ Sent to printer", tg.messages[0].Text)
	}
	if tg.callbacks[0].CallbackQueryID != "cb-1" {
		t.Errorf("callback answer ID = %q, want cb-1", tg.callbacks[0].CallbackQueryID)
	}
	tg.mu.Unlock()

	cancel()
	if err := <-errCh; err != nil && err != context.Canceled {
		t.Fatalf("app.Run returned unexpected error: %v", err)
	}
}

func TestEndToEnd_PrintReply_PWGRasterPrinter(t *testing.T) {
	const token = "test-token-2"
	const allowedGroup int64 = -100777888

	pdfBytes := buildTestPDF()
	tg := newMockTelegram(token, "home_print_bot")
	tg.files["pdf-replied"] = pdfBytes

	tgSrv := httptest.NewServer(tg.handler())
	defer tgSrv.Close()

	printer := &mockIPPPrinter{
		formatsSupported: []string{"image/pwg-raster"},
	}
	ippSrv := httptest.NewServer(printer.handler())
	defer ippSrv.Close()

	cfg := writeConfigFiles(t, tgSrv.URL, ippSrv.URL+"/ipp/print", allowedGroup, token)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = app.Run(ctx, cfg, nil)
	}()

	// User replies /print@home_print_bot to an earlier PDF message
	tg.pushUpdate(map[string]any{
		"update_id": 1,
		"message": map[string]any{
			"message_id": 55,
			"from":       map[string]any{"id": 222},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"text":       "/print@home_print_bot",
			"reply_to_message": map[string]any{
				"message_id": 50,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
				"document":   map[string]any{"file_id": "pdf-replied", "file_name": "return-label.pdf", "mime_type": "application/pdf"},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.photos) == 1
	}, "reply preview PNG")

	tg.mu.Lock()
	printBtn, ok := tg.photos[0].findButton("Print")
	msgID := tg.photos[0].MessageID
	tg.mu.Unlock()
	if !ok {
		t.Fatal("expected Print button")
	}

	tg.pushUpdate(map[string]any{
		"update_id": 2,
		"callback_query": map[string]any{
			"id":   "cb-pwg",
			"from": map[string]any{"id": 222},
			"data": printBtn.CallbackData,
			"message": map[string]any{
				"message_id": msgID,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.messages) == 1
	}, "PWG raster printed confirmation")

	printer.mu.Lock()
	if len(printer.jobs) != 1 {
		t.Fatalf("expected 1 IPP job, got %d", len(printer.jobs))
	}
	job := printer.jobs[0]
	printer.mu.Unlock()

	if job.DocFormat != "image/pwg-raster" {
		t.Errorf("DocFormat = %q, want image/pwg-raster", job.DocFormat)
	}
	if len(job.Payload) < 4+1796 || string(job.Payload[:4]) != "RaS2" {
		t.Errorf("expected valid RaS2 PWG raster stream")
	}

	tg.mu.Lock()
	if tg.messages[0].Text != "✅ Sent to printer" {
		t.Errorf("reply text = %q, want ✅ Sent to printer", tg.messages[0].Text)
	}
	tg.mu.Unlock()
}

func TestSelftest_SuccessAndFailures(t *testing.T) {
	const token = "selftest-token"
	tg := newMockTelegram(token, "selftest_bot")
	tgSrv := httptest.NewServer(tg.handler())
	defer tgSrv.Close()

	printer := &mockIPPPrinter{
		formatsSupported: []string{"application/pdf", "image/pwg-raster"},
	}
	ippSrv := httptest.NewServer(printer.handler())
	defer ippSrv.Close()

	cfg := writeConfigFiles(t, tgSrv.URL, ippSrv.URL+"/ipp/print", -1001, token)

	res, err := app.Selftest(context.Background(), cfg, nil)
	if err != nil {
		t.Fatalf("Selftest() unexpected error: %v", err)
	}
	if res.BotUsername != "selftest_bot" {
		t.Errorf("BotUsername = %q, want selftest_bot", res.BotUsername)
	}
	if res.PrinterName != "Brother HL-L2360DW" || res.PrinterState != "idle" {
		t.Errorf("unexpected printer result: %+v", res)
	}

	// Failure: invalid Telegram token (401)
	tg.mu.Lock()
	tg.failGetMe = true
	tg.mu.Unlock()
	if _, err := app.Selftest(context.Background(), cfg, nil); err == nil {
		t.Fatal("expected Selftest error when Telegram getMe fails")
	}

	// Failure: IPP printer unreachable / error
	tg.mu.Lock()
	tg.failGetMe = false
	tg.mu.Unlock()
	printer.mu.Lock()
	printer.failAttrs = true
	printer.mu.Unlock()
	if _, err := app.Selftest(context.Background(), cfg, nil); err == nil {
		t.Fatal("expected Selftest error when IPP Get-Printer-Attributes fails")
	}
}

func assertQuarterLabelPreview(t *testing.T, pngBytes []byte, wantWMM, wantHMM float64) {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	b := img.Bounds()
	midX, midY := b.Dx()/2, b.Dy()/2
	isInk := func(c color.Color) bool {
		r, g, bl, a := c.RGBA()
		return a > 0 && ((r>>8) < 245 || (g>>8) < 245 || (bl>>8) < 245)
	}
	minX, minY, maxX, maxY := midX-4, midY-4, -1, -1
	for y := 0; y < midY-4; y++ {
		for x := 0; x < midX-4; x++ {
			if isInk(img.At(x, y)) {
				if x < minX {
					minX = x
				}
				if x > maxX {
					maxX = x
				}
				if y < minY {
					minY = y
				}
				if y > maxY {
					maxY = y
				}
			}
		}
	}
	if maxX < minX || maxY < minY {
		t.Fatal("expected label ink in top-left quarter")
	}
	gotWMM := float64(maxX-minX+1) / float64(b.Dx()) * 210.0
	gotHMM := float64(maxY-minY+1) / float64(b.Dy()) * 297.0
	if math.Abs(gotWMM-wantWMM) > 2.0 || math.Abs(gotHMM-wantHMM) > 2.0 {
		t.Fatalf("quarter label size = %.2f x %.2f mm, want ~%.1f x %.1f mm", gotWMM, gotHMM, wantWMM, wantHMM)
	}
	// Confirm bottom-right unused quarter has no ink.
	for y := midY + 5; y < b.Dy(); y++ {
		for x := midX + 5; x < b.Dx(); x++ {
			if isInk(img.At(x, y)) {
				t.Fatalf("unexpected ink in unused bottom-right quarter at (%d,%d)", x, y)
			}
		}
	}
}

func TestEndToEnd_LabelAutoGuess_Crop_And_Print(t *testing.T) {
	const token = "test-token-label"
	const allowedGroup int64 = -100555111

	// Small 90x130mm label embedded in bottom-right of A4.
	rawPDF := buildLabelInCornerPDF(110, 20, 90, 130)

	tg := newMockTelegram(token, "home_print_bot")
	tg.files["label-1"] = rawPDF
	tgSrv := httptest.NewServer(tg.handler())
	defer tgSrv.Close()

	printer := &mockIPPPrinter{
		formatsSupported: []string{"application/pdf"},
	}
	ippSrv := httptest.NewServer(printer.handler())
	defer ippSrv.Close()

	cfg := writeConfigFiles(t, tgSrv.URL, ippSrv.URL+"/ipp/print", allowedGroup, token)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = app.Run(ctx, cfg, nil) }()

	tg.pushUpdate(map[string]any{
		"update_id": 1,
		"message": map[string]any{
			"message_id": 10,
			"from":       map[string]any{"id": 111},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"caption":    "/print",
			"document":   map[string]any{"file_id": "label-1", "file_name": "shopee-return.pdf", "mime_type": "application/pdf"},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.photos) == 1
	}, "label preview photo")

	tg.mu.Lock()
	photo := tg.photos[0]
	tg.mu.Unlock()

	if !strings.Contains(photo.Caption, "¼ Label") {
		t.Fatalf("expected ¼ Label caption, got %q", photo.Caption)
	}
	if _, ok := photo.findButton("✓ ¼ Label"); !ok {
		t.Fatalf("expected [✓ ¼ Label] active button, got %+v", photo.Buttons)
	}
	if _, ok := photo.findButton("Full A4"); !ok {
		t.Fatalf("expected [Full A4] toggle button, got %+v", photo.Buttons)
	}
	printBtn, ok := photo.findButton("Print")
	if !ok {
		t.Fatalf("expected Print button, got %+v", photo.Buttons)
	}
	assertQuarterLabelPreview(t, photo.PhotoBytes, 90, 130)

	tg.pushUpdate(map[string]any{
		"update_id": 2,
		"callback_query": map[string]any{
			"id":   "cb-label-print",
			"from": map[string]any{"id": 111},
			"data": printBtn.CallbackData,
			"message": map[string]any{
				"message_id": photo.MessageID,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		printer.mu.Lock()
		defer printer.mu.Unlock()
		return len(printer.jobs) == 1
	}, "printed quarter label job")

	printer.mu.Lock()
	printedPDF := printer.jobs[0].Payload
	printer.mu.Unlock()

	if bytes.Equal(printedPDF, rawPDF) {
		t.Fatal("expected printed PDF to be quarter-laid-out output, not raw input PDF")
	}
	printedPNG, err := render.PreviewPNG(context.Background(), printedPDF)
	if err != nil {
		t.Fatalf("PreviewPNG(printedPDF): %v", err)
	}
	assertQuarterLabelPreview(t, printedPNG, 90, 130)
}

func TestEndToEnd_ModeToggle_EditMessageMedia_MultiPage(t *testing.T) {
	const token = "test-token-toggle"
	const allowedGroup int64 = -100555222

	// Multi-page A4 PDF defaults to Full A4.
	multiPDF := buildFullA4TestPDF(2)

	tg := newMockTelegram(token, "home_print_bot")
	tg.files["multi-1"] = multiPDF
	tgSrv := httptest.NewServer(tg.handler())
	defer tgSrv.Close()

	printer := &mockIPPPrinter{
		formatsSupported: []string{"application/pdf"},
	}
	ippSrv := httptest.NewServer(printer.handler())
	defer ippSrv.Close()

	cfg := writeConfigFiles(t, tgSrv.URL, ippSrv.URL+"/ipp/print", allowedGroup, token)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = app.Run(ctx, cfg, nil) }()

	tg.pushUpdate(map[string]any{
		"update_id": 1,
		"message": map[string]any{
			"message_id": 20,
			"from":       map[string]any{"id": 111},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"caption":    "/print",
			"document":   map[string]any{"file_id": "multi-1", "file_name": "contract.pdf", "mime_type": "application/pdf"},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.photos) == 1
	}, "initial Full A4 preview")

	tg.mu.Lock()
	photo := tg.photos[0]
	tg.mu.Unlock()

	if !strings.Contains(photo.Caption, "Full A4") {
		t.Fatalf("expected Full A4 caption, got %q", photo.Caption)
	}
	labelBtn, ok := photo.findButton("¼ Label")
	if !ok {
		t.Fatalf("expected ¼ Label button, got %+v", photo.Buttons)
	}

	// Toggle to ¼ Label -> triggers editMessageMedia.
	tg.pushUpdate(map[string]any{
		"update_id": 2,
		"callback_query": map[string]any{
			"id":   "cb-to-label",
			"from": map[string]any{"id": 111},
			"data": labelBtn.CallbackData,
			"message": map[string]any{
				"message_id": photo.MessageID,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.edited) == 1
	}, "editMessageMedia to ¼ Label")

	tg.mu.Lock()
	ed1 := tg.edited[0]
	tg.mu.Unlock()

	if !strings.Contains(ed1.Caption, "¼ Label") {
		t.Fatalf("edited caption = %q, want ¼ Label", ed1.Caption)
	}
	if _, ok := ed1.findButton("✓ ¼ Label"); !ok {
		t.Fatalf("expected [✓ ¼ Label] after toggle, got %+v", ed1.Buttons)
	}
	if bytes.Equal(ed1.PhotoBytes, photo.PhotoBytes) {
		t.Fatal("expected preview PNG bytes to change after switching to ¼ Label")
	}
	a4Btn, ok := ed1.findButton("Full A4")
	if !ok {
		t.Fatalf("expected Full A4 button in edited markup")
	}

	// Toggle back to Full A4 -> triggers second editMessageMedia.
	tg.pushUpdate(map[string]any{
		"update_id": 3,
		"callback_query": map[string]any{
			"id":   "cb-to-a4",
			"from": map[string]any{"id": 111},
			"data": a4Btn.CallbackData,
			"message": map[string]any{
				"message_id": photo.MessageID,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.edited) == 2
	}, "editMessageMedia back to Full A4")

	tg.mu.Lock()
	ed2 := tg.edited[1]
	tg.mu.Unlock()

	if !strings.Contains(ed2.Caption, "Full A4") {
		t.Fatalf("second edited caption = %q, want Full A4", ed2.Caption)
	}
	if _, ok := ed2.findButton("✓ Full A4"); !ok {
		t.Fatalf("expected [✓ Full A4] after toggling back, got %+v", ed2.Buttons)
	}
	printBtn, ok := ed2.findButton("Print")
	if !ok {
		t.Fatal("expected Print button")
	}

	// Print in Full A4 mode -> must send original multiPDF.
	tg.pushUpdate(map[string]any{
		"update_id": 4,
		"callback_query": map[string]any{
			"id":   "cb-print-a4",
			"from": map[string]any{"id": 111},
			"data": printBtn.CallbackData,
			"message": map[string]any{
				"message_id": photo.MessageID,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		printer.mu.Lock()
		defer printer.mu.Unlock()
		return len(printer.jobs) == 1
	}, "printed Full A4 job")

	printer.mu.Lock()
	printed := printer.jobs[0].Payload
	printer.mu.Unlock()
	if !bytes.Equal(printed, multiPDF) {
		t.Fatal("expected Full A4 print after toggling back to send original multi-page PDF")
	}
}

type fakeClock struct {
	mu    sync.Mutex
	now   time.Time
	slept time.Duration
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(_ context.Context, d time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.slept += d
	c.now = c.now.Add(d)
	return nil
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *fakeClock) Slept() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.slept
}

func TestEndToEnd_TransientPrinterSleepRecovery(t *testing.T) {
	const token = "sleep-token"
	const allowedGroup int64 = -100333444

	pdfBytes := buildTestPDF()
	tg := newMockTelegram(token, "home_print_bot")
	tg.files["pdf-sleep"] = pdfBytes
	tgSrv := httptest.NewServer(tg.handler())
	defer tgSrv.Close()

	printer := &mockIPPPrinter{
		formatsSupported:  []string{"application/pdf"},
		transient503Count: 2,
		busyPrintCount:    1,
	}
	ippSrv := httptest.NewServer(printer.handler())
	defer ippSrv.Close()

	cfg := writeConfigFiles(t, tgSrv.URL, ippSrv.URL+"/ipp/print", allowedGroup, token)
	clock := &fakeClock{now: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- app.RunWithOptions(ctx, cfg, nil, app.Options{
			Now:   clock.Now,
			Sleep: clock.Sleep,
		})
	}()

	tg.pushUpdate(map[string]any{
		"update_id": 1,
		"message": map[string]any{
			"message_id": 10,
			"from":       map[string]any{"id": 111},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"caption":    "/print",
			"document":   map[string]any{"file_id": "pdf-sleep", "file_name": "sleep.pdf", "mime_type": "application/pdf"},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.photos) == 1
	}, "preview photo")

	tg.mu.Lock()
	printBtn, ok := tg.photos[0].findButton("Print")
	tg.mu.Unlock()
	if !ok {
		t.Fatal("expected Print button")
	}

	tg.pushUpdate(map[string]any{
		"update_id": 2,
		"callback_query": map[string]any{
			"id":   "cb-sleep",
			"from": map[string]any{"id": 111},
			"data": printBtn.CallbackData,
			"message": map[string]any{
				"message_id": 101,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.messages) == 1
	}, "printed confirmation after sleep recovery")

	tg.mu.Lock()
	msg := tg.messages[0]
	tg.mu.Unlock()
	if msg.Text != "✅ Sent to printer" {
		t.Fatalf("got message %q, want ✅ Sent to printer", msg.Text)
	}
	if clock.Slept() == 0 {
		t.Fatalf("expected retry backoff sleeps during transient printer wake-up")
	}

	printer.mu.Lock()
	jobCount := len(printer.jobs)
	printer.mu.Unlock()
	if jobCount != 1 {
		t.Fatalf("expected 1 printed job, got %d", jobCount)
	}

	cancel()
	<-errCh
}

func TestEndToEnd_PaperOut_RetryButton_And_TonerLow(t *testing.T) {
	const token = "retry-token"
	const allowedGroup int64 = -100555666

	pdfBytes := buildTestPDF()
	tg := newMockTelegram(token, "home_print_bot")
	tg.files["pdf-paper"] = pdfBytes
	tgSrv := httptest.NewServer(tg.handler())
	defer tgSrv.Close()

	printer := &mockIPPPrinter{
		formatsSupported: []string{"application/pdf"},
		printerState:     5,
		stateReasons:     []string{"stopped", "media-empty-error"},
	}
	ippSrv := httptest.NewServer(printer.handler())
	defer ippSrv.Close()

	cfg := writeConfigFiles(t, tgSrv.URL, ippSrv.URL+"/ipp/print", allowedGroup, token)
	clock := &fakeClock{now: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- app.RunWithOptions(ctx, cfg, nil, app.Options{
			Now:   clock.Now,
			Sleep: clock.Sleep,
		})
	}()

	tg.pushUpdate(map[string]any{
		"update_id": 1,
		"message": map[string]any{
			"message_id": 20,
			"from":       map[string]any{"id": 111},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"caption":    "/print",
			"document":   map[string]any{"file_id": "pdf-paper", "file_name": "doc.pdf", "mime_type": "application/pdf"},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.photos) == 1
	}, "preview photo")

	tg.mu.Lock()
	printBtn, ok := tg.photos[0].findButton("Print")
	tg.mu.Unlock()
	if !ok {
		t.Fatal("expected Print button")
	}

	// Tap Print while out of paper -> must fail immediately with Retry button.
	tg.pushUpdate(map[string]any{
		"update_id": 2,
		"callback_query": map[string]any{
			"id":   "cb-paper-out",
			"from": map[string]any{"id": 111},
			"data": printBtn.CallbackData,
			"message": map[string]any{
				"message_id": 101,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.messages) == 1 && len(tg.callbacks) == 1
	}, "paper out error message with retry button")

	if clock.Slept() != 0 {
		t.Fatalf("expected 0 backoff sleep for out-of-paper fatal error, got %v", clock.Slept())
	}

	tg.mu.Lock()
	failMsg := tg.messages[0]
	tg.mu.Unlock()

	if !strings.HasPrefix(failMsg.Text, "❌ ") || !strings.Contains(strings.ToLower(failMsg.Text), "out of paper") {
		t.Fatalf("unexpected failure text %q", failMsg.Text)
	}
	if failMsg.ReplyMarkup == nil || len(failMsg.ReplyMarkup.InlineKeyboard) == 0 || len(failMsg.ReplyMarkup.InlineKeyboard[0]) == 0 {
		t.Fatalf("expected inline Retry button on failure message")
	}
	retryBtn := failMsg.ReplyMarkup.InlineKeyboard[0][0]
	if !strings.Contains(retryBtn.Text, "Retry") || !strings.HasPrefix(retryBtn.CallbackData, "retry:") {
		t.Fatalf("unexpected retry button: %+v", retryBtn)
	}

	// User loads paper; printer now reports idle with toner-low warning.
	printer.mu.Lock()
	printer.printerState = 3
	printer.stateReasons = []string{"toner-low-warning"}
	printer.mu.Unlock()

	tg.pushUpdate(map[string]any{
		"update_id": 3,
		"callback_query": map[string]any{
			"id":   "cb-retry-ok",
			"from": map[string]any{"id": 111},
			"data": retryBtn.CallbackData,
			"message": map[string]any{
				"message_id": 102,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.messages) == 2 && len(tg.callbacks) == 2
	}, "printed confirmation with toner low warning")

	tg.mu.Lock()
	okMsg := tg.messages[1]
	tg.mu.Unlock()
	if okMsg.Text != "✅ Sent to printer (⚠️ toner low)" {
		t.Fatalf("got confirmation %q, want %q", okMsg.Text, "✅ Sent to printer (⚠️ toner low)")
	}

	// Tapping Retry again after already printed must NOT print a second time.
	tg.pushUpdate(map[string]any{
		"update_id": 4,
		"callback_query": map[string]any{
			"id":   "cb-retry-dup",
			"from": map[string]any{"id": 111},
			"data": retryBtn.CallbackData,
			"message": map[string]any{
				"message_id": 102,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.callbacks) == 3
	}, "duplicate retry callback answer")

	tg.mu.Lock()
	dupCB := tg.callbacks[2]
	msgCount := len(tg.messages)
	tg.mu.Unlock()
	if !strings.Contains(strings.ToLower(dupCB.Text), "already printed") {
		t.Fatalf("expected already printed callback text, got %q", dupCB.Text)
	}
	if msgCount != 2 {
		t.Fatalf("expected no extra messages on duplicate retry, got %d", msgCount)
	}

	printer.mu.Lock()
	jobCount := len(printer.jobs)
	printer.mu.Unlock()
	if jobCount != 1 {
		t.Fatalf("expected exactly 1 IPP job printed, got %d", jobCount)
	}

	cancel()
	<-errCh
}

func TestEndToEnd_PendingTTLExpiry_PrintAndRetryCallbacks(t *testing.T) {
	const token = "ttl-token"
	const allowedGroup int64 = -100888999

	pdfBytes := buildTestPDF()
	tg := newMockTelegram(token, "home_print_bot")
	tg.files["pdf-1"] = pdfBytes
	tg.files["pdf-2"] = pdfBytes
	tgSrv := httptest.NewServer(tg.handler())
	defer tgSrv.Close()

	printer := &mockIPPPrinter{
		formatsSupported: []string{"application/pdf"},
		printerState:     5,
		stateReasons:     []string{"cover-open-error"},
	}
	ippSrv := httptest.NewServer(printer.handler())
	defer ippSrv.Close()

	cfg := writeConfigFiles(t, tgSrv.URL, ippSrv.URL+"/ipp/print", allowedGroup, token)
	clock := &fakeClock{now: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- app.RunWithOptions(ctx, cfg, nil, app.Options{
			Now:   clock.Now,
			Sleep: clock.Sleep,
		})
	}()

	// Job 1: preview created, then 1h+ passes before Print is tapped.
	tg.pushUpdate(map[string]any{
		"update_id": 1,
		"message": map[string]any{
			"message_id": 10,
			"from":       map[string]any{"id": 111},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"caption":    "/print",
			"document":   map[string]any{"file_id": "pdf-1", "file_name": "stale1.pdf", "mime_type": "application/pdf"},
		},
	})
	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.photos) == 1
	}, "job 1 preview")

	tg.mu.Lock()
	printBtn1, ok1 := tg.photos[0].findButton("Print")
	tg.mu.Unlock()
	if !ok1 {
		t.Fatal("expected Print button on job 1")
	}

	clock.Advance(61 * time.Minute)

	tg.pushUpdate(map[string]any{
		"update_id": 2,
		"callback_query": map[string]any{
			"id":   "cb-expired-print",
			"from": map[string]any{"id": 111},
			"data": printBtn1.CallbackData,
			"message": map[string]any{
				"message_id": 101,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.callbacks) == 1
	}, "expired print callback answer")

	tg.mu.Lock()
	cb1 := tg.callbacks[0]
	tg.mu.Unlock()
	if !cb1.ShowAlert || !strings.Contains(strings.ToLower(cb1.Text), "expired") || !strings.Contains(cb1.Text, "/print") {
		t.Fatalf("expected expiry alert prompting /print, got %+v", cb1)
	}

	// Job 2: fails with door/cover open -> Retry button issued -> 1h+ passes -> Retry tap expires.
	tg.pushUpdate(map[string]any{
		"update_id": 3,
		"message": map[string]any{
			"message_id": 20,
			"from":       map[string]any{"id": 111},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"caption":    "/print",
			"document":   map[string]any{"file_id": "pdf-2", "file_name": "stale2.pdf", "mime_type": "application/pdf"},
		},
	})
	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.photos) == 2
	}, "job 2 preview")

	tg.mu.Lock()
	printBtn2, ok2 := tg.photos[1].findButton("Print")
	tg.mu.Unlock()
	if !ok2 {
		t.Fatal("expected Print button on job 2")
	}

	tg.pushUpdate(map[string]any{
		"update_id": 4,
		"callback_query": map[string]any{
			"id":   "cb-cover-open",
			"from": map[string]any{"id": 111},
			"data": printBtn2.CallbackData,
			"message": map[string]any{
				"message_id": 102,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.messages) == 1 && len(tg.callbacks) == 2
	}, "cover open error message")

	tg.mu.Lock()
	coverMsg := tg.messages[0]
	tg.mu.Unlock()
	if !strings.Contains(strings.ToLower(coverMsg.Text), "door/cover is open") {
		t.Fatalf("expected door/cover open error, got %q", coverMsg.Text)
	}
	retryCB2 := coverMsg.ReplyMarkup.InlineKeyboard[0][0].CallbackData

	// Fix printer door, but expire the job before user taps Retry.
	printer.mu.Lock()
	printer.printerState = 3
	printer.stateReasons = []string{"none"}
	printer.mu.Unlock()
	clock.Advance(61 * time.Minute)

	tg.pushUpdate(map[string]any{
		"update_id": 5,
		"callback_query": map[string]any{
			"id":   "cb-expired-retry",
			"from": map[string]any{"id": 111},
			"data": retryCB2,
			"message": map[string]any{
				"message_id": 103,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.callbacks) == 3
	}, "expired retry callback answer")

	tg.mu.Lock()
	cb3 := tg.callbacks[2]
	tg.mu.Unlock()
	if !cb3.ShowAlert || !strings.Contains(strings.ToLower(cb3.Text), "expired") || !strings.Contains(cb3.Text, "/print") {
		t.Fatalf("expected expiry alert on retry prompting /print, got %+v", cb3)
	}

	printer.mu.Lock()
	jobCount := len(printer.jobs)
	printer.mu.Unlock()
	if jobCount != 0 {
		t.Fatalf("expected 0 jobs printed after TTL expiry, got %d", jobCount)
	}

	cancel()
	<-errCh
}

type mockGitHubReleases struct {
	mu       sync.Mutex
	tagName  string
	assets   map[string][]byte
	requests []string
	baseURL  string
}

func (g *mockGitHubReleases) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.requests = append(g.requests, r.URL.Path)
		tag := g.tagName
		base := g.baseURL
		assets := g.assets
		g.mu.Unlock()

		if r.URL.Path == "/repos/dinhdkhoa/printbot/releases/latest" {
			type asset struct {
				Name               string `json:"name"`
				BrowserDownloadURL string `json:"browser_download_url"`
			}
			var list []asset
			for name := range assets {
				list = append(list, asset{
					Name:               name,
					BrowserDownloadURL: base + "/download/" + name,
				})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": tag,
				"assets":   list,
			})
			return
		}
		if strings.HasPrefix(r.URL.Path, "/download/") {
			name := strings.TrimPrefix(r.URL.Path, "/download/")
			data, ok := assets[name]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
			return
		}
		http.NotFound(w, r)
	})
}

func sha256HexString(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestEndToEnd_HelpCommand(t *testing.T) {
	const token = "help-token"
	const allowedGroup int64 = -100111222

	tg := newMockTelegram(token, "home_print_bot")
	tgSrv := httptest.NewServer(tg.handler())
	defer tgSrv.Close()

	printer := &mockIPPPrinter{formatsSupported: []string{"application/pdf"}}
	ippSrv := httptest.NewServer(printer.handler())
	defer ippSrv.Close()

	cfg := writeConfigFiles(t, tgSrv.URL, ippSrv.URL+"/ipp/print", allowedGroup, token)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = app.Run(ctx, cfg, nil) }()

	// DM /help must be ignored
	tg.pushUpdate(map[string]any{
		"update_id": 1,
		"message": map[string]any{
			"message_id": 1,
			"from":       map[string]any{"id": 10},
			"chat":       map[string]any{"id": 10, "type": "private"},
			"text":       "/help",
		},
	})
	// Allowed group /help and /help@home_print_bot
	tg.pushUpdate(map[string]any{
		"update_id": 2,
		"message": map[string]any{
			"message_id": 2,
			"from":       map[string]any{"id": 10},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"text":       "/help",
		},
	})
	tg.pushUpdate(map[string]any{
		"update_id": 3,
		"message": map[string]any{
			"message_id": 3,
			"from":       map[string]any{"id": 10},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"text":       "/help@home_print_bot",
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.messages) == 2
	}, "two /help responses")

	tg.mu.Lock()
	defer tg.mu.Unlock()
	for i, m := range tg.messages {
		if m.ChatID != allowedGroup {
			t.Errorf("msg[%d].ChatID = %d, want %d", i, m.ChatID, allowedGroup)
		}
		for _, want := range []string{"/print", "Single file", "Reply", "Album", "Print", "/update"} {
			if !strings.Contains(m.Text, want) {
				t.Errorf("help text missing %q: %s", want, m.Text)
			}
		}
	}
}

func TestEndToEnd_Update_Auth_UpToDate_And_NoUnsolicitedPoll(t *testing.T) {
	const token = "upd-auth-token"
	const allowedGroup int64 = -100333444
	const adminID int64 = 1001
	const memberID int64 = 1002

	tg := newMockTelegram(token, "home_print_bot")
	tg.chatMembers[adminID] = "administrator"
	tg.chatMembers[memberID] = "member"
	tgSrv := httptest.NewServer(tg.handler())
	defer tgSrv.Close()

	printer := &mockIPPPrinter{formatsSupported: []string{"application/pdf"}}
	ippSrv := httptest.NewServer(printer.handler())
	defer ippSrv.Close()

	gh := &mockGitHubReleases{tagName: "v1.2.0", assets: map[string][]byte{}}
	ghSrv := httptest.NewServer(gh.handler())
	defer ghSrv.Close()
	gh.baseURL = ghSrv.URL

	stateDir := t.TempDir()
	cfg := writeConfigFilesWithUpdate(t, tgSrv.URL, ippSrv.URL+"/ipp/print", ghSrv.URL, stateDir, allowedGroup, token)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = app.RunWithOptions(ctx, cfg, nil, app.Options{
			Version:    "v1.2.0",
			BinaryPath: filepath.Join(t.TempDir(), "printbot"),
		})
	}()

	// Wait briefly to confirm bot never polls GitHub or posts unsolicited release messages.
	time.Sleep(80 * time.Millisecond)
	gh.mu.Lock()
	if len(gh.requests) != 0 {
		t.Fatalf("expected zero unsolicited GitHub requests, got %v", gh.requests)
	}
	gh.mu.Unlock()
	tg.mu.Lock()
	if len(tg.messages) != 0 {
		t.Fatalf("expected zero unsolicited Telegram messages, got %v", tg.messages)
	}
	tg.mu.Unlock()

	// Non-admin /update must be rejected politely without hitting GitHub.
	tg.pushUpdate(map[string]any{
		"update_id": 1,
		"message": map[string]any{
			"message_id": 10,
			"from":       map[string]any{"id": memberID},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"text":       "/update",
		},
	})
	// Non-admin callback tap must also be rejected without hitting GitHub.
	tg.pushUpdate(map[string]any{
		"update_id": 2,
		"callback_query": map[string]any{
			"id":   "cb-nonadmin",
			"from": map[string]any{"id": memberID},
			"data": "update:v1.2.0",
			"message": map[string]any{
				"message_id": 11,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.messages) == 1 && len(tg.callbacks) == 1
	}, "non-admin rejections")

	tg.mu.Lock()
	if !strings.Contains(tg.messages[0].Text, "administrator") {
		t.Errorf("unexpected non-admin rejection text: %q", tg.messages[0].Text)
	}
	if !tg.callbacks[0].ShowAlert {
		t.Errorf("expected show_alert=true for non-admin callback rejection")
	}
	tg.mu.Unlock()

	gh.mu.Lock()
	if len(gh.requests) != 0 {
		t.Fatalf("non-admin /update must not contact GitHub, got %v", gh.requests)
	}
	gh.mu.Unlock()

	// Admin /update when already up to date (v1.2.0)
	tg.pushUpdate(map[string]any{
		"update_id": 3,
		"message": map[string]any{
			"message_id": 12,
			"from":       map[string]any{"id": adminID},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"text":       "/update",
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.messages) == 2
	}, "up-to-date message")

	tg.mu.Lock()
	msg := tg.messages[1]
	tg.mu.Unlock()
	if !strings.Contains(msg.Text, "Up to date (v1.2.0)") {
		t.Errorf("expected 'Up to date (v1.2.0)', got %q", msg.Text)
	}
	if msg.ReplyMarkup != nil {
		t.Errorf("expected no Update button when already up to date")
	}
}

func TestEndToEnd_Update_FullFlow_And_PostRestartNotification(t *testing.T) {
	const token = "upd-full-token"
	const allowedGroup int64 = -100555666
	const creatorID int64 = 2001

	assetName := fmt.Sprintf("printbot-%s-%s", runtime.GOOS, runtime.GOARCH)
	oldBinary := []byte("printbot-v1.0.0-binary")
	newBinary := []byte("printbot-v1.2.0-binary")
	sums := fmt.Sprintf("%s  %s\n", sha256HexString(newBinary), assetName)

	tg := newMockTelegram(token, "home_print_bot")
	tg.chatMembers[creatorID] = "creator"
	tgSrv := httptest.NewServer(tg.handler())
	defer tgSrv.Close()

	printer := &mockIPPPrinter{formatsSupported: []string{"application/pdf"}}
	ippSrv := httptest.NewServer(printer.handler())
	defer ippSrv.Close()

	gh := &mockGitHubReleases{
		tagName: "v1.2.0",
		assets: map[string][]byte{
			assetName:    newBinary,
			"SHA256SUMS": []byte(sums),
		},
	}
	ghSrv := httptest.NewServer(gh.handler())
	defer ghSrv.Close()
	gh.baseURL = ghSrv.URL

	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "printbot")
	if err := os.WriteFile(binPath, oldBinary, 0o755); err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	cfg := writeConfigFilesWithUpdate(t, tgSrv.URL, ippSrv.URL+"/ipp/print", ghSrv.URL, stateDir, allowedGroup, token)

	var exitMu sync.Mutex
	exited := false
	exitCode := -1
	var selftestCfg, selftestSec string

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	done1 := make(chan error, 1)
	go func() {
		done1 <- app.RunWithOptions(ctx1, cfg, nil, app.Options{
			Version:    "v1.0.0",
			BinaryPath: binPath,
			SelftestRunner: func(ctx context.Context, cand, cfgPath, secPath string) error {
				selftestCfg = cfgPath
				selftestSec = secPath
				return nil
			},
			ExitFn: func(code int) {
				exitMu.Lock()
				exited = true
				exitCode = code
				exitMu.Unlock()
			},
		})
	}()

	// 1. Admin runs /update@home_print_bot
	tg.pushUpdate(map[string]any{
		"update_id": 1,
		"message": map[string]any{
			"message_id": 20,
			"from":       map[string]any{"id": creatorID},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"text":       "/update@home_print_bot",
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.messages) == 1
	}, "update prompt message")

	tg.mu.Lock()
	prompt := tg.messages[0]
	tg.mu.Unlock()
	if !strings.Contains(prompt.Text, "Current v1.0.0 → latest v1.2.0") {
		t.Fatalf("unexpected update prompt text: %q", prompt.Text)
	}
	if prompt.ReplyMarkup == nil || len(prompt.ReplyMarkup.InlineKeyboard) == 0 {
		t.Fatalf("expected Update inline button")
	}
	cbData := prompt.ReplyMarkup.InlineKeyboard[0][0].CallbackData
	if cbData != "update:v1.2.0" {
		t.Fatalf("callback_data = %q, want update:v1.2.0", cbData)
	}

	// 2. Admin taps [⬆️ Update]
	tg.pushUpdate(map[string]any{
		"update_id": 2,
		"callback_query": map[string]any{
			"id":   "cb-upd-1",
			"from": map[string]any{"id": creatorID},
			"data": cbData,
			"message": map[string]any{
				"message_id": 101,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	if err := <-done1; err != nil {
		t.Fatalf("first RunWithOptions exited with error: %v", err)
	}

	exitMu.Lock()
	if !exited || exitCode != 0 {
		t.Fatalf("expected exitFn(0), got exited=%v code=%d", exited, exitCode)
	}
	exitMu.Unlock()

	if selftestCfg != cfg.ConfigPath || selftestSec != cfg.SecretsPath {
		t.Errorf("selftest paths = (%q, %q), want (%q, %q)", selftestCfg, selftestSec, cfg.ConfigPath, cfg.SecretsPath)
	}

	gotBin, _ := os.ReadFile(binPath)
	if string(gotBin) != string(newBinary) {
		t.Fatalf("active binary not swapped to new version")
	}
	gotOld, err := os.ReadFile(binPath + ".old")
	if err != nil || string(gotOld) != string(oldBinary) {
		t.Fatalf("expected .old backup with old binary, got err=%v", err)
	}

	// 3. Simulate systemd restart into the new v1.2.0 binary
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := make(chan error, 1)
	go func() {
		done2 <- app.RunWithOptions(ctx2, cfg, nil, app.Options{
			Version:    "v1.2.0",
			BinaryPath: binPath,
		})
	}()

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.messages) >= 3
	}, "post-restart confirmation message")

	tg.mu.Lock()
	postRestartMsg := tg.messages[2]
	msgCountAfterRestart := len(tg.messages)
	tg.mu.Unlock()
	if postRestartMsg.Text != "✅ Updated to v1.2.0" {
		t.Fatalf("post-restart message = %q, want '✅ Updated to v1.2.0'", postRestartMsg.Text)
	}
	cancel2()
	<-done2

	// 4. Simulate another restart to confirm marker was cleared and not re-sent
	ctx3, cancel3 := context.WithCancel(context.Background())
	go func() {
		_ = app.RunWithOptions(ctx3, cfg, nil, app.Options{
			Version:    "v1.2.0",
			BinaryPath: binPath,
		})
	}()
	time.Sleep(60 * time.Millisecond)
	cancel3()

	tg.mu.Lock()
	if len(tg.messages) != msgCountAfterRestart {
		t.Fatalf("expected no duplicate post-update message on subsequent restart, got %d messages", len(tg.messages))
	}
	tg.mu.Unlock()
}

func TestEndToEnd_Update_FailureAbortsSafely(t *testing.T) {
	assetName := fmt.Sprintf("printbot-%s-%s", runtime.GOOS, runtime.GOARCH)
	oldBinary := []byte("stable-v1.0.0")
	candidate := []byte("candidate-v1.2.0")

	cases := []struct {
		name           string
		sumsContent    string
		selftestErr    error
		wantErrSnippet string
	}{
		{
			name:           "checksum mismatch",
			sumsContent:    fmt.Sprintf("%s  %s\n", sha256HexString([]byte("different-bytes")), assetName),
			wantErrSnippet: "checksum mismatch",
		},
		{
			name:           "selftest failure",
			sumsContent:    fmt.Sprintf("%s  %s\n", sha256HexString(candidate), assetName),
			selftestErr:    errors.New("printer offline during selftest"),
			wantErrSnippet: "selftest",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const token = "upd-fail-token"
			const allowedGroup int64 = -100777999
			const adminID int64 = 3001

			tg := newMockTelegram(token, "home_print_bot")
			tg.chatMembers[adminID] = "administrator"
			tgSrv := httptest.NewServer(tg.handler())
			defer tgSrv.Close()

			printer := &mockIPPPrinter{formatsSupported: []string{"application/pdf"}}
			ippSrv := httptest.NewServer(printer.handler())
			defer ippSrv.Close()

			gh := &mockGitHubReleases{
				tagName: "v1.2.0",
				assets: map[string][]byte{
					assetName:    candidate,
					"SHA256SUMS": []byte(tc.sumsContent),
				},
			}
			ghSrv := httptest.NewServer(gh.handler())
			defer ghSrv.Close()
			gh.baseURL = ghSrv.URL

			binDir := t.TempDir()
			binPath := filepath.Join(binDir, "printbot")
			if err := os.WriteFile(binPath, oldBinary, 0o755); err != nil {
				t.Fatal(err)
			}
			stateDir := t.TempDir()
			cfg := writeConfigFilesWithUpdate(t, tgSrv.URL, ippSrv.URL+"/ipp/print", ghSrv.URL, stateDir, allowedGroup, token)

			var exited atomic.Bool
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				_ = app.RunWithOptions(ctx, cfg, nil, app.Options{
					Version:    "v1.0.0",
					BinaryPath: binPath,
					SelftestRunner: func(context.Context, string, string, string) error {
						return tc.selftestErr
					},
					ExitFn: func(int) {
						exited.Store(true)
					},
				})
			}()

			tg.pushUpdate(map[string]any{
				"update_id": 1,
				"callback_query": map[string]any{
					"id":   "cb-fail",
					"from": map[string]any{"id": adminID},
					"data": "update:v1.2.0",
					"message": map[string]any{
						"message_id": 50,
						"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
					},
				},
			})

			waitUntil(t, func() bool {
				tg.mu.Lock()
				defer tg.mu.Unlock()
				return len(tg.messages) == 1
			}, "failure report message")

			tg.mu.Lock()
			errMsg := tg.messages[0].Text
			tg.mu.Unlock()
			if !strings.Contains(errMsg, tc.wantErrSnippet) || !strings.Contains(errMsg, "untouched") {
				t.Fatalf("unexpected failure message: %q", errMsg)
			}
			if exited.Load() {
				t.Fatalf("exitFn must not be called on failed update")
			}

			gotBin, _ := os.ReadFile(binPath)
			if string(gotBin) != string(oldBinary) {
				t.Fatalf("active binary modified on failed update")
			}
			if _, err := os.Stat(binPath + ".old"); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected no .old backup on failed update")
			}
			if _, err := os.Stat(filepath.Join(stateDir, "update-marker")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected no restart marker on failed update")
			}
		})
	}
}

func buildTestImagePNG(t *testing.T, w, h int, rect image.Rectangle) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	white := color.RGBA{R: 255, G: 255, B: 255, A: 255}
	black := color.RGBA{R: 0, G: 0, B: 0, A: 255}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if image.Pt(x, y).In(rect) {
				img.SetRGBA(x, y, black)
			} else {
				img.SetRGBA(x, y, white)
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func buildTestImageJPEG(t *testing.T, w, h int, rect image.Rectangle) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	white := color.RGBA{R: 255, G: 255, B: 255, A: 255}
	black := color.RGBA{R: 0, G: 0, B: 0, A: 255}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if image.Pt(x, y).In(rect) {
				img.SetRGBA(x, y, black)
			} else {
				img.SetRGBA(x, y, white)
			}
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestEndToEnd_LowResPhotoWarning_AndModeTogglePreservesWarning(t *testing.T) {
	const token = "photo-warn-token"
	const allowedGroup int64 = -10066001
	const warnSnippet = "⚠️ Sent as photo — barcode may blur. Resend as File for best quality."

	smallThumb := buildTestImageJPEG(t, 160, 200, image.Rect(10, 10, 150, 190))
	lowResPhoto := buildTestImageJPEG(t, 600, 800, image.Rect(40, 40, 560, 760))
	zeroDimPhoto := buildTestImageJPEG(t, 500, 700, image.Rect(30, 30, 470, 670))

	tg := newMockTelegram(token, "home_print_bot")
	tg.files["photo-thumb"] = smallThumb
	tg.files["photo-large"] = lowResPhoto
	tg.files["photo-zerodim"] = zeroDimPhoto

	tgSrv := httptest.NewServer(tg.handler())
	defer tgSrv.Close()

	printer := &mockIPPPrinter{formatsSupported: []string{"application/pdf"}}
	ippSrv := httptest.NewServer(printer.handler())
	defer ippSrv.Close()

	cfg := writeConfigFiles(t, tgSrv.URL, ippSrv.URL+"/ipp/print", allowedGroup, token)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = app.Run(ctx, cfg, nil) }()

	// 1. Compressed Telegram photo with /print caption (largest PhotoSize 600x800 < 1200/800).
	tg.pushUpdate(map[string]any{
		"update_id": 1,
		"message": map[string]any{
			"message_id": 10,
			"from":       map[string]any{"id": 111},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"caption":    "/print",
			"photo": []map[string]any{
				{"file_id": "photo-thumb", "width": 160, "height": 200, "file_size": len(smallThumb)},
				{"file_id": "photo-large", "width": 600, "height": 800, "file_size": len(lowResPhoto)},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.photos) == 1
	}, "low-res photo preview")

	tg.mu.Lock()
	reqIDs := append([]string(nil), tg.requestedIDs...)
	p1 := tg.photos[0]
	tg.mu.Unlock()

	if len(reqIDs) != 1 || reqIDs[0] != "photo-large" {
		t.Fatalf("expected largest PhotoSize photo-large to be downloaded, got %v", reqIDs)
	}
	if !strings.Contains(p1.Caption, warnSnippet) {
		t.Fatalf("expected warning in preview caption, got %q", p1.Caption)
	}

	// Toggle between Full A4 and ¼ Label and confirm warning is preserved in both captions.
	var toggleBtn inlineButton
	if btn, ok := p1.findButton("¼ Label"); ok && !strings.Contains(btn.Text, "✓") {
		toggleBtn = btn
	} else if btn, ok := p1.findButton("Full A4"); ok && !strings.Contains(btn.Text, "✓") {
		toggleBtn = btn
	} else {
		t.Fatalf("missing inactive mode button in %+v", p1.Buttons)
	}

	tg.pushUpdate(map[string]any{
		"update_id": 2,
		"callback_query": map[string]any{
			"id":   "cb-toggle-1",
			"from": map[string]any{"id": 111},
			"data": toggleBtn.CallbackData,
			"message": map[string]any{
				"message_id": p1.MessageID,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.edited) == 1
	}, "toggled preview media")

	tg.mu.Lock()
	ed1 := tg.edited[0]
	tg.mu.Unlock()
	if !strings.Contains(ed1.Caption, warnSnippet) {
		t.Fatalf("expected warning preserved after toggle, got %q", ed1.Caption)
	}

	// 2. Reply /print to a compressed photo whose PhotoSize omitted width/height (0x0 -> decoded 500x700).
	tg.pushUpdate(map[string]any{
		"update_id": 3,
		"message": map[string]any{
			"message_id": 20,
			"from":       map[string]any{"id": 222},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"text":       "/print",
			"reply_to_message": map[string]any{
				"message_id": 19,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
				"photo": []map[string]any{
					{"file_id": "photo-zerodim", "width": 0, "height": 0, "file_size": len(zeroDimPhoto)},
				},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.photos) == 2
	}, "second low-res photo preview")

	tg.mu.Lock()
	p2 := tg.photos[1]
	tg.mu.Unlock()
	if !strings.Contains(p2.Caption, warnSnippet) {
		t.Fatalf("expected warning for zero-dim PhotoSize falling back to decoded dims, got %q", p2.Caption)
	}

	// 3. Standard Telegram-compressed 1280x960 photo must also trigger the barcode warning.
	tg.files["photo-tg-std"] = buildTestImageJPEG(t, 1280, 960, image.Rect(80, 80, 1200, 880))
	tg.pushUpdate(map[string]any{
		"update_id": 4,
		"message": map[string]any{
			"message_id": 21,
			"from":       map[string]any{"id": 222},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"caption":    "/print",
			"photo": []map[string]any{
				{"file_id": "photo-tg-std", "width": 1280, "height": 960},
			},
		},
	})
	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.photos) == 3
	}, "1280x960 compressed photo preview")
	tg.mu.Lock()
	p3 := tg.photos[2]
	tg.mu.Unlock()
	if !strings.Contains(p3.Caption, warnSnippet) {
		t.Fatalf("expected warning for standard 1280x960 compressed Telegram photo, got %q", p3.Caption)
	}
}

func TestEndToEnd_ImageFileUpload_NoWarning_AndOptionsHiddenInLabelMode(t *testing.T) {
	const token = "file-img-token"
	const allowedGroup int64 = -10066002
	const warnSnippet = "⚠️ Sent as photo"

	// Upload a 600x800 PNG as a Document File (must NOT emit compressed-photo warning).
	fileImg := buildTestImagePNG(t, 600, 800, image.Rect(40, 40, 560, 760))
	tg := newMockTelegram(token, "home_print_bot")
	tg.files["doc-img"] = fileImg

	tgSrv := httptest.NewServer(tg.handler())
	defer tgSrv.Close()

	printer := &mockIPPPrinter{formatsSupported: []string{"application/pdf"}}
	ippSrv := httptest.NewServer(printer.handler())
	defer ippSrv.Close()

	cfg := writeConfigFiles(t, tgSrv.URL, ippSrv.URL+"/ipp/print", allowedGroup, token)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = app.Run(ctx, cfg, nil) }()

	tg.pushUpdate(map[string]any{
		"update_id": 1,
		"message": map[string]any{
			"message_id": 30,
			"from":       map[string]any{"id": 111},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"caption":    "/print",
			"document": map[string]any{
				"file_id":   "doc-img",
				"file_name": "scan.png",
				"mime_type": "image/png",
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.photos) == 1
	}, "file image preview")

	tg.mu.Lock()
	photo := tg.photos[0]
	tg.mu.Unlock()

	if strings.Contains(photo.Caption, warnSnippet) {
		t.Fatalf("File upload must NOT show compressed photo warning, got %q", photo.Caption)
	}

	// Switch to Full A4 if needed, set Copies=2 & Duplex=On, then switch to ¼ Label and print.
	if btn, ok := photo.findButton("Full A4"); ok && !strings.Contains(btn.Text, "✓") {
		tg.pushUpdate(map[string]any{
			"update_id": 2,
			"callback_query": map[string]any{
				"id":   "cb-a4",
				"from": map[string]any{"id": 111},
				"data": btn.CallbackData,
				"message": map[string]any{
					"message_id": photo.MessageID,
					"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
				},
			},
		})
		waitUntil(t, func() bool {
			tg.mu.Lock()
			defer tg.mu.Unlock()
			return len(tg.edited) == 1
		}, "switch to Full A4")
	}

	// Switch to ¼ Label and verify Copies/Double-sided row is hidden.
	var labelBtn inlineButton
	tg.mu.Lock()
	if len(tg.edited) > 0 {
		labelBtn, _ = tg.edited[len(tg.edited)-1].findButton("¼ Label")
	} else {
		labelBtn, _ = photo.findButton("¼ Label")
	}
	tg.mu.Unlock()

	tg.pushUpdate(map[string]any{
		"update_id": 3,
		"callback_query": map[string]any{
			"id":   "cb-lbl",
			"from": map[string]any{"id": 111},
			"data": labelBtn.CallbackData,
			"message": map[string]any{
				"message_id": photo.MessageID,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.edited) >= 1 && func() bool {
			_, ok := tg.edited[len(tg.edited)-1].findButton("✓ ¼ Label")
			return ok
		}()
	}, "switch to ¼ Label")

	tg.mu.Lock()
	lblEdit := tg.edited[len(tg.edited)-1]
	tg.mu.Unlock()
	if len(lblEdit.Buttons) != 2 {
		t.Fatalf("expected 2 button rows in ¼ Label mode (options hidden), got %d: %+v", len(lblEdit.Buttons), lblEdit.Buttons)
	}
	if _, hasDuplex := lblEdit.findButton("Double-sided"); hasDuplex {
		t.Fatalf("expected Double-sided button hidden in ¼ Label mode")
	}
	printBtn, ok := lblEdit.findButton("Print")
	if !ok {
		t.Fatalf("missing Print button in %+v", lblEdit.Buttons)
	}

	tg.pushUpdate(map[string]any{
		"update_id": 4,
		"callback_query": map[string]any{
			"id":   "cb-print-lbl",
			"from": map[string]any{"id": 111},
			"data": printBtn.CallbackData,
			"message": map[string]any{
				"message_id": photo.MessageID,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		printer.mu.Lock()
		defer printer.mu.Unlock()
		return len(printer.jobs) == 1
	}, "label IPP print job")

	printer.mu.Lock()
	job0 := printer.jobs[0]
	printer.mu.Unlock()
	if job0.Copies != 1 || job0.Sides != "one-sided" {
		t.Fatalf("¼ Label job options = (copies=%d, sides=%q), want (1, one-sided)", job0.Copies, job0.Sides)
	}

	// Also verify /print reply to an image Document (high-res, no warning).
	highResImg := buildTestImageJPEG(t, 1600, 1200, image.Rect(100, 100, 1500, 1100))
	tg.mu.Lock()
	tg.files["reply-jpg"] = highResImg
	tg.mu.Unlock()

	tg.pushUpdate(map[string]any{
		"update_id": 5,
		"message": map[string]any{
			"message_id": 35,
			"from":       map[string]any{"id": 111},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"text":       "/print",
			"reply_to_message": map[string]any{
				"message_id": 34,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
				"document": map[string]any{
					"file_id":   "reply-jpg",
					"file_name": "receipt.jpg",
					"mime_type": "image/jpeg",
				},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.photos) == 2
	}, "reply image preview")

	tg.mu.Lock()
	replyPhoto := tg.photos[1]
	tg.mu.Unlock()
	if strings.Contains(replyPhoto.Caption, warnSnippet) {
		t.Fatalf("reply File upload must NOT show warning, got %q", replyPhoto.Caption)
	}
}

func TestEndToEnd_FullA4_CopiesAndDuplexOptions(t *testing.T) {
	const token = "opts-token"
	const allowedGroup int64 = -10066003

	// 1600x900 landscape JPG file -> defaults to ModeA4, no warning.
	jpgBytes := buildTestImageJPEG(t, 1600, 900, image.Rect(50, 50, 1550, 850))
	tg := newMockTelegram(token, "home_print_bot")
	tg.files["a4-jpg"] = jpgBytes

	tgSrv := httptest.NewServer(tg.handler())
	defer tgSrv.Close()

	printer := &mockIPPPrinter{formatsSupported: []string{"application/pdf"}}
	ippSrv := httptest.NewServer(printer.handler())
	defer ippSrv.Close()

	cfg := writeConfigFiles(t, tgSrv.URL, ippSrv.URL+"/ipp/print", allowedGroup, token)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = app.Run(ctx, cfg, nil) }()

	tg.pushUpdate(map[string]any{
		"update_id": 1,
		"message": map[string]any{
			"message_id": 40,
			"from":       map[string]any{"id": 111},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"caption":    "/print",
			"document": map[string]any{
				"file_id":   "a4-jpg",
				"file_name": "landscape.jpg",
				"mime_type": "image/jpeg",
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.photos) == 1
	}, "Full A4 preview")

	tg.mu.Lock()
	photo := tg.photos[0]
	tg.mu.Unlock()

	if len(photo.Buttons) != 3 {
		t.Fatalf("expected 3 button rows in Full A4 mode, got %d: %+v", len(photo.Buttons), photo.Buttons)
	}
	if _, ok := photo.findButton("✓ Full A4"); !ok {
		t.Fatalf("expected [✓ Full A4], got %+v", photo.Buttons)
	}
	if _, ok := photo.findButton("✓ 1"); !ok {
		t.Fatalf("expected default [✓ 1] copies button, got %+v", photo.Buttons)
	}
	copies2Btn, ok := photo.findButton("2")
	if !ok {
		t.Fatalf("expected [2] copies button, got %+v", photo.Buttons)
	}
	duplexBtn, ok := photo.findButton("Double-sided: Off")
	if !ok {
		t.Fatalf("expected [Double-sided: Off] button, got %+v", photo.Buttons)
	}

	// Tap Copies = 2 -> updates reply markup via editMessageReplyMarkup.
	tg.pushUpdate(map[string]any{
		"update_id": 2,
		"callback_query": map[string]any{
			"id":   "cb-copies-2",
			"from": map[string]any{"id": 111},
			"data": copies2Btn.CallbackData,
			"message": map[string]any{
				"message_id": photo.MessageID,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.editedMarkups) == 1
	}, "copies=2 reply markup edit")

	tg.mu.Lock()
	em1 := tg.editedMarkups[0]
	editMediaCount := len(tg.edited)
	tg.mu.Unlock()
	if editMediaCount != 0 {
		t.Fatalf("toggling copies should use editMessageReplyMarkup, not editMessageMedia (got %d)", editMediaCount)
	}
	if _, ok := em1.findButton("✓ 2"); !ok {
		t.Fatalf("expected [✓ 2] after tapping 2, got %+v", em1.Buttons)
	}

	// Tap Double-sided: Off -> turns On.
	tg.pushUpdate(map[string]any{
		"update_id": 3,
		"callback_query": map[string]any{
			"id":   "cb-duplex-on",
			"from": map[string]any{"id": 111},
			"data": duplexBtn.CallbackData,
			"message": map[string]any{
				"message_id": photo.MessageID,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.editedMarkups) == 2
	}, "duplex=on reply markup edit")

	tg.mu.Lock()
	em2 := tg.editedMarkups[1]
	tg.mu.Unlock()
	if _, ok := em2.findButton("Double-sided: On"); !ok {
		t.Fatalf("expected [Double-sided: On], got %+v", em2.Buttons)
	}
	printBtn, ok := em2.findButton("Print")
	if !ok {
		t.Fatalf("missing Print button in %+v", em2.Buttons)
	}

	// Tap Print -> IPP Print-Job must receive copies=2 and sides="two-sided-long-edge".
	tg.pushUpdate(map[string]any{
		"update_id": 4,
		"callback_query": map[string]any{
			"id":   "cb-print-a4",
			"from": map[string]any{"id": 111},
			"data": printBtn.CallbackData,
			"message": map[string]any{
				"message_id": photo.MessageID,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		printer.mu.Lock()
		printerJobs := len(printer.jobs)
		printer.mu.Unlock()
		tg.mu.Lock()
		msgCount := len(tg.messages)
		tg.mu.Unlock()
		return printerJobs == 1 && msgCount == 1
	}, "Full A4 IPP print job and confirmation")

	printer.mu.Lock()
	printedJob := printer.jobs[0]
	printer.mu.Unlock()
	if printedJob.Copies != 2 || printedJob.Sides != "two-sided-long-edge" {
		t.Fatalf("Full A4 IPP options = (copies=%d, sides=%q), want (2, two-sided-long-edge)", printedJob.Copies, printedJob.Sides)
	}
}

func pdfPageCount(t *testing.T, pdfBytes []byte) int {
	t.Helper()
	conf := model.NewDefaultConfiguration()
	conf.ValidationMode = model.ValidationRelaxed
	n, err := api.PageCount(bytes.NewReader(pdfBytes), conf)
	if err != nil {
		t.Fatalf("api.PageCount: %v", err)
	}
	return n
}

func hasInkInRect(img image.Image, x0, y0, x1, y1 int) bool {
	b := img.Bounds()
	x0, y0 = max(x0, b.Min.X), max(y0, b.Min.Y)
	x1, y1 = min(x1, b.Max.X), min(y1, b.Max.Y)
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			r, g, bl, a := img.At(x, y).RGBA()
			if a > 0 && ((r>>8) < 245 || (g>>8) < 245 || (bl>>8) < 245) {
				return true
			}
		}
	}
	return false
}

func TestEndToEnd_NonCommandGroupMedia_IndexedWithoutDownload(t *testing.T) {
	const token = "idx-token"
	const allowedGroup int64 = -10077001

	tg := newMockTelegram(token, "home_print_bot")
	tg.files["plain-pdf"] = buildTestPDF()
	tg.files["plain-img"] = buildTestImageJPEG(t, 1400, 1000, image.Rect(100, 100, 1300, 900))
	tgSrv := httptest.NewServer(tg.handler())
	defer tgSrv.Close()

	printer := &mockIPPPrinter{formatsSupported: []string{"application/pdf"}}
	ippSrv := httptest.NewServer(printer.handler())
	defer ippSrv.Close()

	cfg := writeConfigFiles(t, tgSrv.URL, ippSrv.URL+"/ipp/print", allowedGroup, token)
	clk := &fakeClock{now: time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = app.RunWithOptions(ctx, cfg, nil, app.Options{
			Now:       clk.Now,
			AlbumWait: 30 * time.Millisecond,
		})
	}()

	// Post non-command media in allowed group.
	tg.pushUpdate(map[string]any{
		"update_id": 1,
		"message": map[string]any{
			"message_id": 10,
			"from":       map[string]any{"id": 111},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"document":   map[string]any{"file_id": "plain-pdf", "file_name": "later.pdf", "mime_type": "application/pdf"},
		},
	})
	tg.pushUpdate(map[string]any{
		"update_id": 2,
		"message": map[string]any{
			"message_id": 11,
			"from":       map[string]any{"id": 111},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"document":   map[string]any{"file_id": "plain-img", "file_name": "scan.jpg", "mime_type": "image/jpeg"},
		},
	})
	// Wait a couple poll cycles so updates 1 and 2 are processed.
	time.Sleep(80 * time.Millisecond)

	tg.mu.Lock()
	gfc, dl, ph, msgs := tg.getFileCalls, tg.downloads, len(tg.photos), len(tg.messages)
	tg.mu.Unlock()
	if gfc != 0 || dl != 0 || ph != 0 || msgs != 0 {
		t.Fatalf("expected 0 downloads/replies for non-command media, got getFile=%d dl=%d photos=%d msgs=%d", gfc, dl, ph, msgs)
	}

	// Reply /print to message 11 referencing only message_id (resolved from 1h index).
	tg.pushUpdate(map[string]any{
		"update_id": 3,
		"message": map[string]any{
			"message_id": 12,
			"from":       map[string]any{"id": 111},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"text":       "/print",
			"reply_to_message": map[string]any{
				"message_id": 11,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.photos) == 1
	}, "reply resolved from index")

	tg.mu.Lock()
	dl = tg.downloads
	tg.mu.Unlock()
	if dl != 1 {
		t.Fatalf("expected 1 download after /print reply, got %d", dl)
	}

	// Advance past PendingTTL (1h); message 10 must expire from the index.
	clk.Advance(61 * time.Minute)
	tg.pushUpdate(map[string]any{
		"update_id": 4,
		"message": map[string]any{
			"message_id": 13,
			"from":       map[string]any{"id": 111},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"text":       "/print",
			"reply_to_message": map[string]any{
				"message_id": 10,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})
	time.Sleep(80 * time.Millisecond)

	tg.mu.Lock()
	dlAfter := tg.downloads
	phAfter := len(tg.photos)
	tg.mu.Unlock()
	if dlAfter != 1 || phAfter != 1 {
		t.Fatalf("expected expired indexed media not to download/preview, got dl=%d photos=%d", dlAfter, phAfter)
	}
}

func TestEndToEnd_AlbumCaption_SixLabels_TwoSheets_AndPrint(t *testing.T) {
	const token = "album6-token"
	const allowedGroup int64 = -10077002

	tg := newMockTelegram(token, "home_print_bot")
	for i := 1; i <= 6; i++ {
		id := fmt.Sprintf("lbl-%d", i)
		tg.files[id] = buildLabelInCornerPDF(10, 10, 90, 130)
	}
	tgSrv := httptest.NewServer(tg.handler())
	defer tgSrv.Close()

	printer := &mockIPPPrinter{formatsSupported: []string{"application/pdf"}}
	ippSrv := httptest.NewServer(printer.handler())
	defer ippSrv.Close()

	cfg := writeConfigFiles(t, tgSrv.URL, ippSrv.URL+"/ipp/print", allowedGroup, token)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = app.RunWithOptions(ctx, cfg, nil, app.Options{
			AlbumWait: 60 * time.Millisecond,
		})
	}()

	// Push 6 album messages asynchronously (sibling items arrive within settle window).
	tg.pushUpdate(map[string]any{
		"update_id": 1,
		"message": map[string]any{
			"message_id":     101,
			"from":           map[string]any{"id": 111},
			"chat":           map[string]any{"id": allowedGroup, "type": "supergroup"},
			"media_group_id": "grp-6-labels",
			"caption":        "/print",
			"document":       map[string]any{"file_id": "lbl-1", "file_name": "l1.pdf", "mime_type": "application/pdf"},
		},
	})
	for i := 2; i <= 6; i++ {
		time.Sleep(15 * time.Millisecond)
		tg.pushUpdate(map[string]any{
			"update_id": int64(i),
			"message": map[string]any{
				"message_id":     100 + i,
				"from":           map[string]any{"id": 111},
				"chat":           map[string]any{"id": allowedGroup, "type": "supergroup"},
				"media_group_id": "grp-6-labels",
				"document":       map[string]any{"file_id": fmt.Sprintf("lbl-%d", i), "file_name": fmt.Sprintf("l%d.pdf", i), "mime_type": "application/pdf"},
			},
		})
	}

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.photos) == 1
	}, "unified album preview")

	// Give extra settle time to prove no duplicate jobs are created.
	time.Sleep(100 * time.Millisecond)

	tg.mu.Lock()
	if len(tg.photos) != 1 {
		t.Fatalf("expected exactly 1 combined preview photo, got %d", len(tg.photos))
	}
	photo := tg.photos[0]
	dlCount := tg.downloads
	tg.mu.Unlock()

	if dlCount != 6 {
		t.Fatalf("expected 6 downloads for 6-item album, got %d", dlCount)
	}
	if !strings.Contains(photo.Caption, "¼ Label") {
		t.Fatalf("expected ¼ Label mode caption, got %q", photo.Caption)
	}
	if _, ok := photo.findButton("✓ ¼ Label"); !ok {
		t.Fatalf("expected [✓ ¼ Label] active button, got %+v", photo.Buttons)
	}

	// Unified preview PNG must show both sheets (wider than tall for 2 portrait A4 sheets side-by-side).
	previewImg, err := png.Decode(bytes.NewReader(photo.PhotoBytes))
	if err != nil {
		t.Fatalf("png.Decode(preview): %v", err)
	}
	if previewImg.Bounds().Dx() <= previewImg.Bounds().Dy() {
		t.Fatalf("expected 2-sheet unified preview to be wider than tall, got %v", previewImg.Bounds())
	}

	printBtn, ok := photo.findButton("Print")
	if !ok {
		t.Fatalf("missing Print button in %+v", photo.Buttons)
	}
	tg.pushUpdate(map[string]any{
		"update_id": 20,
		"callback_query": map[string]any{
			"id":   "cb-print-album6",
			"from": map[string]any{"id": 111},
			"data": printBtn.CallbackData,
			"message": map[string]any{
				"message_id": photo.MessageID,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		printer.mu.Lock()
		defer printer.mu.Unlock()
		return len(printer.jobs) == 1
	}, "single IPP Print-Job for 6-label album")

	printer.mu.Lock()
	printedPDF := printer.jobs[0].Payload
	printer.mu.Unlock()

	if pages := pdfPageCount(t, printedPDF); pages != 2 {
		t.Fatalf("expected 2 pages (4 + 2) for 6-label album, got %d", pages)
	}

	// Verify Sheet 1 has all 4 quarters and Sheet 2 has TL+TR only.
	p1Raw, err := render.RenderPagePNG(ctx, printedPDF, 1, 150)
	if err != nil {
		t.Fatalf("RenderPagePNG(1): %v", err)
	}
	p1, _ := png.Decode(bytes.NewReader(p1Raw))
	mx1, my1 := p1.Bounds().Dx()/2, p1.Bounds().Dy()/2
	if !hasInkInRect(p1, 0, 0, mx1-4, my1-4) ||
		!hasInkInRect(p1, mx1+4, 0, p1.Bounds().Dx(), my1-4) ||
		!hasInkInRect(p1, 0, my1+4, mx1-4, p1.Bounds().Dy()) ||
		!hasInkInRect(p1, mx1+4, my1+4, p1.Bounds().Dx(), p1.Bounds().Dy()) {
		t.Fatal("expected ink in all 4 quarters on sheet 1")
	}

	p2Raw, err := render.RenderPagePNG(ctx, printedPDF, 2, 150)
	if err != nil {
		t.Fatalf("RenderPagePNG(2): %v", err)
	}
	p2, _ := png.Decode(bytes.NewReader(p2Raw))
	mx2, my2 := p2.Bounds().Dx()/2, p2.Bounds().Dy()/2
	if !hasInkInRect(p2, 0, 0, mx2-4, my2-4) || !hasInkInRect(p2, mx2+4, 0, p2.Bounds().Dx(), my2-4) {
		t.Fatal("expected ink in TL and TR on sheet 2")
	}
	if hasInkInRect(p2, 0, my2+4, mx2-4, p2.Bounds().Dy()) || hasInkInRect(p2, mx2+4, my2+4, p2.Bounds().Dx(), p2.Bounds().Dy()) {
		t.Fatal("unexpected ink in BL or BR on sheet 2")
	}
}

func TestEndToEnd_AlbumReply_And_TenItemCap(t *testing.T) {
	const token = "albreply-token"
	const allowedGroup int64 = -10077003

	tg := newMockTelegram(token, "home_print_bot")
	for i := 1; i <= 11; i++ {
		tg.files[fmt.Sprintf("cap-%d", i)] = buildLabelInCornerPDF(10, 10, 80, 110)
	}
	tgSrv := httptest.NewServer(tg.handler())
	defer tgSrv.Close()

	printer := &mockIPPPrinter{formatsSupported: []string{"application/pdf"}}
	ippSrv := httptest.NewServer(printer.handler())
	defer ippSrv.Close()

	cfg := writeConfigFiles(t, tgSrv.URL, ippSrv.URL+"/ipp/print", allowedGroup, token)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = app.RunWithOptions(ctx, cfg, nil, app.Options{AlbumWait: 30 * time.Millisecond})
	}()

	// Post an 11-item album WITHOUT /print -> nothing downloaded yet, capped at 10 items.
	for i := 1; i <= 11; i++ {
		tg.pushUpdate(map[string]any{
			"update_id": int64(i),
			"message": map[string]any{
				"message_id":     200 + i,
				"from":           map[string]any{"id": 111},
				"chat":           map[string]any{"id": allowedGroup, "type": "supergroup"},
				"media_group_id": "grp-cap",
				"document":       map[string]any{"file_id": fmt.Sprintf("cap-%d", i), "file_name": fmt.Sprintf("c%d.pdf", i), "mime_type": "application/pdf"},
			},
		})
	}
	time.Sleep(100 * time.Millisecond)

	tg.mu.Lock()
	dlBefore := tg.downloads
	tg.mu.Unlock()
	if dlBefore != 0 {
		t.Fatalf("expected 0 downloads before /print reply, got %d", dlBefore)
	}

	// Reply /print to item #3 (message_id 203), without media_group_id on reply_to_message.
	tg.pushUpdate(map[string]any{
		"update_id": 20,
		"message": map[string]any{
			"message_id": 250,
			"from":       map[string]any{"id": 222},
			"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			"text":       "/print",
			"reply_to_message": map[string]any{
				"message_id": 203,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.photos) == 1
	}, "reply album preview")

	tg.mu.Lock()
	dlAfter := tg.downloads
	reqIDs := append([]string(nil), tg.requestedIDs...)
	photo := tg.photos[0]
	tg.mu.Unlock()

	if dlAfter != 10 {
		t.Fatalf("expected 10 downloads (album capped at 10), got %d (%v)", dlAfter, reqIDs)
	}
	for _, id := range reqIDs {
		if id == "cap-11" {
			t.Fatal("11th item should not be downloaded when album is capped at 10")
		}
	}

	printBtn, _ := photo.findButton("Print")
	tg.pushUpdate(map[string]any{
		"update_id": 21,
		"callback_query": map[string]any{
			"id":   "cb-cap-print",
			"from": map[string]any{"id": 222},
			"data": printBtn.CallbackData,
			"message": map[string]any{
				"message_id": photo.MessageID,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		printer.mu.Lock()
		defer printer.mu.Unlock()
		return len(printer.jobs) == 1
	}, "printed 10-label album")

	printer.mu.Lock()
	printed := printer.jobs[0].Payload
	printer.mu.Unlock()
	if pages := pdfPageCount(t, printed); pages != 3 {
		t.Fatalf("expected 3 sheets for 10 labels (4+4+2), got %d", pages)
	}
}

func TestEndToEnd_Album_FullA4_MixedOrder_And_ModeToggle(t *testing.T) {
	const token = "albmix-token"
	const allowedGroup int64 = -10077004

	// Item 1: PDF with ink in top-left.
	pdf1 := buildCustomPDF([]struct {
		w, h, llx, lly, rw, rh float64
	}{{
		w: 210 * mmToPt, h: 297 * mmToPt,
		llx: 15 * mmToPt, lly: 210 * mmToPt,
		rw: 50 * mmToPt, rh: 50 * mmToPt,
	}})
	// Item 2: low-res compressed photo with ink in lower half (landscape 400x300).
	lowResPhoto := buildTestImageJPEG(t, 400, 300, image.Rect(10, 10, 200, 290))
	// Item 3: PDF with ink in top-right.
	pdf3 := buildCustomPDF([]struct {
		w, h, llx, lly, rw, rh float64
	}{{
		w: 210 * mmToPt, h: 297 * mmToPt,
		llx: 140 * mmToPt, lly: 210 * mmToPt,
		rw: 50 * mmToPt, rh: 50 * mmToPt,
	}})

	tg := newMockTelegram(token, "home_print_bot")
	tg.files["mix-1"] = pdf1
	tg.files["mix-2"] = lowResPhoto
	tg.files["mix-3"] = pdf3
	tgSrv := httptest.NewServer(tg.handler())
	defer tgSrv.Close()

	printer := &mockIPPPrinter{formatsSupported: []string{"application/pdf"}}
	ippSrv := httptest.NewServer(printer.handler())
	defer ippSrv.Close()

	cfg := writeConfigFiles(t, tgSrv.URL, ippSrv.URL+"/ipp/print", allowedGroup, token)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = app.RunWithOptions(ctx, cfg, nil, app.Options{AlbumWait: 40 * time.Millisecond})
	}()

	// Send mixed 3-item album with /print caption on item 1.
	tg.pushUpdate(map[string]any{
		"update_id": 1,
		"message": map[string]any{
			"message_id":     301,
			"from":           map[string]any{"id": 111},
			"chat":           map[string]any{"id": allowedGroup, "type": "supergroup"},
			"media_group_id": "grp-mix",
			"caption":        "/print",
			"document":       map[string]any{"file_id": "mix-1", "file_name": "first.pdf", "mime_type": "application/pdf"},
		},
	})
	tg.pushUpdate(map[string]any{
		"update_id": 2,
		"message": map[string]any{
			"message_id":     302,
			"from":           map[string]any{"id": 111},
			"chat":           map[string]any{"id": allowedGroup, "type": "supergroup"},
			"media_group_id": "grp-mix",
			"photo": []map[string]any{
				{"file_id": "mix-2", "width": 400, "height": 300, "file_size": 12000},
			},
		},
	})
	tg.pushUpdate(map[string]any{
		"update_id": 3,
		"message": map[string]any{
			"message_id":     303,
			"from":           map[string]any{"id": 111},
			"chat":           map[string]any{"id": allowedGroup, "type": "supergroup"},
			"media_group_id": "grp-mix",
			"document":       map[string]any{"file_id": "mix-3", "file_name": "third.pdf", "mime_type": "application/pdf"},
		},
	})

	waitUntil(t, func() bool {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.photos) == 1
	}, "mixed album preview")

	tg.mu.Lock()
	photo := tg.photos[0]
	tg.mu.Unlock()

	if !strings.Contains(photo.Caption, "barcode may blur") {
		t.Fatalf("expected low-res photo warning in album caption, got %q", photo.Caption)
	}

	// Ensure job is in Full A4 mode (toggle if initial mode was ¼ Label).
	printBtn, _ := photo.findButton("Print")
	if a4Btn, ok := photo.findButton("Full A4"); ok && !strings.Contains(a4Btn.Text, "✓") {
		tg.pushUpdate(map[string]any{
			"update_id": 4,
			"callback_query": map[string]any{
				"id":   "cb-mix-a4",
				"from": map[string]any{"id": 111},
				"data": a4Btn.CallbackData,
				"message": map[string]any{
					"message_id": photo.MessageID,
					"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
				},
			},
		})
		waitUntil(t, func() bool {
			tg.mu.Lock()
			defer tg.mu.Unlock()
			return len(tg.edited) == 1
		}, "toggle mixed album to Full A4")

		tg.mu.Lock()
		ed := tg.edited[0]
		tg.mu.Unlock()
		if !strings.Contains(ed.Caption, "Full A4") {
			t.Fatalf("expected Full A4 caption after toggle, got %q", ed.Caption)
		}
		if !strings.Contains(ed.Caption, "barcode may blur") {
			t.Fatalf("expected low-res warning preserved after toggle, got %q", ed.Caption)
		}
		printBtn, _ = ed.findButton("Print")
	}

	// Print in Full A4 -> must send ONE 3-page PDF in exact item order [1, 2, 3].
	tg.pushUpdate(map[string]any{
		"update_id": 5,
		"callback_query": map[string]any{
			"id":   "cb-mix-print",
			"from": map[string]any{"id": 111},
			"data": printBtn.CallbackData,
			"message": map[string]any{
				"message_id": photo.MessageID,
				"chat":       map[string]any{"id": allowedGroup, "type": "supergroup"},
			},
		},
	})

	waitUntil(t, func() bool {
		printer.mu.Lock()
		defer printer.mu.Unlock()
		return len(printer.jobs) == 1
	}, "mixed Full A4 album IPP print")

	printer.mu.Lock()
	printed := printer.jobs[0].Payload
	printer.mu.Unlock()

	if pages := pdfPageCount(t, printed); pages != 3 {
		t.Fatalf("expected 3 pages in ordered Full A4 album PDF, got %d", pages)
	}

	// Page 1: top-left only; Page 3: top-right only.
	p1Raw, _ := render.RenderPagePNG(ctx, printed, 1, 150)
	p1, _ := png.Decode(bytes.NewReader(p1Raw))
	if !hasInkInRect(p1, 0, 0, p1.Bounds().Dx()/2-4, p1.Bounds().Dy()/2) {
		t.Error("expected page 1 ink in top-left")
	}
	if hasInkInRect(p1, p1.Bounds().Dx()/2+4, 0, p1.Bounds().Dx(), p1.Bounds().Dy()/2) {
		t.Error("unexpected ink in top-right on page 1")
	}

	p3Raw, _ := render.RenderPagePNG(ctx, printed, 3, 150)
	p3, _ := png.Decode(bytes.NewReader(p3Raw))
	if !hasInkInRect(p3, p3.Bounds().Dx()/2+4, 0, p3.Bounds().Dx(), p3.Bounds().Dy()/2) {
		t.Error("expected page 3 ink in top-right")
	}
	if hasInkInRect(p3, 0, 0, p3.Bounds().Dx()/2-4, p3.Bounds().Dy()/2) {
		t.Error("unexpected ink in top-left on page 3")
	}
}
