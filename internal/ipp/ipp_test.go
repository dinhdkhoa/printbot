package ipp_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dinhdkhoa/printbot/internal/ipp"
	"github.com/dinhdkhoa/printbot/internal/render"
)

// minimalPDF returns a valid single-page PDF with a visible black rectangle.
func minimalPDF() []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, 0, 4)
	w := func(id int, body string) {
		offsets = append(offsets, buf.Len())
		buf.WriteString(string(rune('0'+id)) + " 0 obj\n" + body + "\nendobj\n")
	}
	w(1, "<< /Type /Catalog /Pages 2 0 R >>")
	w(2, "<< /Type /Pages /Kids [ 3 0 R ] /Count 1 >>")
	w(3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Contents 4 0 R >>")
	stream := "0 0 0 rg 100 600 150 60 re f\n"
	w(4, "<< /Length 32 >>\nstream\n"+stream+"endstream")
	xref := buf.Len()
	buf.WriteString("xref\n0 5\n0000000000 65535 f \n")
	for _, off := range offsets {
		s := make([]byte, 10)
		for i := 9; i >= 0; i-- {
			s[i] = byte('0' + off%10)
			off /= 10
		}
		buf.Write(s)
		buf.WriteString(" 00000 n \n")
	}
	buf.WriteString("trailer\n<< /Size 5 /Root 1 0 R >>\nstartxref\n")
	buf.WriteString(itoa(xref))
	buf.WriteString("\n%%EOF\n")
	return buf.Bytes()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// testIPPResponse builds a minimal valid binary IPP response frame.
func testIPPResponse(reqID uint32, statusCode uint16, attrs map[string][]string, state int32) []byte {
	var b bytes.Buffer
	b.Write([]byte{0x02, 0x00}) // IPP/2.0
	_ = binary.Write(&b, binary.BigEndian, statusCode)
	_ = binary.Write(&b, binary.BigEndian, reqID)

	// Operation attributes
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
		if state != 0 {
			b.WriteByte(0x04) // printer-attributes-tag
			b.WriteByte(0x23) // enum
			_ = binary.Write(&b, binary.BigEndian, uint16(len("printer-state")))
			b.WriteString("printer-state")
			_ = binary.Write(&b, binary.BigEndian, uint16(4))
			_ = binary.Write(&b, binary.BigEndian, state)
		}

		for name, vals := range attrs {
			tag := byte(0x49)
			switch name {
			case "printer-state-reasons", "pwg-raster-document-type-supported":
				tag = 0x44
			case "printer-name", "status-message":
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

	b.WriteByte(0x03) // end-of-attributes
	return b.Bytes()
}

type parsedIPPReq struct {
	OpID      uint16
	ReqID     uint32
	DocFmt    string
	Copies    int32
	CopiesTag byte
	CopiesGrp byte
	Sides     string
	SidesTag  byte
	SidesGrp  byte
	Payload   []byte
}

func parseIPPRequest(data []byte) parsedIPPReq {
	opID := binary.BigEndian.Uint16(data[2:4])
	reqID := binary.BigEndian.Uint32(data[4:8])
	pos := 8
	var docFmt, sides string
	var copies int32
	var copiesTag, copiesGrp, sidesTag, sidesGrp byte
	var curName string
	var curGroup byte
	for pos < len(data) {
		tag := data[pos]
		pos++
		if tag == 0x03 {
			break
		}
		if tag <= 0x0f {
			curGroup = tag
			curName = ""
			continue
		}
		nameLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		pos += 2
		if nameLen > 0 {
			curName = string(data[pos : pos+nameLen])
			pos += nameLen
		}
		valLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		pos += 2
		val := data[pos : pos+valLen]
		pos += valLen
		switch curName {
		case "document-format":
			docFmt = string(val)
		case "copies":
			copiesTag = tag
			copiesGrp = curGroup
			if len(val) == 4 {
				copies = int32(binary.BigEndian.Uint32(val))
			}
		case "sides":
			sidesTag = tag
			sidesGrp = curGroup
			sides = string(val)
		}
	}
	return parsedIPPReq{
		OpID:      opID,
		ReqID:     reqID,
		DocFmt:    docFmt,
		Copies:    copies,
		CopiesTag: copiesTag,
		CopiesGrp: copiesGrp,
		Sides:     sides,
		SidesTag:  sidesTag,
		SidesGrp:  sidesGrp,
		Payload:   data[pos:],
	}
}

func decodePWGRasterPage(t *testing.T, stream []byte) (width, height, bpp, colorSpace, bpl int, pixels []byte) {
	t.Helper()
	if len(stream) < 4+1796 || string(stream[:4]) != "RaS2" {
		t.Fatalf("missing RaS2 header")
	}
	hdr := stream[4 : 4+1796]
	width = int(binary.BigEndian.Uint32(hdr[372:376]))
	height = int(binary.BigEndian.Uint32(hdr[376:380]))
	bpl = int(binary.BigEndian.Uint32(hdr[392:396]))
	bpp = int(binary.BigEndian.Uint32(hdr[388:392]))
	colorSpace = int(binary.BigEndian.Uint32(hdr[400:404]))

	pos := 4 + 1796
	pixels = make([]byte, 0, bpl*height)
	rowsDecoded := 0
	for rowsDecoded < height && pos < len(stream) {
		repeatLines := int(stream[pos]) + 1
		pos++
		row := make([]byte, 0, bpl)
		for len(row) < bpl {
			c := stream[pos]
			pos++
			if c <= 127 {
				count := int(c) + 1
				val := stream[pos]
				pos++
				for i := 0; i < count; i++ {
					row = append(row, val)
				}
			} else {
				count := 257 - int(c)
				row = append(row, stream[pos:pos+count]...)
				pos += count
			}
		}
		if len(row) != bpl {
			t.Fatalf("decoded row len=%d, want %d", len(row), bpl)
		}
		for i := 0; i < repeatLines; i++ {
			pixels = append(pixels, row...)
			rowsDecoded++
		}
	}
	if rowsDecoded != height {
		t.Fatalf("decoded %d rows, want %d", rowsDecoded, height)
	}
	return width, height, bpp, colorSpace, bpl, pixels
}

func TestGetPrinterAttributesAndPDFPrintJob(t *testing.T) {
	var captured parsedIPPReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/ipp" {
			t.Errorf("Content-Type = %q, want application/ipp", r.Header.Get("Content-Type"))
		}
		body, _ := io.ReadAll(r.Body)
		req := parseIPPRequest(body)
		w.Header().Set("Content-Type", "application/ipp")
		switch req.OpID {
		case 0x000B: // Get-Printer-Attributes
			_, _ = w.Write(testIPPResponse(req.ReqID, 0x0000, map[string][]string{
				"printer-name":              {"Brother HL-L2360DW"},
				"printer-state-reasons":     {"none"},
				"document-format-supported": {"application/pdf", "image/pwg-raster"},
			}, 3))
		case 0x0002: // Print-Job
			captured = req
			_, _ = w.Write(testIPPResponse(req.ReqID, 0x0000, nil, 0))
		default:
			t.Fatalf("unexpected opID 0x%04x", req.OpID)
		}
	}))
	defer srv.Close()

	client, err := ipp.NewClient(srv.URL+"/ipp/print", srv.Client())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	attrs, err := client.GetPrinterAttributes(context.Background())
	if err != nil {
		t.Fatalf("GetPrinterAttributes: %v", err)
	}
	if attrs.State != 3 || attrs.Name != "Brother HL-L2360DW" {
		t.Fatalf("unexpected attrs: %+v", attrs)
	}
	if !attrs.SupportsFormat("application/pdf") {
		t.Fatalf("expected application/pdf support")
	}

	pdf := minimalPDF()
	res, err := client.PrintJob(context.Background(), "doc.pdf", pdf)
	if err != nil {
		t.Fatalf("PrintJob: %v", err)
	}
	if res.TonerLow {
		t.Errorf("expected TonerLow=false")
	}
	if captured.DocFmt != "application/pdf" {
		t.Errorf("DocFmt = %q, want application/pdf", captured.DocFmt)
	}
	if !bytes.Equal(captured.Payload, pdf) {
		t.Errorf("Print-Job payload mismatch")
	}
}

