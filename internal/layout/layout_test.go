package layout_test

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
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
