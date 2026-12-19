package render_test

import (
	"bytes"
	"context"
	"fmt"
	"image/png"
	"testing"

	"github.com/dinhdkhoa/printbot/internal/render"
)

// buildTestPDF builds a valid minimal PDF 1.4 document with N pages (A4 595x842 pt)
// containing visible black rectangles so pdftoppm produces non-empty output.
func buildTestPDF(pages int) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")

	offsets := make([]int, 0, 3+pages*2)
	writeObj := func(id int, body string) {
		offsets = append(offsets, buf.Len())
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", id, body)
	}

	writeObj(1, "<< /Type /Catalog /Pages 2 0 R >>")

	var kids bytes.Buffer
	for i := 0; i < pages; i++ {
		pageObjID := 3 + i*2
		fmt.Fprintf(&kids, "%d 0 R ", pageObjID)
	}
	writeObj(2, fmt.Sprintf("<< /Type /Pages /Kids [ %s] /Count %d >>", kids.String(), pages))

	for i := 0; i < pages; i++ {
		pageObjID := 3 + i*2
		contentObjID := pageObjID + 1
		writeObj(pageObjID, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Contents %d 0 R >>", contentObjID))
		stream := fmt.Sprintf("0 0 0 rg 72 700 200 50 re f\n")
		writeObj(contentObjID, fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(stream), stream))
	}

	xrefOffset := buf.Len()
	totalObjs := 1 + len(offsets)
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", totalObjs)
	for _, off := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", totalObjs, xrefOffset)
	return buf.Bytes()
}

func TestPreviewPNG(t *testing.T) {
	pdf := buildTestPDF(1)
	pngBytes, err := render.PreviewPNG(context.Background(), pdf)
	if err != nil {
		t.Fatalf("PreviewPNG() error: %v", err)
	}

	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("png.Decode() error: %v", err)
	}
	b := img.Bounds()
	if b.Dx() < 100 || b.Dy() < 100 {
		t.Fatalf("unexpected PNG dimensions: %dx%d", b.Dx(), b.Dy())
	}
}

func TestRasterizeMono600MultiPage(t *testing.T) {
	pdf := buildTestPDF(2)
	pages, err := render.RasterizeMono600(context.Background(), pdf)
	if err != nil {
		t.Fatalf("RasterizeMono600() error: %v", err)
	}
	if len(pages) != 2 {
		t.Fatalf("len(pages) = %d, want 2", len(pages))
	}
	for i, p := range pages {
		// A4 at 600 DPI is ~4958 x 7017 px
		if p.Width < 4000 || p.Height < 6000 {
			t.Errorf("page %d dimensions = %dx%d, want ~4958x7017", i+1, p.Width, p.Height)
		}
		wantBytesPerLine := (p.Width + 7) / 8
		if p.BytesPerLine != wantBytesPerLine {
			t.Errorf("page %d BytesPerLine = %d, want %d", i+1, p.BytesPerLine, wantBytesPerLine)
		}
		if len(p.Data) != p.BytesPerLine*p.Height {
			t.Errorf("page %d len(Data) = %d, want %d", i+1, len(p.Data), p.BytesPerLine*p.Height)
		}
		// Verify there are non-zero (black) pixels from the drawn rectangle.
		hasInk := false
		for _, b := range p.Data {
			if b != 0 {
				hasInk = true
				break
			}
		}
		if !hasInk {
			t.Errorf("page %d raster has no black pixels", i+1)
		}
	}
}

func TestRenderPagePNG(t *testing.T) {
	pdf := buildTestPDF(2)
	pngBytes, err := render.RenderPagePNG(context.Background(), pdf, 2, 150)
	if err != nil {
		t.Fatalf("RenderPagePNG(page 2) error: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("png.Decode() error: %v", err)
	}
	b := img.Bounds()
	if b.Dx() < 100 || b.Dy() < 100 {
		t.Fatalf("unexpected PNG dimensions: %dx%d", b.Dx(), b.Dy())
	}

	if _, err := render.RenderPagePNG(context.Background(), pdf, 0, 150); err == nil {
		t.Fatal("expected error for invalid page 0")
	}
}

func TestRenderRejectsInvalidPDF(t *testing.T) {
	if _, err := render.PreviewPNG(context.Background(), []byte("not a pdf")); err == nil {
		t.Fatal("expected error for invalid PDF")
	}
}