func TestPrintJobFallsBackToPWGRaster600DPI(t *testing.T) {
	t.Run("Brother sgray_8 + srgb_8", func(t *testing.T) {
		var captured parsedIPPReq
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			req := parseIPPRequest(body)
			w.Header().Set("Content-Type", "application/ipp")
			switch req.OpID {
			case 0x000B:
				_, _ = w.Write(testIPPResponse(req.ReqID, 0x0000, map[string][]string{
					"printer-name":                       {"BRWAC50DE353173"},
					"printer-state-reasons":              {"none"},
					"document-format-supported":          {"application/octet-stream", "image/urf", "image/pwg-raster"},
					"pwg-raster-document-type-supported": {"srgb_8", "sgray_8"},
				}, 3))
			case 0x0002:
				captured = req
				_, _ = w.Write(testIPPResponse(req.ReqID, 0x0000, nil, 0))
			}
		}))
		defer srv.Close()

		client, err := ipp.NewClient(srv.URL+"/ipp/print", srv.Client())
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		pdf := minimalPDF()
		if _, err := client.PrintJob(context.Background(), "label.pdf", pdf); err != nil {
			t.Fatalf("PrintJob: %v", err)
		}
		if captured.DocFmt != "image/pwg-raster" {
			t.Fatalf("DocFmt = %q, want image/pwg-raster", captured.DocFmt)
		}

		expectedPages, err := render.RasterizeGray(context.Background(), pdf, 600)
		if err != nil {
			t.Fatalf("RasterizeGray: %v", err)
		}
		w, h, bpp, cs, bpl, pixels := decodePWGRasterPage(t, captured.Payload)
		if bpp != 8 || cs != 18 {
			t.Fatalf("got bpp=%d colorSpace=%d, want bpp=8 colorSpace=18 (sgray_8)", bpp, cs)
		}
		if w != expectedPages[0].Width || h != expectedPages[0].Height || bpl != expectedPages[0].Width {
			t.Fatalf("decoded dims %dx%d (bpl=%d), want %dx%d (bpl=%d)", w, h, bpl, expectedPages[0].Width, expectedPages[0].Height, expectedPages[0].Width)
		}
		if !bytes.Equal(pixels, expectedPages[0].Data) {
			t.Fatalf("decoded PWG sgray_8 raster pixels do not match pdftoppm gray output")
		}
	})

	t.Run("black_1 only fallback", func(t *testing.T) {
		var captured parsedIPPReq
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			req := parseIPPRequest(body)
			w.Header().Set("Content-Type", "application/ipp")
			switch req.OpID {
			case 0x000B:
				_, _ = w.Write(testIPPResponse(req.ReqID, 0x0000, map[string][]string{
					"printer-name":                       {"LegacyPWG"},
					"printer-state-reasons":              {"none"},
					"document-format-supported":          {"image/pwg-raster"},
					"pwg-raster-document-type-supported": {"black_1"},
				}, 3))
			case 0x0002:
				captured = req
				_, _ = w.Write(testIPPResponse(req.ReqID, 0x0000, nil, 0))
			}
		}))
		defer srv.Close()

		client, err := ipp.NewClient(srv.URL+"/ipp/print", srv.Client())
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		pdf := minimalPDF()
		if _, err := client.PrintJob(context.Background(), "label.pdf", pdf); err != nil {
			t.Fatalf("PrintJob: %v", err)
		}

		expectedPages, err := render.RasterizeMono600(context.Background(), pdf)
		if err != nil {
			t.Fatalf("RasterizeMono600: %v", err)
		}
		w, h, bpp, cs, bpl, pixels := decodePWGRasterPage(t, captured.Payload)
		if bpp != 1 || cs != 3 {
			t.Fatalf("got bpp=%d colorSpace=%d, want bpp=1 colorSpace=3 (black_1)", bpp, cs)
		}
		if w != expectedPages[0].Width || h != expectedPages[0].Height || bpl != expectedPages[0].BytesPerLine {
			t.Fatalf("decoded dims %dx%d (bpl=%d), want %dx%d (bpl=%d)", w, h, bpl, expectedPages[0].Width, expectedPages[0].Height, expectedPages[0].BytesPerLine)
		}
		if !bytes.Equal(pixels, expectedPages[0].Data) {
			t.Fatalf("decoded PWG black_1 raster pixels do not match pdftoppm mono output")
		}
	})
}

func TestIPPErrorStatusReturnsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		req := parseIPPRequest(body)
		w.Header().Set("Content-Type", "application/ipp")
		_, _ = w.Write(testIPPResponse(req.ReqID, 0x0500, map[string][]string{
			"status-message": {"server-error-internal-error"},
		}, 0))
	}))
	defer srv.Close()

	client, err := ipp.NewClient(srv.URL+"/ipp/print", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.GetPrinterAttributes(context.Background())
	if err == nil || !strings.Contains(err.Error(), "0x0500") {
		t.Fatalf("expected IPP error containing 0x0500, got %v", err)
	}
}

func TestPrintJobTonerLowWarning(t *testing.T) {
	for _, reason := range []string{"toner-low", "toner-low-warning", "marker-supply-low-report"} {
		t.Run(reason, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				req := parseIPPRequest(body)
				w.Header().Set("Content-Type", "application/ipp")
				switch req.OpID {
				case 0x000B:
					_, _ = w.Write(testIPPResponse(req.ReqID, 0x0000, map[string][]string{
						"printer-name":              {"Brother HL-L2360DW"},
						"printer-state-reasons":     {reason},
						"document-format-supported": {"application/pdf"},
					}, 3))
				case 0x0002:
					_, _ = w.Write(testIPPResponse(req.ReqID, 0x0000, nil, 0))
				}
			}))
			defer srv.Close()

			client, err := ipp.NewClient(srv.URL+"/ipp/print", srv.Client())
			if err != nil {
				t.Fatal(err)
			}
			res, err := client.PrintJob(context.Background(), "doc.pdf", minimalPDF())
			if err != nil {
				t.Fatalf("PrintJob: %v", err)
			}
			if !res.TonerLow {
				t.Fatalf("expected TonerLow=true for reason %q", reason)
			}
		})
	}
}

