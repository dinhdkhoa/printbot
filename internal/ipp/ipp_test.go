package ipp_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
			if name == "printer-state-reasons" {
				tag = 0x44
			} else if name == "printer-name" || name == "status-message" {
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
	OpID     uint16
	ReqID    uint32
	DocFmt   string
	Payload  []byte
}

func parseIPPRequest(data []byte) parsedIPPReq {
	opID := binary.BigEndian.Uint16(data[2:4])
	reqID := binary.BigEndian.Uint32(data[4:8])
	pos := 8
	var docFmt string
	var curName string
	for pos < len(data) {
		tag := data[pos]
		pos++
		if tag == 0x03 {
			break
		}
		if tag <= 0x0f {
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
		if curName == "document-format" {
			docFmt = string(val)
		}
	}
	return parsedIPPReq{
		OpID:    opID,
		ReqID:   reqID,
		DocFmt:  docFmt,
		Payload: data[pos:],
	}
}

func decodePWGRasterPage(t *testing.T, stream []byte) (width, height, bpl int, pixels []byte) {
	t.Helper()
	if len(stream) < 4+1796 || string(stream[:4]) != "RaS2" {
		t.Fatalf("missing RaS2 header")
	}
	hdr := stream[4 : 4+1796]
	width = int(binary.BigEndian.Uint32(hdr[372:376]))
	height = int(binary.BigEndian.Uint32(hdr[376:380]))
	bpl = int(binary.BigEndian.Uint32(hdr[392:396]))
	bitsPerPixel := int(binary.BigEndian.Uint32(hdr[388:392]))
	colorSpace := int(binary.BigEndian.Uint32(hdr[400:404]))
	if bitsPerPixel != 1 || colorSpace != 3 {
		t.Fatalf("unexpected bpp=%d colorspace=%d", bitsPerPixel, colorSpace)
	}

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
	return width, height, bpl, pixels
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
	if err := client.PrintJob(context.Background(), "doc.pdf", pdf); err != nil {
		t.Fatalf("PrintJob: %v", err)
	}
	if captured.DocFmt != "application/pdf" {
		t.Errorf("DocFmt = %q, want application/pdf", captured.DocFmt)
	}
	if !bytes.Equal(captured.Payload, pdf) {
		t.Errorf("Print-Job payload mismatch")
	}
}

func TestPrintJobFallsBackToPWGRaster600DPI(t *testing.T) {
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
				"document-format-supported": {"image/pwg-raster", "application/octet-stream"},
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
	if err := client.PrintJob(context.Background(), "label.pdf", pdf); err != nil {
		t.Fatalf("PrintJob: %v", err)
	}
	if captured.DocFmt != "image/pwg-raster" {
		t.Fatalf("DocFmt = %q, want image/pwg-raster", captured.DocFmt)
	}

	expectedPages, err := render.RasterizeMono600(context.Background(), pdf)
	if err != nil {
		t.Fatalf("RasterizeMono600: %v", err)
	}
	w, h, bpl, pixels := decodePWGRasterPage(t, captured.Payload)
	if w != expectedPages[0].Width || h != expectedPages[0].Height || bpl != expectedPages[0].BytesPerLine {
		t.Fatalf("decoded dims %dx%d (bpl=%d), want %dx%d (bpl=%d)", w, h, bpl, expectedPages[0].Width, expectedPages[0].Height, expectedPages[0].BytesPerLine)
	}
	if !bytes.Equal(pixels, expectedPages[0].Data) {
		t.Fatalf("decoded PWG raster pixels do not match pdftoppm mono output")
	}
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
