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
	"image/png"
	"io"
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
	chatMembers  map[int64]string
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
	mu               sync.Mutex
	formatsSupported []string
	failAttrs        bool
	jobs             []capturedPrintJob
}

func (p *mockIPPPrinter) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		opID := binary.BigEndian.Uint16(body[2:4])
		reqID := binary.BigEndian.Uint32(body[4:8])

		p.mu.Lock()
		fail := p.failAttrs
		formats := append([]string(nil), p.formatsSupported...)
		p.mu.Unlock()

		w.Header().Set("Content-Type", "application/ipp")
		if fail {
			_, _ = w.Write(buildIPPResp(reqID, 0x0500, nil, 0))
			return
		}

		switch opID {
		case 0x000B:
			_, _ = w.Write(buildIPPResp(reqID, 0x0000, map[string][]string{
				"printer-name":              {"Brother HL-L2360DW"},
				"printer-state-reasons":     {"none"},
				"document-format-supported": formats,
			}, 3))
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
		_ = app.RunWithOptions(ctx, cfg, app.Options{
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
		done1 <- app.RunWithOptions(ctx1, cfg, app.Options{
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
		done2 <- app.RunWithOptions(ctx2, cfg, app.Options{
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
		_ = app.RunWithOptions(ctx3, cfg, app.Options{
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
				_ = app.RunWithOptions(ctx, cfg, app.Options{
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