func TestPrintJobFatalStatesFailImmediatelyWithoutRetry(t *testing.T) {
	cases := []struct {
		name     string
		state    int32
		reasons  []string
		wantText string
	}{
		{
			name:     "media-empty",
			state:    5,
			reasons:  []string{"stopped", "media-empty-error"},
			wantText: "out of paper",
		},
		{
			name:     "media-needed",
			state:    4,
			reasons:  []string{"media-needed"},
			wantText: "out of paper",
		},
		{
			name:     "cover-open",
			state:    5,
			reasons:  []string{"cover-open-error"},
			wantText: "door/cover is open",
		},
		{
			name:     "door-open",
			state:    5,
			reasons:  []string{"door-open"},
			wantText: "door/cover is open",
		},
		{
			name:     "interlock-open",
			state:    5,
			reasons:  []string{"interlock-open-error"},
			wantText: "door/cover is open",
		},
		{
			name:     "marker-supply-empty",
			state:    5,
			reasons:  []string{"marker-supply-empty-error"},
			wantText: "toner is empty",
		},
		{
			name:     "offline",
			state:    5,
			reasons:  []string{"offline"},
			wantText: "offline",
		},
		{
			name:     "shutdown",
			state:    5,
			reasons:  []string{"shutdown"},
			wantText: "shut down",
		},
		{
			name:     "stopped-only",
			state:    5,
			reasons:  []string{"none"},
			wantText: "stopped",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var reqCount atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reqCount.Add(1)
				body, _ := io.ReadAll(r.Body)
				req := parseIPPRequest(body)
				w.Header().Set("Content-Type", "application/ipp")
				if req.OpID != 0x000B {
					t.Fatalf("unexpected Print-Job when pre-print state is fatal")
				}
				_, _ = w.Write(testIPPResponse(req.ReqID, 0x0000, map[string][]string{
					"printer-name":              {"Brother HL-L2360DW"},
					"printer-state-reasons":     tc.reasons,
					"document-format-supported": {"application/pdf"},
				}, tc.state))
			}))
			defer srv.Close()

			now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
			var sleeps int
			client, err := ipp.NewClient(
				srv.URL+"/ipp/print",
				srv.Client(),
				ipp.WithRetryTimeout(2*time.Minute),
				ipp.WithClock(func() time.Time { return now }),
				ipp.WithSleep(func(_ context.Context, d time.Duration) error {
					sleeps++
					now = now.Add(d)
					return nil
				}),
			)
			if err != nil {
				t.Fatal(err)
			}

			_, err = client.PrintJob(context.Background(), "doc.pdf", minimalPDF())
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(strings.ToLower(err.Error()), tc.wantText) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantText)
			}
			if reqCount.Load() != 1 {
				t.Fatalf("expected exactly 1 request (no retry on fatal state), got %d", reqCount.Load())
			}
			if sleeps != 0 {
				t.Fatalf("expected 0 sleeps on fatal state, got %d", sleeps)
			}
		})
	}
}

