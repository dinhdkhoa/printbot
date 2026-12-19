package layout_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"testing"

	"github.com/dinhdkhoa/printbot/internal/job"
	"github.com/dinhdkhoa/printbot/internal/layout"
	"github.com/dinhdkhoa/printbot/internal/render"
	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
)

const mmToPt = 72.0 / 25.4

type rectSpec struct {
	llx, lly, w, h float64
}

func buildPDFWithPages(pages []struct {
	pageW, pageH float64
	rotate       int
	rects        []rectSpec
}) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")

	offsets := make([]int, 0, 2+len(pages)*2)
	writeObj := func(id int, body string) {
		offsets = append(offsets, buf.Len())
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", id, body)
	}

	writeObj(1, "<< /Type /Catalog /Pages 2 0 R >>")

	var kids bytes.Buffer
	for i := range pages {
		fmt.Fprintf(&kids, "%d 0 R ", 3+i*2)
	}
	writeObj(2, fmt.Sprintf("<< /Type /Pages /Kids [ %s] /Count %d >>", kids.String(), len(pages)))

	for i, p := range pages {
		pageID := 3 + i*2
		contentID := pageID + 1
		rotPart := ""
		if p.rotate != 0 {
			rotPart = fmt.Sprintf(" /Rotate %d", p.rotate)
		}
		writeObj(pageID, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.2f %.2f]%s /Contents %d 0 R >>",
			p.pageW, p.pageH, rotPart, contentID))
		var stream bytes.Buffer
		stream.WriteString("0 0 0 rg\n")
		for _, r := range p.rects {
			fmt.Fprintf(&stream, "%.2f %.2f %.2f %.2f re f\n", r.llx, r.lly, r.w, r.h)
		}
		s := stream.String()
		writeObj(contentID, fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(s), s))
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

func singleA4RectPDF(llxMM, llyMM, wMM, hMM float64) []byte {
	return buildPDFWithPages([]struct {
		pageW, pageH float64
		rotate       int
		rects        []rectSpec
	}{{
		pageW: 210 * mmToPt,
		pageH: 297 * mmToPt,
		rects: []rectSpec{{
			llx: llxMM * mmToPt,
			lly: llyMM * mmToPt,
			w:   wMM * mmToPt,
			h:   hMM * mmToPt,
		}},
	}})
}

func decodePNG(t *testing.T, b []byte) image.Image {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	return img
}

func isInk(c color.Color) bool {
	r, g, b, a := c.RGBA()
	if a == 0 {
		return false
	}
	return (r>>8) < 245 || (g>>8) < 245 || (b>>8) < 245
}

func bboxInSubrect(img image.Image, x0, y0, x1, y1 int) (image.Rectangle, bool) {
	b := img.Bounds()
	if x0 < b.Min.X {
		x0 = b.Min.X
	}
	if y0 < b.Min.Y {
		y0 = b.Min.Y
	}
	if x1 > b.Max.X {
		x1 = b.Max.X
	}
	if y1 > b.Max.Y {
		y1 = b.Max.Y
	}
	minX, minY := x1, y1
	maxX, maxY := x0-1, y0-1
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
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
		return image.Rectangle{}, false
	}
	return image.Rect(minX, minY, maxX+1, maxY+1), true
}

func TestDetectContentBBox(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 200, 300))
	for y := 0; y < 300; y++ {
		for x := 0; x < 200; x++ {
			// Near-white background
			img.SetRGBA(x, y, color.RGBA{R: 252, G: 252, B: 252, A: 255})
		}
	}
	if _, ok := layout.DetectContentBBox(img); ok {
		t.Fatal("expected blank near-white image to have no content bbox")
	}

	for y := 50; y < 150; y++ {
		for x := 40; x < 120; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 20, G: 20, B: 20, A: 255})
		}
	}
	got, ok := layout.DetectContentBBox(img)
	if !ok {
		t.Fatal("expected content bbox to be detected")
	}
	want := image.Rect(40, 50, 120, 150)
	if got != want {
		t.Fatalf("DetectContentBBox = %v, want %v", got, want)
	}
}

