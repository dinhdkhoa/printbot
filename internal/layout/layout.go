package layout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"strconv"

	"github.com/dinhdkhoa/printbot/internal/job"
	"github.com/dinhdkhoa/printbot/internal/render"
	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

// Mode aliases job.Mode so callers and job store share one canonical mode type.
type Mode = job.Mode

const (
	ModeA4    = job.ModeA4
	ModeLabel = job.ModeLabel
)

const (
	// MMToPt converts millimeters to PDF user-space points (72 pt/in).
	MMToPt = 72.0 / 25.4

	// A4WidthMM and A4HeightMM are the exact ISO 216 A4 portrait dimensions.
	A4WidthMM  = 210.0
	A4HeightMM = 297.0

	// A4WidthPt and A4HeightPt are A4 dimensions in PDF points.
	A4WidthPt  = A4WidthMM * MMToPt
	A4HeightPt = A4HeightMM * MMToPt

	// QuarterWidthMM and QuarterHeightMM are the dimensions of one quarter of A4.
	QuarterWidthMM  = A4WidthMM / 2.0
	QuarterHeightMM = A4HeightMM / 2.0

	// QuarterWidthPt and QuarterHeightPt are one A4 quarter in PDF points.
	QuarterWidthPt  = A4WidthPt / 2.0
	QuarterHeightPt = A4HeightPt / 2.0

	analysisDPI    = 150
	inkThreshold8  = 245
	labelShortMax  = 115.0 * MMToPt
	labelLongMax   = 160.0 * MMToPt
	pageLabelShort = 125.0 * MMToPt
	pageLabelLong  = 175.0 * MMToPt
)

// Quarter identifies one of the four quadrants on a plain A4 sheet.
type Quarter int

const (
	QuarterTL Quarter = iota
	QuarterTR
	QuarterBL
	QuarterBR
)

var quarterOrder = []Quarter{QuarterTL, QuarterTR, QuarterBL, QuarterBR}

// PreparedLabel holds a cropped single-page PDF ready for quarter placement.
type PreparedLabel struct {
	PDFBytes []byte
	PageNr   int
	WidthPt  float64
	HeightPt float64
	PageRot  int
}

type pageInfo struct {
	visBox *types.Rectangle
	rot    int
}

func init() {
	api.DisableConfigDir()
}

func newPDFConfig() *model.Configuration {
	conf := model.NewDefaultConfiguration()
	conf.ValidationMode = model.ValidationRelaxed
	return conf
}

