package app_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dinhdkhoa/printbot/internal/app"
	"github.com/dinhdkhoa/printbot/internal/config"
)

func buildTestPDF() []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, 0, 4)
	w := func(id int, body string) {
		offsets = append(offsets, buf.Len())
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", id, body)
	}
	w(1, "<< /Type /Catalog /Pages 2 0 R >>")
	w(2, "<< /Type /Pages /Kids [ 3 0 R ] /Count 1 >>")
	w(3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Contents 4 0 R >>")
	stream := "0 0 0 rg 100 650 200 60 re f\n"
	w(4, fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(stream), stream))
	xref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 5\n0000000000 65535 f \n")
	for _, off := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size 5 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)
	return buf.Bytes()
}

type sentPhoto struct {
	ChatID       string
	ReplyToMsgID string
	Caption      string
	PhotoBytes   []byte
	CallbackData string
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
	mu           sync.Mutex
	token        string
	botUsername  string
	files        map[string][]byte
	updates      []json.RawMessage
	getFileCalls int
	downloads    int
	photos       []sentPhoto
	messages     []sentMessage
	callbacks    []answeredCB
	failGetMe    bool
	nextMsgID    int
}

func newMockTelegram(token, username string) *mockTelegram {
	return &mockTelegram{
		token:       token,
		botUsername: username,
		files:       make(map[string][]byte),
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
				InlineKeyboard [][]struct {
					Text         string `json:"text"`
					CallbackData string `json:"callback_data"`
				} `json:"inline_keyboard"`
			}
			_ = json.Unmarshal([]byte(r.FormValue("reply_markup")), &markup)
			cbData := ""
			if len(markup.InlineKeyboard) > 0 && len(markup.InlineKeyboard[0]) > 0 {
				cbData = markup.InlineKeyboard[0][0].CallbackData
			}

			m.mu.Lock()
			m.nextMsgID++
			msgID := m.nextMsgID
			m.photos = append(m.photos, sentPhoto{
				ChatID:       r.FormValue("chat_id"),
				ReplyToMsgID: r.FormValue("reply_to_message_id"),
				Caption:      r.FormValue("caption"),
				PhotoBytes:   photoBytes,
				CallbackData: cbData,
			})
			m.mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, msgID)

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
			docFmt, payload := extractPrintJob(body)
			p.mu.Lock()
			p.jobs = append(p.jobs, capturedPrintJob{DocFormat: docFmt, Payload: payload})
			p.mu.Unlock()
			_, _ = w.Write(buildIPPResp(reqID, 0x0000, nil, 0))
		}
	})
}

func extractPrintJob(data []byte) (string, []byte) {
	pos := 8
	var curName, docFmt string
	for pos < len(data) {
		tag := data[pos]
		pos++
		if tag == 0x03 {
			break
		}
		if tag <= 0x0f {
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
		if curName == "document-format" {
			docFmt = string(val)
		}
	}
	return docFmt, data[pos:]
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
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func writeConfigFiles(t *testing.T, tgURL, ippURL string, groupID int64, token string) config.Config {
	t.Helper()
	t.Setenv("TELEGRAM_BOT_TOKEN", "")
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	secPath := filepath.Join(dir, "secrets.env")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf(`
printer_url = %q
group_id = %d
telegram_api_base = %q
`, ippURL, groupID, tgURL)), 0o644); err != nil {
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

	if photo.CallbackData == "" {
		t.Fatal("expected inline Print button callback_data")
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
			"data": photo.CallbackData,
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
	if tg.messages[0].Text != "✅ Printed" {
		t.Errorf("reply text = %q, want ✅ Printed", tg.messages[0].Text)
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
	cbData := tg.photos[0].CallbackData
	tg.mu.Unlock()

	tg.pushUpdate(map[string]any{
		"update_id": 2,
		"callback_query": map[string]any{
			"id":   "cb-pwg",
			"from": map[string]any{"id": 222},
			"data": cbData,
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
	if tg.messages[0].Text != "✅ Printed" {
		t.Errorf("reply text = %q, want ✅ Printed", tg.messages[0].Text)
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
	cbData := tg.photos[0].CallbackData
	tg.mu.Unlock()

	tg.pushUpdate(map[string]any{
		"update_id": 2,
		"callback_query": map[string]any{
			"id":   "cb-sleep",
			"from": map[string]any{"id": 111},
			"data": cbData,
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
	if msg.Text != "✅ Printed" {
		t.Fatalf("got message %q, want ✅ Printed", msg.Text)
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
	printCB := tg.photos[0].CallbackData
	tg.mu.Unlock()

	// Tap Print while out of paper -> must fail immediately with Retry button.
	tg.pushUpdate(map[string]any{
		"update_id": 2,
		"callback_query": map[string]any{
			"id":   "cb-paper-out",
			"from": map[string]any{"id": 111},
			"data": printCB,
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
	if okMsg.Text != "✅ Printed (⚠️ toner low)" {
		t.Fatalf("got confirmation %q, want %q", okMsg.Text, "✅ Printed (⚠️ toner low)")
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
	printCB1 := tg.photos[0].CallbackData
	tg.mu.Unlock()

	clock.Advance(61 * time.Minute)

	tg.pushUpdate(map[string]any{
		"update_id": 2,
		"callback_query": map[string]any{
			"id":   "cb-expired-print",
			"from": map[string]any{"id": 111},
			"data": printCB1,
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
	printCB2 := tg.photos[1].CallbackData
	tg.mu.Unlock()

	tg.pushUpdate(map[string]any{
		"update_id": 4,
		"callback_query": map[string]any{
			"id":   "cb-cover-open",
			"from": map[string]any{"id": 111},
			"data": printCB2,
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