func TestGuessMode(t *testing.T) {
	ctx := context.Background()

	// 1. A4 page with embedded 95x140mm label in bottom-right -> ModeLabel
	embeddedLabel := singleA4RectPDF(105, 20, 95, 140)
	m, err := layout.GuessMode(ctx, embeddedLabel)
	if err != nil {
		t.Fatalf("GuessMode(embeddedLabel): %v", err)
	}
	if m != job.ModeLabel {
		t.Errorf("embeddedLabel GuessMode = %q, want %q", m, job.ModeLabel)
	}

	// 2. Standalone 100x150mm label page -> ModeLabel
	standaloneLabel := buildPDFWithPages([]struct {
		pageW, pageH float64
		rotate       int
		rects        []rectSpec
	}{{
		pageW: 100 * mmToPt,
		pageH: 150 * mmToPt,
		rects: []rectSpec{{llx: 5 * mmToPt, lly: 5 * mmToPt, w: 90 * mmToPt, h: 140 * mmToPt}},
	}})
	m, err = layout.GuessMode(ctx, standaloneLabel)
	if err != nil {
		t.Fatalf("GuessMode(standaloneLabel): %v", err)
	}
	if m != job.ModeLabel {
		t.Errorf("standaloneLabel GuessMode = %q, want %q", m, job.ModeLabel)
	}

	// 3. Full A4 document (content 170x240mm) -> ModeA4
	fullDoc := singleA4RectPDF(20, 30, 170, 240)
	m, err = layout.GuessMode(ctx, fullDoc)
	if err != nil {
		t.Fatalf("GuessMode(fullDoc): %v", err)
	}
	if m != job.ModeA4 {
		t.Errorf("fullDoc GuessMode = %q, want %q", m, job.ModeA4)
	}

	// 4. Multi-page A4 document (even with small content) -> ModeA4
	multiPage := buildPDFWithPages([]struct {
		pageW, pageH float64
		rotate       int
		rects        []rectSpec
	}{
		{pageW: 210 * mmToPt, pageH: 297 * mmToPt, rects: []rectSpec{{llx: 20 * mmToPt, lly: 20 * mmToPt, w: 80 * mmToPt, h: 100 * mmToPt}}},
		{pageW: 210 * mmToPt, pageH: 297 * mmToPt, rects: []rectSpec{{llx: 20 * mmToPt, lly: 20 * mmToPt, w: 80 * mmToPt, h: 100 * mmToPt}}},
	})
	m, err = layout.GuessMode(ctx, multiPage)
	if err != nil {
		t.Fatalf("GuessMode(multiPage): %v", err)
	}
	if m != job.ModeA4 {
		t.Errorf("multiPage GuessMode = %q, want %q", m, job.ModeA4)
	}
}

func TestLayoutQuarterLabel_CropPreserve100PercentAndCutLines(t *testing.T) {
	ctx := context.Background()

	// 90x130mm label placed in the bottom-right corner of an A4 PDF.
	inPDF := singleA4RectPDF(110, 20, 90, 130)

	outPDF, err := layout.LayoutQuarterLabel(ctx, inPDF)
	if err != nil {
		t.Fatalf("LayoutQuarterLabel: %v", err)
	}

	conf := model.NewDefaultConfiguration()
	conf.ValidationMode = model.ValidationRelaxed
	dims, err := api.PageDims(bytes.NewReader(outPDF), conf)
	if err != nil {
		t.Fatalf("PageDims: %v", err)
	}
	if len(dims) != 1 {
		t.Fatalf("expected 1 output page, got %d", len(dims))
	}
	if math.Abs(dims[0].Width-layout.A4WidthPt) > 1.0 || math.Abs(dims[0].Height-layout.A4HeightPt) > 1.0 {
		t.Fatalf("output dims = %.2fx%.2f, want A4 %.2fx%.2f", dims[0].Width, dims[0].Height, layout.A4WidthPt, layout.A4HeightPt)
	}

	pngBytes, err := render.PreviewPNG(ctx, outPDF)
	if err != nil {
		t.Fatalf("PreviewPNG(outPDF): %v", err)
	}
	img := decodePNG(t, pngBytes)
	b := img.Bounds()
	midX := b.Dx() / 2
	midY := b.Dy() / 2

	// Check label inside top-left quarter (excluding cut lines at midX, midY).
	labelBox, ok := bboxInSubrect(img, 0, 0, midX-4, midY-4)
	if !ok {
		t.Fatal("expected label ink in top-left quarter")
	}
	gotWMM := float64(labelBox.Dx()) / float64(b.Dx()) * 210.0
	gotHMM := float64(labelBox.Dy()) / float64(b.Dy()) * 297.0
	if math.Abs(gotWMM-90.0) > 1.5 || math.Abs(gotHMM-130.0) > 1.5 {
		t.Fatalf("rendered label size = %.2f x %.2f mm, want ~90.0 x 130.0 mm (100%% scale)", gotWMM, gotHMM)
	}

	// Verify dashed vertical cut line at x=midX (top half) has both ink and white gaps.
	vInk, vWhite := 0, 0
	for y := 10; y < midY-4; y++ {
		hit := false
		for dx := -2; dx <= 2; dx++ {
			if isInk(img.At(midX+dx, y)) {
				hit = true
				break
			}
		}
		if hit {
			vInk++
		} else {
			vWhite++
		}
	}
	if vInk < 20 || vWhite < 20 {
		t.Fatalf("expected dashed vertical cut line in top half, got ink=%d white=%d", vInk, vWhite)
	}

	// Verify dashed horizontal cut line at y=midY (left half) has both ink and white gaps.
	hInk, hWhite := 0, 0
	for x := 10; x < midX-4; x++ {
		hit := false
		for dy := -2; dy <= 2; dy++ {
			if isInk(img.At(x, midY+dy)) {
				hit = true
				break
			}
		}
		if hit {
			hInk++
		} else {
			hWhite++
		}
	}
	if hInk < 20 || hWhite < 20 {
		t.Fatalf("expected dashed horizontal cut line in left half, got ink=%d white=%d", hInk, hWhite)
	}

	// Verify unused bottom-right quarter has NO ink.
	if _, hasBR := bboxInSubrect(img, midX+5, midY+5, b.Dx(), b.Dy()); hasBR {
		t.Fatal("expected unused bottom-right quarter to be blank")
	}
}