// DetectContentBBox finds the tight bounding box of non-white pixels in img.
// Near-white pixels (>= 245 on all RGB channels after white-compositing) are ignored.
func DetectContentBBox(img image.Image) (image.Rectangle, bool) {
	if img == nil {
		return image.Rectangle{}, false
	}
	b := img.Bounds()
	minX, minY := b.Max.X, b.Max.Y
	maxX, maxY := b.Min.X-1, b.Min.Y-1

	update := func(x, y int) {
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

	switch src := img.(type) {
	case *image.NRGBA:
		for y := b.Min.Y; y < b.Max.Y; y++ {
			row := src.Pix[(y-src.Rect.Min.Y)*src.Stride:]
			for x := b.Min.X; x < b.Max.X; x++ {
				off := (x - src.Rect.Min.X) * 4
				a := row[off+3]
				if a == 0 {
					continue
				}
				if a == 255 {
					if row[off] < inkThreshold8 || row[off+1] < inkThreshold8 || row[off+2] < inkThreshold8 {
						update(x, y)
					}
					continue
				}
				if isInkPixel(src.NRGBAAt(x, y)) {
					update(x, y)
				}
			}
		}
	case *image.RGBA:
		for y := b.Min.Y; y < b.Max.Y; y++ {
			row := src.Pix[(y-src.Rect.Min.Y)*src.Stride:]
			for x := b.Min.X; x < b.Max.X; x++ {
				off := (x - src.Rect.Min.X) * 4
				a := row[off+3]
				if a == 0 {
					continue
				}
				if a == 255 {
					if row[off] < inkThreshold8 || row[off+1] < inkThreshold8 || row[off+2] < inkThreshold8 {
						update(x, y)
					}
					continue
				}
				if isInkPixel(src.RGBAAt(x, y)) {
					update(x, y)
				}
			}
		}
	case *image.Gray:
		for y := b.Min.Y; y < b.Max.Y; y++ {
			row := src.Pix[(y-src.Rect.Min.Y)*src.Stride:]
			for x := b.Min.X; x < b.Max.X; x++ {
				if row[x-src.Rect.Min.X] < inkThreshold8 {
					update(x, y)
				}
			}
		}
	default:
		for y := b.Min.Y; y < b.Max.Y; y++ {
			for x := b.Min.X; x < b.Max.X; x++ {
				if isInkPixel(img.At(x, y)) {
					update(x, y)
				}
			}
		}
	}

	if maxX < minX || maxY < minY {
		return image.Rectangle{}, false
	}
	return image.Rect(minX, minY, maxX+1, maxY+1), true
}

func isInkPixel(c color.Color) bool {
	r, g, b, a := c.RGBA()
	if a == 0 {
		return false
	}
	// c.RGBA() returns alpha-premultiplied 16-bit values; composite over white.
	w := uint32(65535) - a
	r8 := uint8((r + w) >> 8)
	g8 := uint8((g + w) >> 8)
	b8 := uint8((b + w) >> 8)
	return r8 < inkThreshold8 || g8 < inkThreshold8 || b8 < inkThreshold8
}

// GuessMode inspects pdfBytes and guesses whether it defaults to ModeLabel or ModeA4.
func GuessMode(ctx context.Context, pdfBytes []byte) (Mode, error) {
	if len(pdfBytes) == 0 {
		return ModeA4, errors.New("empty PDF input")
	}
	pages, err := readPageInfo(pdfBytes)
	if err != nil {
		return ModeA4, err
	}
	if len(pages) != 1 {
		return ModeA4, nil
	}
	pngBytes, err := render.RenderPagePNG(ctx, pdfBytes, 1, analysisDPI)
	if err != nil {
		return ModeA4, err
	}
	return guessModeFromPageAndPNG(pages, pngBytes)
}

// GuessModeWithPNG guesses the default mode reusing an already-rendered page-1 PNG.
func GuessModeWithPNG(pdfBytes, page1PNG []byte) (Mode, error) {
	if len(pdfBytes) == 0 {
		return ModeA4, errors.New("empty PDF input")
	}
	pages, err := readPageInfo(pdfBytes)
	if err != nil {
		return ModeA4, err
	}
	if len(pages) != 1 {
		return ModeA4, nil
	}
	return guessModeFromPageAndPNG(pages, page1PNG)
}

func guessModeFromPageAndPNG(pages []pageInfo, page1PNG []byte) (Mode, error) {
	if len(pages) != 1 {
		return ModeA4, nil
	}
	p := pages[0]
	pageW, pageH := visualDims(p.visBox, p.rot)
	shortPage, longPage := orderedPair(pageW, pageH)
	if shortPage <= pageLabelShort && longPage <= pageLabelLong {
		return ModeLabel, nil
	}

	img, err := png.Decode(bytes.NewReader(page1PNG))
	if err != nil {
		return ModeA4, fmt.Errorf("decode page PNG: %w", err)
	}
	pxBox, ok := DetectContentBBox(img)
	if !ok {
		return ModeA4, nil
	}
	cropRect := pixelBoxToPDFRect(pxBox, img.Bounds(), p.visBox, p.rot)
	contentW, contentH := visualDims(cropRect, p.rot)
	shortContent, longContent := orderedPair(contentW, contentH)
	if shortContent <= labelShortMax && longContent <= labelLongMax {
		return ModeLabel, nil
	}
	return ModeA4, nil
}

// PrepareLabel crops page 1 of pdfBytes to its non-white content bounding box.
func PrepareLabel(ctx context.Context, pdfBytes []byte) (PreparedLabel, error) {
	pngBytes, err := render.RenderPagePNG(ctx, pdfBytes, 1, analysisDPI)
	if err != nil {
		return PreparedLabel{}, err
	}
	return PrepareLabelPage(ctx, pdfBytes, 1, pngBytes)
}

// PrepareLabelPage crops a 1-based page of pdfBytes to its non-white content bounding box.
// If pagePNG is nil, it renders the page via pdftoppm.
func PrepareLabelPage(ctx context.Context, pdfBytes []byte, pageNr int, pagePNG []byte) (PreparedLabel, error) {
	if len(pdfBytes) == 0 {
		return PreparedLabel{}, errors.New("empty PDF input")
	}
	pages, err := readPageInfo(pdfBytes)
	if err != nil {
		return PreparedLabel{}, err
	}
	if pageNr < 1 || pageNr > len(pages) {
		return PreparedLabel{}, fmt.Errorf("page %d out of range [1..%d]", pageNr, len(pages))
	}

	if len(pagePNG) == 0 {
		pagePNG, err = render.RenderPagePNG(ctx, pdfBytes, pageNr, analysisDPI)
		if err != nil {
			return PreparedLabel{}, err
		}
	}

	img, err := png.Decode(bytes.NewReader(pagePNG))
	if err != nil {
		return PreparedLabel{}, fmt.Errorf("decode page PNG: %w", err)
	}

	p := pages[pageNr-1]
	cropRect := p.visBox.CroppedCopy(0)
	if pxBox, ok := DetectContentBBox(img); ok {
		cropRect = pixelBoxToPDFRect(pxBox, img.Bounds(), p.visBox, p.rot)
	}

	conf := newPDFConfig()
	srcPDF := pdfBytes
	if len(pages) > 1 {
		var trimmed bytes.Buffer
		if err := api.Trim(bytes.NewReader(pdfBytes), &trimmed, []string{strconv.Itoa(pageNr)}, conf); err != nil {
			return PreparedLabel{}, fmt.Errorf("trim page %d: %w", pageNr, err)
		}
		srcPDF = trimmed.Bytes()
	}

	var cropped bytes.Buffer
	box := &model.Box{Rect: cropRect}
	if err := api.Crop(bytes.NewReader(srcPDF), &cropped, []string{"1"}, box, conf); err != nil {
		return PreparedLabel{}, fmt.Errorf("crop page %d: %w", pageNr, err)
	}

	visW, visH := visualDims(cropRect, p.rot)
	return PreparedLabel{
		PDFBytes: cropped.Bytes(),
		PageNr:   1,
		WidthPt:  visW,
		HeightPt: visH,
		PageRot:  p.rot,
	}, nil
}

// LayoutQuarterLabel crops and places a PDF in ¼ Label mode onto plain A4 with dashed cut lines.
// Single-page PDFs are placed in the top-left quarter; multi-page PDFs are packed 4-up across sheets.
func LayoutQuarterLabel(ctx context.Context, pdfBytes []byte) ([]byte, error) {
	return LayoutQuarterLabelWithPNG(ctx, pdfBytes, nil)
}

// LayoutQuarterLabelWithPNG performs LayoutQuarterLabel reusing an already-rendered page-1 PNG if non-empty.
func LayoutQuarterLabelWithPNG(ctx context.Context, pdfBytes, page1PNG []byte) ([]byte, error) {
	labels, err := PrepareLabelPages(ctx, pdfBytes, page1PNG)
	if err != nil {
		return nil, err
	}
	return BuildLabelSheets(labels)
}

// PrepareLabelPages crops every page of pdfBytes into PreparedLabel items in page order.
// If page1PNG is non-empty, it is reused for page 1.
func PrepareLabelPages(ctx context.Context, pdfBytes, page1PNG []byte) ([]PreparedLabel, error) {
	pages, err := readPageInfo(pdfBytes)
	if err != nil {
		return nil, err
	}
	labels := make([]PreparedLabel, 0, len(pages))
	for i := range pages {
		var pngBuf []byte
		if i == 0 {
			pngBuf = page1PNG
		}
		lbl, err := PrepareLabelPage(ctx, pdfBytes, i+1, pngBuf)
		if err != nil {
			return nil, err
		}
		labels = append(labels, lbl)
	}
	return labels, nil
}

// MergePDFs concatenates multiple PDF byte slices in order into a single PDF.
func MergePDFs(pdfs [][]byte) ([]byte, error) {
	if len(pdfs) == 0 {
		return nil, errors.New("no PDFs to merge")
	}
	for i, p := range pdfs {
		if len(p) == 0 {
			return nil, fmt.Errorf("empty PDF at index %d", i)
		}
	}
	if len(pdfs) == 1 {
		out := make([]byte, len(pdfs[0]))
		copy(out, pdfs[0])
		return out, nil
	}

	readers := make([]io.ReadSeeker, len(pdfs))
	for i, p := range pdfs {
		readers[i] = bytes.NewReader(p)
	}
	var out bytes.Buffer
	if err := api.MergeRaw(readers, &out, false, newPDFConfig()); err != nil {
		return nil, fmt.Errorf("merge PDFs: %w", err)
	}
	return out.Bytes(), nil
}

// BuildLabelSheets packs prepared labels into plain A4 sheets (up to 4 per sheet in TL/TR/BL/BR order)
// with dashed cut lines around the occupied quarters.
func BuildLabelSheets(labels []PreparedLabel) ([]byte, error) {
	if len(labels) == 0 {
		return nil, errors.New("no labels to lay out")
	}

	var sheetQuarters [][]Quarter
	for i := 0; i < len(labels); i += 4 {
		end := i + 4
		if end > len(labels) {
			end = len(labels)
		}
		sheetQuarters = append(sheetQuarters, quarterOrder[:end-i])
	}

	outPDF, err := buildBlankA4CutSheetPDF(sheetQuarters)
	if err != nil {
		return nil, err
	}

	for idx, lbl := range labels {
		sheetPage := idx/4 + 1
		q := quarterOrder[idx%4]
		outPDF, err = PlaceQuarter(outPDF, sheetPage, lbl, q)
		if err != nil {
			return nil, fmt.Errorf("place label %d on sheet %d: %w", idx+1, sheetPage, err)
		}
	}
	return outPDF, nil
}

// PlaceQuarter places lbl into the specified quarter q on sheetPage (1-based) of sheetPDF.
// It rotates 90° if that improves fit, preserves 100% scale when it fits, shrinks when oversized, and never enlarges.
func PlaceQuarter(sheetPDF []byte, sheetPage int, lbl PreparedLabel, q Quarter) ([]byte, error) {
	if len(lbl.PDFBytes) == 0 {
		return nil, errors.New("empty label PDF")
	}
	pageNrSrc := lbl.PageNr
	if pageNrSrc < 1 {
		pageNrSrc = 1
	}

	scale, extraRot, placedW, placedH := fitInQuarter(lbl.WidthPt, lbl.HeightPt)
	cellX, cellY := quarterOrigin(q)
	offX := cellX + (QuarterWidthPt-placedW)/2.0
	offY := cellY + (QuarterHeightPt-placedH)/2.0

	totalRot := normalizeWatermarkRotation(-lbl.PageRot + extraRot)
	desc := fmt.Sprintf("position:bl, offset:%.3f %.3f, scalefactor:%.6f abs, rotation:%d, opacity:1.0",
		offX, offY, scale, totalRot)

	wm, err := api.PDFWatermarkForReadSeeker(bytes.NewReader(lbl.PDFBytes), pageNrSrc, desc, false, false, types.POINTS)
	if err != nil {
		return nil, fmt.Errorf("build PDF watermark: %w", err)
	}

	conf := newPDFConfig()
	var out bytes.Buffer
	if err := api.AddWatermarks(bytes.NewReader(sheetPDF), &out, []string{strconv.Itoa(sheetPage)}, wm, conf); err != nil {
		return nil, fmt.Errorf("apply label watermark: %w", err)
	}
	return out.Bytes(), nil
}

// fitInQuarter returns (scale <= 1.0, extraRot in {0,-90}, placedW, placedH).
func fitInQuarter(w, h float64) (scale float64, extraRot int, placedW, placedH float64) {
	if w <= 0 || h <= 0 {
		return 1.0, 0, QuarterWidthPt, QuarterHeightPt
	}
	s0 := minFloat(1.0, QuarterWidthPt/w, QuarterHeightPt/h)
	s90 := minFloat(1.0, QuarterWidthPt/h, QuarterHeightPt/w)

	if s90 > s0+1e-6 {
		return s90, -90, h * s90, w * s90
	}
	return s0, 0, w * s0, h * s0
}

func quarterOrigin(q Quarter) (x, y float64) {
	switch q {
	case QuarterTL:
		return 0, QuarterHeightPt
	case QuarterTR:
		return QuarterWidthPt, QuarterHeightPt
	case QuarterBL:
		return 0, 0
	case QuarterBR:
		return QuarterWidthPt, 0
	default:
		return 0, QuarterHeightPt
	}
}

func readPageInfo(pdfBytes []byte) ([]pageInfo, error) {
	conf := newPDFConfig()
	ctx, err := api.ReadAndValidate(bytes.NewReader(pdfBytes), conf)
	if err != nil {
		return nil, fmt.Errorf("read PDF: %w", err)
	}
	pbs, err := ctx.PageBoundaries(nil)
	if err != nil {
		return nil, fmt.Errorf("read page boundaries: %w", err)
	}
	if len(pbs) == 0 {
		return nil, errors.New("PDF has no pages")
	}

	pages := make([]pageInfo, len(pbs))
	for i, pb := range pbs {
		vis := pb.CropBox()
		if vis == nil {
			vis = pb.MediaBox()
		}
		if vis == nil || vis.Width() <= 0 || vis.Height() <= 0 {
			return nil, fmt.Errorf("invalid page %d dimensions", i+1)
		}
		pages[i] = pageInfo{
			visBox: vis,
			rot:    normalizeRotCW(pb.Rot),
		}
	}
	return pages, nil
}

func pixelBoxToPDFRect(px image.Rectangle, imgBounds image.Rectangle, vis *types.Rectangle, rot int) *types.Rectangle {
	imgW := float64(imgBounds.Dx())
	imgH := float64(imgBounds.Dy())
	if imgW <= 0 || imgH <= 0 {
		return vis.CroppedCopy(0)
	}

	fx0 := float64(px.Min.X-imgBounds.Min.X) / imgW
	fx1 := float64(px.Max.X-imgBounds.Min.X) / imgW
	fy0 := float64(px.Min.Y-imgBounds.Min.Y) / imgH
	fy1 := float64(px.Max.Y-imgBounds.Min.Y) / imgH

	llx, lly := vis.LL.X, vis.LL.Y
	urx, ury := vis.UR.X, vis.UR.Y
	w := vis.Width()
	h := vis.Height()

	var cLLX, cLLY, cURX, cURY float64
	switch normalizeRotCW(rot) {
	case 90:
		cLLX, cURX = llx+fy0*w, llx+fy1*w
		cLLY, cURY = lly+fx0*h, lly+fx1*h
	case 180:
		cLLX, cURX = urx-fx1*w, urx-fx0*w
		cLLY, cURY = lly+fy0*h, lly+fy1*h
	case 270:
		cLLX, cURX = urx-fy1*w, urx-fy0*w
		cLLY, cURY = ury-fx1*h, ury-fx0*h
	default: // 0
		cLLX, cURX = llx+fx0*w, llx+fx1*w
		cLLY, cURY = ury-fy1*h, ury-fy0*h
	}

	// Clamp to visible bounds.
	cLLX = math.Max(llx, math.Min(urx, cLLX))
	cURX = math.Max(llx, math.Min(urx, cURX))
	cLLY = math.Max(lly, math.Min(ury, cLLY))
	cURY = math.Max(lly, math.Min(ury, cURY))

	if cURX-cLLX < 1 || cURY-cLLY < 1 {
		return vis.CroppedCopy(0)
	}
	return types.NewRectangle(cLLX, cLLY, cURX, cURY)
}

func visualDims(r *types.Rectangle, rot int) (w, h float64) {
	w, h = r.Width(), r.Height()
	if normalizeRotCW(rot)%180 != 0 {
		return h, w
	}
	return w, h
}

func normalizeRotCW(rot int) int {
	r := rot % 360
	if r < 0 {
		r += 360
	}
	switch r {
	case 90, 180, 270:
		return r
	default:
		return 0
	}
}

func normalizeWatermarkRotation(deg int) int {
	r := deg % 360
	if r > 180 {
		r -= 360
	}
	if r <= -180 {
		r += 360
	}
	if r == -180 {
		return 180
	}
	return r
}

func orderedPair(a, b float64) (small, large float64) {
	if a <= b {
		return a, b
	}
	return b, a
}

func minFloat(vals ...float64) float64 {
	m := vals[0]
	for _, v := range vals[1:] {
		if v < m {
			m = v
		}
	}
	return m
}

func buildBlankA4CutSheetPDF(sheetQuarters [][]Quarter) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")

	offsets := make([]int, 0, 2+len(sheetQuarters)*2)
	writeObj := func(id int, body string) {
		offsets = append(offsets, buf.Len())
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", id, body)
	}

	writeObj(1, "<< /Type /Catalog /Pages 2 0 R >>")

	var kids bytes.Buffer
	for i := range sheetQuarters {
		fmt.Fprintf(&kids, "%d 0 R ", 3+i*2)
	}
	writeObj(2, fmt.Sprintf("<< /Type /Pages /Kids [ %s] /Count %d >>", kids.String(), len(sheetQuarters)))

	for i, qs := range sheetQuarters {
		pageID := 3 + i*2
		contentID := pageID + 1
		writeObj(pageID, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.4f %.4f] /Contents %d 0 R >>",
			A4WidthPt, A4HeightPt, contentID))

		stream := cutLinesStream(qs)
		writeObj(contentID, fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(stream), stream))
	}

	xref := buf.Len()
	total := 1 + len(offsets)
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", total)
	for _, off := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", total, xref)
	return buf.Bytes(), nil
}