func TestPrintJobRetriesTransientFailuresAndRecovers(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		body, _ := io.ReadAll(r.Body)
		req := parseIPPRequest(body)
		switch {
		case n == 1:
			// Simulate abrupt TCP disconnect (EOF / transport error)
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, err := hj.Hijack()
				if err == nil {
					_ = conn.Close()
					return
				}
			}
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case n == 2:
			http.Error(w, "printer waking up", http.StatusServiceUnavailable)
		case req.OpID == 0x000B:
			w.Header().Set("Content-Type", "application/ipp")
			_, _ = w.Write(testIPPResponse(req.ReqID, 0x0000, map[string][]string{
				"printer-name":              {"Brother HL-L2360DW"},
				"printer-state-reasons":     {"toner-low-warning"},
				"document-format-supported": {"application/pdf"},
			}, 3))
		case n == 4 && req.OpID == 0x0002:
			// Simulate IPP server-error-busy (0x0507) on first Print-Job submission
			w.Header().Set("Content-Type", "application/ipp")
			_, _ = w.Write(testIPPResponse(req.ReqID, 0x0507, map[string][]string{
				"status-message": {"server-error-busy"},
			}, 0))
		case req.OpID == 0x0002:
			w.Header().Set("Content-Type", "application/ipp")
			_, _ = w.Write(testIPPResponse(req.ReqID, 0x0000, nil, 0))
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	var slept time.Duration
	client, err := ipp.NewClient(
		srv.URL+"/ipp/print",
		srv.Client(),
		ipp.WithRetryTimeout(2*time.Minute),
		ipp.WithClock(func() time.Time { return now }),
		ipp.WithSleep(func(_ context.Context, d time.Duration) error {
			slept += d
			now = now.Add(d)
			return nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	res, err := client.PrintJob(context.Background(), "doc.pdf", minimalPDF())
	if err != nil {
		t.Fatalf("expected recovery, got error: %v", err)
	}
	if !res.TonerLow {
		t.Errorf("expected TonerLow=true after recovery")
	}
	if slept == 0 || slept >= 2*time.Minute {
		t.Errorf("unexpected total backoff slept=%v", slept)
	}
}

func TestPrintJobExhaustsRetryBudgetOnUnreachablePrinter(t *testing.T) {
	// Start and immediately close a server so TCP dial fails with connection refused.
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL + "/ipp/print"
	srv.Close()

	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	var slept time.Duration
	var sleeps int
	client, err := ipp.NewClient(
		url,
		nil,
		ipp.WithRetryTimeout(2*time.Minute),
		ipp.WithClock(func() time.Time { return now }),
		ipp.WithSleep(func(_ context.Context, d time.Duration) error {
			sleeps++
			slept += d
			now = now.Add(d)
			return nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	_, err = client.PrintJob(context.Background(), "doc.pdf", minimalPDF())
	if err == nil {
		t.Fatal("expected error after exhausting retry budget")
	}
	var pe *ipp.PrinterError
	if !errors.As(err, &pe) || !pe.Retryable {
		t.Fatalf("expected retryable PrinterError, got %T (%v)", err, err)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "unreachable") {
		t.Fatalf("expected unreachable in error, got %v", err)
	}
	if slept != 2*time.Minute {
		t.Fatalf("expected total sleep == 2m, got %v (sleeps=%d)", slept, sleeps)
	}
	if sleeps < 5 {
		t.Fatalf("expected multiple backoff sleeps across 2m, got %d", sleeps)
	}
}

func TestPrintJobZeroRetryBudgetFailsOnFirstTransientError(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	client, err := ipp.NewClient(srv.URL+"/ipp/print", srv.Client(), ipp.WithRetryTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.PrintJob(context.Background(), "doc.pdf", minimalPDF())
	if err == nil {
		t.Fatal("expected error")
	}
	if attempts.Load() != 1 {
		t.Fatalf("expected 1 attempt with zero retry budget, got %d", attempts.Load())
	}
}

func TestPrintJobCancelsDuringBackoffSleep(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "waking up", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	client, err := ipp.NewClient(
		srv.URL+"/ipp/print",
		srv.Client(),
		ipp.WithRetryTimeout(2*time.Minute),
		ipp.WithSleep(func(sleepCtx context.Context, _ time.Duration) error {
			cancel()
			<-sleepCtx.Done()
			return sleepCtx.Err()
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	_, err = client.PrintJob(ctx, "doc.pdf", minimalPDF())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestPrintJobPWGRasterRetriesBusyPrintJob(t *testing.T) {
	var printCalls atomic.Int32
	var captured parsedIPPReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		req := parseIPPRequest(body)
		w.Header().Set("Content-Type", "application/ipp")
		switch req.OpID {
		case 0x000B:
			_, _ = w.Write(testIPPResponse(req.ReqID, 0x0000, map[string][]string{
				"printer-name":              {"Brother HL-L2360DW"},
				"printer-state-reasons":     {"none"},
				"document-format-supported": {"image/pwg-raster"},
			}, 3))
		case 0x0002:
			if printCalls.Add(1) == 1 {
				_, _ = w.Write(testIPPResponse(req.ReqID, 0x0507, nil, 0))
				return
			}
			captured = req
			_, _ = w.Write(testIPPResponse(req.ReqID, 0x0000, nil, 0))
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	client, err := ipp.NewClient(
		srv.URL+"/ipp/print",
		srv.Client(),
		ipp.WithRetryTimeout(2*time.Minute),
		ipp.WithClock(func() time.Time { return now }),
		ipp.WithSleep(func(_ context.Context, d time.Duration) error {
			now = now.Add(d)
			return nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := client.PrintJob(context.Background(), "label.pdf", minimalPDF()); err != nil {
		t.Fatalf("PrintJob: %v", err)
	}
	if printCalls.Load() != 2 {
		t.Fatalf("expected 2 Print-Job calls, got %d", printCalls.Load())
	}
	if captured.DocFmt != "image/pwg-raster" {
		t.Fatalf("DocFmt = %q, want image/pwg-raster", captured.DocFmt)
	}
}

func TestPrintJobWithOptionsEncodesJobAttributes(t *testing.T) {
	cases := []struct {
		name       string
		opts       ipp.PrintOptions
		wantCopies int32
		wantSides  string
	}{
		{
			name:       "default zero options",
			opts:       ipp.PrintOptions{},
			wantCopies: 1,
			wantSides:  "one-sided",
		},
		{
			name:       "copies 2 duplex on",
			opts:       ipp.PrintOptions{Copies: 2, Duplex: true},
			wantCopies: 2,
			wantSides:  "two-sided-long-edge",
		},
		{
			name:       "copies 3 single-sided",
			opts:       ipp.PrintOptions{Copies: 3, Duplex: false},
			wantCopies: 3,
			wantSides:  "one-sided",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var captured parsedIPPReq
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				req := parseIPPRequest(body)
				w.Header().Set("Content-Type", "application/ipp")
				switch req.OpID {
				case 0x000B:
					_, _ = w.Write(testIPPResponse(req.ReqID, 0x0000, map[string][]string{
						"printer-name":              {"Brother HL-L2360DW"},
						"printer-state-reasons":     {"none"},
						"document-format-supported": {"application/pdf"},
					}, 3))
				case 0x0002:
					captured = req
					_, _ = w.Write(testIPPResponse(req.ReqID, 0x0000, nil, 0))
				}
			}))
			defer srv.Close()

			client, err := ipp.NewClient(srv.URL+"/ipp/print", srv.Client())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.PrintJobWithOptions(context.Background(), "doc.pdf", minimalPDF(), tc.opts); err != nil {
				t.Fatalf("PrintJobWithOptions: %v", err)
			}

			if captured.CopiesGrp != 0x02 || captured.CopiesTag != 0x21 || captured.Copies != tc.wantCopies {
				t.Fatalf("copies = (grp=0x%02x, tag=0x%02x, val=%d), want (0x02, 0x21, %d)",
					captured.CopiesGrp, captured.CopiesTag, captured.Copies, tc.wantCopies)
			}
			if captured.SidesGrp != 0x02 || captured.SidesTag != 0x44 || captured.Sides != tc.wantSides {
				t.Fatalf("sides = (grp=0x%02x, tag=0x%02x, val=%q), want (0x02, 0x44, %q)",
					captured.SidesGrp, captured.SidesTag, captured.Sides, tc.wantSides)
			}
		})
	}
}