func TestLayoutQuarterLabel_Shopee100x148_Stays100Percent(t *testing.T) {
	ctx := context.Background()
	inPDF := singleA4RectPDF(30, 50, 100, 148)

	outPDF, err := layout.LayoutQuarterLabel(ctx, inPDF)
	if err != nil {
		t.Fatalf("LayoutQuarterLabel: %v", err)
	}
	img := decodePNG(t, mustPreviewPNG(t, outPDF))
	b := img.Bounds()
	labelBox, ok := bboxInSubrect(img, 0, 0, b.Dx()/2-4, b.Dy()/2-4)
	if !ok {
		t.Fatal("expected label ink in top-left quarter")
	}
	gotWMM := float64(labelBox.Dx()) / float64(b.Dx()) * 210.0
	gotHMM := float64(labelBox.Dy()) / float64(b.Dy()) * 297.0
	if math.Abs(gotWMM-100.0) > 1.5 || math.Abs(gotHMM-148.0) > 1.5 {
		t.Fatalf("rendered Shopee label = %.2f x %.2f mm, want ~100 x 148 mm (100%% scale)", gotWMM, gotHMM)
	}
}

func TestLayoutQuarterLabel_Rotates90WhenWiderThanTall(t *testing.T) {
	ctx := context.Background()
	// Landscape label 140mm wide x 85mm tall -> rotating 90° makes it 85x140mm, fitting at 100%!
	inPDF := singleA4RectPDF(20, 100, 140, 85)

	outPDF, err := layout.LayoutQuarterLabel(ctx, inPDF)
	if err != nil {
		t.Fatalf("LayoutQuarterLabel: %v", err)
	}
	img := decodePNG(t, mustPreviewPNG(t, outPDF))
	b := img.Bounds()
	labelBox, ok := bboxInSubrect(img, 0, 0, b.Dx()/2-4, b.Dy()/2-4)
	if !ok {
		t.Fatal("expected label ink in top-left quarter")
	}
	gotWMM := float64(labelBox.Dx()) / float64(b.Dx()) * 210.0
	gotHMM := float64(labelBox.Dy()) / float64(b.Dy()) * 297.0
	if math.Abs(gotWMM-85.0) > 1.5 || math.Abs(gotHMM-140.0) > 1.5 {
		t.Fatalf("expected rotated 85 x 140 mm label, got %.2f x %.2f mm", gotWMM, gotHMM)
	}
}

func TestLayoutQuarterLabel_OversizedShrinksAndTinyNeverEnlarges(t *testing.T) {
	ctx := context.Background()

	// Oversized: 160x220mm -> must shrink to fit <= 105x148.5mm (~105x144.4mm)
	oversized := singleA4RectPDF(20, 30, 160, 220)
	outOver, err := layout.LayoutQuarterLabel(ctx, oversized)
	if err != nil {
		t.Fatalf("LayoutQuarterLabel(oversized): %v", err)
	}
	imgOver := decodePNG(t, mustPreviewPNG(t, outOver))
	bOver := imgOver.Bounds()
	boxOver, ok := bboxInSubrect(imgOver, 0, 0, bOver.Dx()/2-2, bOver.Dy()/2-2)
	if !ok {
		t.Fatal("expected oversized label in top-left quarter")
	}
	if _, spillR := bboxInSubrect(imgOver, bOver.Dx()/2+4, 0, bOver.Dx(), bOver.Dy()); spillR {
		t.Fatal("oversized label spilled into right half")
	}
	if _, spillB := bboxInSubrect(imgOver, 0, bOver.Dy()/2+4, bOver.Dx(), bOver.Dy()); spillB {
		t.Fatal("oversized label spilled into bottom half")
	}
	wOver := float64(boxOver.Dx()) / float64(bOver.Dx()) * 210.0
	hOver := float64(boxOver.Dy()) / float64(bOver.Dy()) * 297.0
	if wOver > 105.5 || hOver > 149.0 {
		t.Fatalf("oversized label exceeded quarter bounds: %.2f x %.2f mm", wOver, hOver)
	}

	// Tiny: 40x50mm -> must stay ~40x50mm, never enlarged
	tiny := singleA4RectPDF(50, 50, 40, 50)
	outTiny, err := layout.LayoutQuarterLabel(ctx, tiny)
	if err != nil {
		t.Fatalf("LayoutQuarterLabel(tiny): %v", err)
	}
	imgTiny := decodePNG(t, mustPreviewPNG(t, outTiny))
	bTiny := imgTiny.Bounds()
	boxTiny, ok := bboxInSubrect(imgTiny, 0, 0, bTiny.Dx()/2-4, bTiny.Dy()/2-4)
	if !ok {
		t.Fatal("expected tiny label in top-left quarter")
	}
	wTiny := float64(boxTiny.Dx()) / float64(bTiny.Dx()) * 210.0
	hTiny := float64(boxTiny.Dy()) / float64(bTiny.Dy()) * 297.0
	if math.Abs(wTiny-40.0) > 1.5 || math.Abs(hTiny-50.0) > 1.5 {
		t.Fatalf("tiny label should stay ~40x50mm (never enlarged), got %.2f x %.2f mm", wTiny, hTiny)
	}
}