func cutLinesStream(used []Quarter) string {
	var hasTL, hasTR, hasBL, hasBR bool
	for _, q := range used {
		switch q {
		case QuarterTL:
			hasTL = true
		case QuarterTR:
			hasTR = true
		case QuarterBL:
			hasBL = true
		case QuarterBR:
			hasBR = true
		}
	}

	var s bytes.Buffer
	s.WriteString("q\n0.35 0.35 0.35 RG\n0.75 w\n[4 3] 0 d\n")

	topVert := hasTL || hasTR
	botVert := hasBL || hasBR
	if topVert && botVert {
		fmt.Fprintf(&s, "%.4f 0 m %.4f %.4f l S\n", QuarterWidthPt, QuarterWidthPt, A4HeightPt)
	} else if topVert {
		fmt.Fprintf(&s, "%.4f %.4f m %.4f %.4f l S\n", QuarterWidthPt, QuarterHeightPt, QuarterWidthPt, A4HeightPt)
	} else if botVert {
		fmt.Fprintf(&s, "%.4f 0 m %.4f %.4f l S\n", QuarterWidthPt, QuarterWidthPt, QuarterHeightPt)
	}

	leftHoriz := hasTL || hasBL
	rightHoriz := hasTR || hasBR
	if leftHoriz && rightHoriz {
		fmt.Fprintf(&s, "0 %.4f m %.4f %.4f l S\n", QuarterHeightPt, A4WidthPt, QuarterHeightPt)
	} else if leftHoriz {
		fmt.Fprintf(&s, "0 %.4f m %.4f %.4f l S\n", QuarterHeightPt, QuarterWidthPt, QuarterHeightPt)
	} else if rightHoriz {
		fmt.Fprintf(&s, "%.4f %.4f m %.4f %.4f l S\n", QuarterWidthPt, QuarterHeightPt, A4WidthPt, QuarterHeightPt)
	}

	s.WriteString("Q\n")
	return s.String()
}