func TestLayoutQuarterLabel_SourcePageRotate90(t *testing.T) {
	ctx := context.Background()
	// Source page is 297x210mm with /Rotate 90 (visually portrait 210x297mm).
	// Unrotated rect [llx=20mm, lly=110mm, w=130mm, h=80mm] after /Rotate 90 CW becomes visually 80mm wide x 130mm tall!
	rotPDF := buildPDFWithPages([]struct {
		pageW, pageH float64
		rotate       int
		rects        []rectSpec
	}{{
		pageW:  297 * mmToPt,
		pageH:  210 * mmToPt,
		rotate: 90,
		rects:  []rectSpec{{llx: 20 * mmToPt, lly: 110 * mmToPt, w: 130 * mmToPt, h: 80 * mmToPt}},
	}})

	outPDF, err := layout.LayoutQuarterLabel(ctx, rotPDF)
	if err != nil {
		t.Fatalf("LayoutQuarterLabel(rot90): %v", err)
	}
	img := decodePNG(t, mustPreviewPNG(t, outPDF))
	b := img.Bounds()
	box, ok := bboxInSubrect(img, 0, 0, b.Dx()/2-4, b.Dy()/2-4)
	if !ok {
		t.Fatal("expected rotated label in top-left quarter")
	}
	gotW := float64(box.Dx()) / float64(b.Dx()) * 210.0
	gotH := float64(box.Dy()) / float64(b.Dy()) * 297.0
	if math.Abs(gotW-80.0) > 1.5 || math.Abs(gotH-130.0) > 1.5 {
		t.Fatalf("expected 80 x 130 mm visually upright label, got %.2f x %.2f mm", gotW, gotH)
	}
}

func TestBuildLabelSheets_MultiLabelPacking(t *testing.T) {
	ctx := context.Background()
	raw := singleA4RectPDF(30, 30, 80, 110)
	lbl, err := layout.PrepareLabel(ctx, raw)
	if err != nil {
		t.Fatalf("PrepareLabel: %v", err)
	}

	sheetPDF, err := layout.BuildLabelSheets([]layout.PreparedLabel{lbl, lbl, lbl, lbl, lbl})
	if err != nil {
		t.Fatalf("BuildLabelSheets: %v", err)
	}
	conf := model.NewDefaultConfiguration()
	conf.ValidationMode = model.ValidationRelaxed
	cnt, err := api.PageCount(bytes.NewReader(sheetPDF), conf)
	if err != nil {
		t.Fatalf("PageCount: %v", err)
	}
	if cnt != 2 {
		t.Fatalf("expected 2 sheets for 5 labels, got %d", cnt)
	}

	// Verify all 4 quadrants on page 1 have label ink.
	p1 := decodePNG(t, mustPreviewPNG(t, sheetPDF))
	b := p1.Bounds()
	mx, my := b.Dx()/2, b.Dy()/2
	quads := []struct {
		name           string
		x0, y0, x1, y1 int
	}{
		{"TL", 0, 0, mx - 4, my - 4},
		{"TR", mx + 4, 0, b.Dx(), my - 4},
		{"BL", 0, my + 4, mx - 4, b.Dy()},
		{"BR", mx + 4, my + 4, b.Dx(), b.Dy()},
	}
	for _, q := range quads {
		if _, ok := bboxInSubrect(p1, q.x0, q.y0, q.x1, q.y1); !ok {
			t.Errorf("expected label in %s quarter on sheet 1", q.name)
		}
	}
}

func mustPreviewPNG(t *testing.T, pdf []byte) []byte {
	t.Helper()
	b, err := render.PreviewPNG(context.Background(), pdf)
	if err != nil {
		t.Fatalf("PreviewPNG: %v", err)
	}
	return b
}

func drawRectImage(w, h int, rect image.Rectangle) *image.RGBA {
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
	return img
}

func encodePNGWithRect(t *testing.T, w, h int, rect image.Rectangle, dpi int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, drawRectImage(w, h, rect)); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	raw := buf.Bytes()
	if dpi <= 0 {
		return raw
	}
	// Insert pHYs chunk immediately after IHDR (8-byte sig + 25-byte IHDR = 33).
	ppm := uint32(math.Round(float64(dpi) / 0.0254))
	var phys [9]byte
	binary.BigEndian.PutUint32(phys[0:4], ppm)
	binary.BigEndian.PutUint32(phys[4:8], ppm)
	phys[8] = 1 // meter

	var chunk bytes.Buffer
	_ = binary.Write(&chunk, binary.BigEndian, uint32(9))
	chunk.WriteString("pHYs")
	chunk.Write(phys[:])
	crc := crc32.ChecksumIEEE(append([]byte("pHYs"), phys[:]...))
	_ = binary.Write(&chunk, binary.BigEndian, crc)

	var out bytes.Buffer
	out.Write(raw[:33])
	out.Write(chunk.Bytes())
	out.Write(raw[33:])
	return out.Bytes()
}

func encodeJPEGWithRect(t *testing.T, w, h int, rect image.Rectangle, dpi int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, drawRectImage(w, h, rect), &jpeg.Options{Quality: 95}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	raw := buf.Bytes()
	if dpi <= 0 {
		return raw
	}
	// Insert JFIF APP0 marker after SOI (FF D8).
	var app0 bytes.Buffer
	app0.Write([]byte{0xFF, 0xE0, 0x00, 0x10})
	app0.WriteString("JFIF\x00")
	app0.Write([]byte{1, 1, 1}) // version 1.1, unit 1 = DPI
	_ = binary.Write(&app0, binary.BigEndian, uint16(dpi))
	_ = binary.Write(&app0, binary.BigEndian, uint16(dpi))
	app0.Write([]byte{0, 0})

	var out bytes.Buffer
	out.Write(raw[:2])
	out.Write(app0.Bytes())
	out.Write(raw[2:])
	return out.Bytes()
}

// encodeWebPWithRect creates a valid lossless VP8L WebP image with a black rect on white background.
func encodeWebPWithRect(t *testing.T, w, h int, rect image.Rectangle) []byte {
	t.Helper()
	var bits uint64
	var nBits uint
	var bs bytes.Buffer
	writeBits := func(val uint32, n uint) {
		bits |= uint64(val) << nBits
		nBits += n
		for nBits >= 8 {
			bs.WriteByte(byte(bits & 0xff))
			bits >>= 8
			nBits -= 8
		}
	}

	// VP8L signature + width/height header.
	bs.WriteByte(0x2f)
	hdr := uint32(w-1) | (uint32(h-1) << 14)
	_ = binary.Write(&bs, binary.LittleEndian, hdr)

	// No transforms (0), no color cache (0), no meta-Huffman (0).
	writeBits(0, 1)
	writeBits(0, 1)
	writeBits(0, 1)

	// Simple 2-symbol trees for G, R, B (0x00 -> code 0, 0xff -> code 1).
	for i := 0; i < 3; i++ {
		writeBits(1, 1)    // is_simple = 1
		writeBits(1, 1)    // num_symbols - 1 = 1 (2 symbols)
		writeBits(1, 1)    // is_first_8bits = 1
		writeBits(0x00, 8) // symbol 0
		writeBits(0xff, 8) // symbol 1
	}
	// Simple 1-symbol tree for Alpha (0xff).
	writeBits(1, 1)
	writeBits(0, 1)
	writeBits(1, 1)
	writeBits(0xff, 8)
	// Simple 1-symbol tree for Distance (0).
	writeBits(1, 1)
	writeBits(0, 1)
	writeBits(0, 1)
	writeBits(0, 1)

	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			v := uint32(1) // white
			if image.Pt(x, y).In(rect) {
				v = 0 // black
			}
			writeBits(v, 1) // G
			writeBits(v, 1) // R
			writeBits(v, 1) // B
		}
	}
	if nBits > 0 {
		bs.WriteByte(byte(bits & 0xff))
	}

	vp8l := bs.Bytes()
	var riff bytes.Buffer
	riff.WriteString("RIFF")
	pad := len(vp8l) & 1
	_ = binary.Write(&riff, binary.LittleEndian, uint32(4+8+len(vp8l)+pad))
	riff.WriteString("WEBP")
	riff.WriteString("VP8L")
	_ = binary.Write(&riff, binary.LittleEndian, uint32(len(vp8l)))
	riff.Write(vp8l)
	if pad != 0 {
		riff.WriteByte(0)
	}
	return riff.Bytes()
}

func TestImageToA4PDF_FormatsAndAutoRotate(t *testing.T) {
	cases := []struct {
		name     string
		imgBytes []byte
		wantTall bool
	}{
		{
			name:     "portrait PNG",
			imgBytes: encodePNGWithRect(t, 400, 600, image.Rect(20, 20, 380, 580), 0),
			wantTall: true,
		},
		{
			name:     "landscape JPEG auto-rotated to portrait A4",
			imgBytes: encodeJPEGWithRect(t, 1200, 600, image.Rect(40, 40, 1160, 560), 0),
			wantTall: true,
		},
		{
			name:     "landscape WebP auto-rotated to portrait A4",
			imgBytes: encodeWebPWithRect(t, 600, 300, image.Rect(20, 20, 580, 280)),
			wantTall: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pdfBytes, err := layout.ImageToA4PDF(tc.imgBytes)
			if err != nil {
				t.Fatalf("ImageToA4PDF: %v", err)
			}
			conf := model.NewDefaultConfiguration()
			conf.ValidationMode = model.ValidationRelaxed
			dims, err := api.PageDims(bytes.NewReader(pdfBytes), conf)
			if err != nil || len(dims) != 1 {
				t.Fatalf("PageDims: dims=%v err=%v", dims, err)
			}
			if math.Abs(dims[0].Width/mmToPt-210.0) > 0.5 || math.Abs(dims[0].Height/mmToPt-297.0) > 0.5 {
				t.Fatalf("unexpected page dims %.2f x %.2f mm", dims[0].Width/mmToPt, dims[0].Height/mmToPt)
			}

			img := decodePNG(t, mustPreviewPNG(t, pdfBytes))
			b := img.Bounds()
			box, ok := bboxInSubrect(img, 0, 0, b.Dx(), b.Dy())
			if !ok {
				t.Fatal("expected ink on Full A4 rendered image")
			}
			if tc.wantTall && box.Dy() <= box.Dx() {
				t.Fatalf("expected portrait/rotated fit (height > width), got bbox %v", box)
			}
			// Must fit without clipping margins (content rect has margin inside image).
			if box.Min.X <= 0 || box.Min.Y <= 0 || box.Max.X >= b.Dx() || box.Max.Y >= b.Dy() {
				t.Fatalf("expected fit without edge clipping, got bbox %v in bounds %v", box, b)
			}
		})
	}
}

func TestImageToLabelPDF_CropScaleAndCutLines(t *testing.T) {
	ctx := context.Background()

	// 1. PNG with wide white margins: content 200x260 px -> 70.56 x 91.72 mm at 72 DPI (not enlarged).
	pngBytes := encodePNGWithRect(t, 800, 800, image.Rect(300, 270, 500, 530), 0)
	outPNG, err := layout.ImageToLabelPDF(ctx, pngBytes)
	if err != nil {
		t.Fatalf("ImageToLabelPDF(PNG): %v", err)
	}
	img1 := decodePNG(t, mustPreviewPNG(t, outPNG))
	b1 := img1.Bounds()
	box1, ok := bboxInSubrect(img1, 0, 0, b1.Dx()/2-4, b1.Dy()/2-4)
	if !ok {
		t.Fatal("expected label in TL quarter for PNG")
	}
	gotW1 := float64(box1.Dx()) / float64(b1.Dx()) * 210.0
	gotH1 := float64(box1.Dy()) / float64(b1.Dy()) * 297.0
	if math.Abs(gotW1-70.56) > 2.0 || math.Abs(gotH1-91.72) > 2.0 {
		t.Fatalf("PNG cropped label size = %.2f x %.2f mm, want ~70.56 x 91.72 mm", gotW1, gotH1)
	}
	if _, ok := bboxInSubrect(img1, b1.Dx()/2+4, 0, b1.Dx(), b1.Dy()/2-4); ok {
		t.Fatal("unexpected ink in TR quarter")
	}

	// 2. JPEG with 300 DPI metadata: 900x1200 px canvas, 600x900 px content = 50.8 x 76.2 mm.
	jpgBytes := encodeJPEGWithRect(t, 900, 1200, image.Rect(150, 150, 750, 1050), 300)
	outJPG, err := layout.ImageToLabelPDF(ctx, jpgBytes)
	if err != nil {
		t.Fatalf("ImageToLabelPDF(JPG): %v", err)
	}
	img2 := decodePNG(t, mustPreviewPNG(t, outJPG))
	b2 := img2.Bounds()
	box2, ok := bboxInSubrect(img2, 0, 0, b2.Dx()/2-4, b2.Dy()/2-4)
	if !ok {
		t.Fatal("expected label in TL quarter for JPG")
	}
	gotW2 := float64(box2.Dx()) / float64(b2.Dx()) * 210.0
	gotH2 := float64(box2.Dy()) / float64(b2.Dy()) * 297.0
	if math.Abs(gotW2-50.8) > 2.0 || math.Abs(gotH2-76.2) > 2.0 {
		t.Fatalf("JPG 300-DPI label size = %.2f x %.2f mm, want ~50.8 x 76.2 mm", gotW2, gotH2)
	}

	// 3. Oversized landscape WebP: 800x400 px -> auto-rotates & shrinks into TL quarter without spilling.
	webpBytes := encodeWebPWithRect(t, 800, 400, image.Rect(20, 20, 780, 380))
	outWebP, err := layout.ImageToLabelPDF(ctx, webpBytes)
	if err != nil {
		t.Fatalf("ImageToLabelPDF(WebP): %v", err)
	}
	img3 := decodePNG(t, mustPreviewPNG(t, outWebP))
	b3 := img3.Bounds()
	box3, ok := bboxInSubrect(img3, 0, 0, b3.Dx()/2-4, b3.Dy()/2-4)
	if !ok {
		t.Fatal("expected label in TL quarter for WebP")
	}
	if box3.Dy() <= box3.Dx() {
		t.Fatalf("expected oversized landscape WebP to rotate to portrait inside TL quarter, got %v", box3)
	}
	if _, ok := bboxInSubrect(img3, b3.Dx()/2+4, 0, b3.Dx(), b3.Dy()/2-4); ok {
		t.Fatal("oversized WebP spilled into TR quarter")
	}
	if _, ok := bboxInSubrect(img3, 0, b3.Dy()/2+4, b3.Dx()/2-4, b3.Dy()); ok {
		t.Fatal("oversized WebP spilled into BL quarter")
	}
}

func TestGuessImageMode(t *testing.T) {
	cases := []struct {
		name     string
		imgBytes []byte
		want     job.Mode
	}{
		{
			name:     "small graphic label without DPI",
			imgBytes: encodePNGWithRect(t, 200, 280, image.Rect(10, 10, 190, 270), 0),
			want:     job.ModeLabel,
		},
		{
			name:     "300 DPI 900x1300 shipping label",
			imgBytes: encodePNGWithRect(t, 900, 1300, image.Rect(50, 50, 850, 1250), 300),
			want:     job.ModeLabel,
		},
		{
			name:     "embedded small label on large white canvas",
			imgBytes: encodePNGWithRect(t, 1200, 1700, image.Rect(50, 50, 500, 700), 0),
			want:     job.ModeLabel,
		},
		{
			name:     "full-bleed landscape photo",
			imgBytes: encodeJPEGWithRect(t, 1600, 1200, image.Rect(0, 0, 1600, 1200), 0),
			want:     job.ModeA4,
		},
		{
			name:     "300 DPI full A4 document scan",
			imgBytes: encodePNGWithRect(t, 2480, 3508, image.Rect(100, 100, 2380, 3408), 300),
			want:     job.ModeA4,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := layout.GuessImageMode(tc.imgBytes)
			if err != nil {
				t.Fatalf("GuessImageMode: %v", err)
			}
			if got != tc.want {
				t.Fatalf("GuessImageMode = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBuildLabelSheets_SixLabelsTwoSheets(t *testing.T) {
	ctx := context.Background()
	raw := singleA4RectPDF(30, 30, 80, 110)
	lbl, err := layout.PrepareLabel(ctx, raw)
	if err != nil {
		t.Fatalf("PrepareLabel: %v", err)
	}

	sheetPDF, err := layout.BuildLabelSheets([]layout.PreparedLabel{lbl, lbl, lbl, lbl, lbl, lbl})
	if err != nil {
		t.Fatalf("BuildLabelSheets(6): %v", err)
	}
	conf := model.NewDefaultConfiguration()
	conf.ValidationMode = model.ValidationRelaxed
	cnt, err := api.PageCount(bytes.NewReader(sheetPDF), conf)
	if err != nil {
		t.Fatalf("PageCount: %v", err)
	}
	if cnt != 2 {
		t.Fatalf("expected 2 sheets for 6 labels, got %d", cnt)
	}

	// Sheet 1: all 4 quarters (TL, TR, BL, BR) must have ink.
	p1PNG, err := render.RenderPagePNG(ctx, sheetPDF, 1, 150)
	if err != nil {
		t.Fatalf("RenderPagePNG(page 1): %v", err)
	}
	p1 := decodePNG(t, p1PNG)
	b1 := p1.Bounds()
	mx1, my1 := b1.Dx()/2, b1.Dy()/2
	for _, q := range []struct {
		name           string
		x0, y0, x1, y1 int
	}{
		{"TL", 0, 0, mx1 - 4, my1 - 4},
		{"TR", mx1 + 4, 0, b1.Dx(), my1 - 4},
		{"BL", 0, my1 + 4, mx1 - 4, b1.Dy()},
		{"BR", mx1 + 4, my1 + 4, b1.Dx(), b1.Dy()},
	} {
		if _, ok := bboxInSubrect(p1, q.x0, q.y0, q.x1, q.y1); !ok {
			t.Errorf("expected label ink in %s quarter on sheet 1", q.name)
		}
	}

	// Sheet 2: TL and TR must have ink; BL and BR must be blank.
	p2PNG, err := render.RenderPagePNG(ctx, sheetPDF, 2, 150)
	if err != nil {
		t.Fatalf("RenderPagePNG(page 2): %v", err)
	}
	p2 := decodePNG(t, p2PNG)
	b2 := p2.Bounds()
	mx2, my2 := b2.Dx()/2, b2.Dy()/2
	if _, ok := bboxInSubrect(p2, 0, 0, mx2-4, my2-4); !ok {
		t.Error("expected label ink in TL quarter on sheet 2")
	}
	if _, ok := bboxInSubrect(p2, mx2+4, 0, b2.Dx(), my2-4); !ok {
		t.Error("expected label ink in TR quarter on sheet 2")
	}
	if _, ok := bboxInSubrect(p2, 0, my2+4, mx2-4, b2.Dy()); ok {
		t.Error("unexpected ink in BL quarter on sheet 2")
	}
	if _, ok := bboxInSubrect(p2, mx2+4, my2+4, b2.Dx(), b2.Dy()); ok {
		t.Error("unexpected ink in BR quarter on sheet 2")
	}
}

func TestMergePDFs(t *testing.T) {
	ctx := context.Background()

	// Empty input should fail.
	if _, err := layout.MergePDFs(nil); err == nil {
		t.Fatal("expected error for empty MergePDFs")
	}

	// Distinct ink positions on 3 PDFs so we verify exact page order after merge.
	p1 := singleA4RectPDF(20, 220, 40, 40)  // top-left on page 1
	p2 := singleA4RectPDF(140, 220, 40, 40) // top-right on page 2
	imgPDF, err := layout.ImageToA4PDF(encodePNGWithRect(t, 400, 600, image.Rect(150, 450, 250, 560), 0))
	if err != nil {
		t.Fatalf("ImageToA4PDF: %v", err)
	}

	merged, err := layout.MergePDFs([][]byte{p1, p2, imgPDF})
	if err != nil {
		t.Fatalf("MergePDFs: %v", err)
	}

	conf := model.NewDefaultConfiguration()
	conf.ValidationMode = model.ValidationRelaxed
	cnt, err := api.PageCount(bytes.NewReader(merged), conf)
	if err != nil {
		t.Fatalf("PageCount: %v", err)
	}
	if cnt != 3 {
		t.Fatalf("expected 3 merged pages, got %d", cnt)
	}

	// Verify page 1 has ink on left side only, page 2 on right side only, page 3 has ink in bottom half.
	png1, err := render.RenderPagePNG(ctx, merged, 1, 150)
	if err != nil {
		t.Fatalf("RenderPagePNG(1): %v", err)
	}
	img1 := decodePNG(t, png1)
	if _, ok := bboxInSubrect(img1, 0, 0, img1.Bounds().Dx()/2-4, img1.Bounds().Dy()/2); !ok {
		t.Error("expected page 1 ink in top-left")
	}
	if _, ok := bboxInSubrect(img1, img1.Bounds().Dx()/2+4, 0, img1.Bounds().Dx(), img1.Bounds().Dy()/2); ok {
		t.Error("unexpected ink in top-right of page 1 (ordering mismatch)")
	}

	png2, err := render.RenderPagePNG(ctx, merged, 2, 150)
	if err != nil {
		t.Fatalf("RenderPagePNG(2): %v", err)
	}
	img2 := decodePNG(t, png2)
	if _, ok := bboxInSubrect(img2, img2.Bounds().Dx()/2+4, 0, img2.Bounds().Dx(), img2.Bounds().Dy()/2); !ok {
		t.Error("expected page 2 ink in top-right")
	}
	if _, ok := bboxInSubrect(img2, 0, 0, img2.Bounds().Dx()/2-4, img2.Bounds().Dy()/2); ok {
		t.Error("unexpected ink in top-left of page 2 (ordering mismatch)")
	}

	png3, err := render.RenderPagePNG(ctx, merged, 3, 150)
	if err != nil {
		t.Fatalf("RenderPagePNG(3): %v", err)
	}
	img3 := decodePNG(t, png3)
	if _, ok := bboxInSubrect(img3, 0, img3.Bounds().Dy()/2, img3.Bounds().Dx(), img3.Bounds().Dy()); !ok {
		t.Error("expected page 3 (image PDF) ink in lower half")
	}
}

func injectJPEGExifApp1(t *testing.T, jpegBytes []byte, orientation uint16, dpi uint32) []byte {
	t.Helper()
	if len(jpegBytes) < 2 || jpegBytes[0] != 0xFF || jpegBytes[1] != 0xD8 {
		t.Fatal("invalid JPEG")
	}
	// Little-endian TIFF with 4 IFD0 entries (Orientation, XResolution, YResolution, ResolutionUnit=2).
	var tiff bytes.Buffer
	tiff.WriteString("II")
	tiff.Write([]byte{0x2A, 0x00})             // magic 42
	tiff.Write([]byte{0x08, 0x00, 0x00, 0x00}) // IFD0 offset = 8
	tiff.Write([]byte{0x04, 0x00})             // 4 entries
	valOffset := uint32(8 + 2 + 4*12 + 4)      // after entries + nextIFD=0

	writeShort := func(tag, val uint16) {
		_ = binary.Write(&tiff, binary.LittleEndian, tag)
		_ = binary.Write(&tiff, binary.LittleEndian, uint16(3)) // SHORT
		_ = binary.Write(&tiff, binary.LittleEndian, uint32(1))
		_ = binary.Write(&tiff, binary.LittleEndian, val)
		_ = binary.Write(&tiff, binary.LittleEndian, uint16(0))
	}
	writeRational := func(tag uint16, off uint32) {
		_ = binary.Write(&tiff, binary.LittleEndian, tag)
		_ = binary.Write(&tiff, binary.LittleEndian, uint16(5)) // RATIONAL
		_ = binary.Write(&tiff, binary.LittleEndian, uint32(1))
		_ = binary.Write(&tiff, binary.LittleEndian, off)
	}

	writeShort(0x0112, orientation)
	writeRational(0x011A, valOffset)
	writeRational(0x011B, valOffset+8)
	writeShort(0x0128, 2) // inches
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(0))
	_ = binary.Write(&tiff, binary.LittleEndian, dpi)
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(1))
	_ = binary.Write(&tiff, binary.LittleEndian, dpi)
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(1))

	payload := append([]byte("Exif\x00\x00"), tiff.Bytes()...)
	var out bytes.Buffer
	out.Write(jpegBytes[:2])
	out.Write([]byte{0xFF, 0xE1})
	_ = binary.Write(&out, binary.BigEndian, uint16(len(payload)+2))
	out.Write(payload)
	out.Write(jpegBytes[2:])
	return out.Bytes()
}

func TestDecodeImage_EXIFOrientationAndDPI(t *testing.T) {
	// Raw 200x100 landscape JPEG (no JFIF DPI) with EXIF orientation 6 (90 deg CW -> upright 100x200) and 300 DPI.
	raw := encodeJPEGWithRect(t, 200, 100, image.Rect(10, 10, 190, 90), 0)
	withExif := injectJPEGExifApp1(t, raw, 6, 300)

	norm, err := layout.DecodeImage(withExif)
	if err != nil {
		t.Fatalf("DecodeImage: %v", err)
	}
	if norm.Width != 100 || norm.Height != 200 {
		t.Fatalf("expected EXIF-oriented dims 100x200, got %dx%d", norm.Width, norm.Height)
	}
	if norm.DPIX != 300 || norm.DPIY != 300 {
		t.Fatalf("expected EXIF 300x300 DPI, got %.1fx%.1f", norm.DPIX, norm.DPIY)
	}
}
