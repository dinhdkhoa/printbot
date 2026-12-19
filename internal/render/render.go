package render

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	xdraw "golang.org/x/image/draw"
)

const (
	previewDPI      = 150
	rasterDPI       = 600
	gridPaddingPx   = 24
	gridBorderPx    = 2
	maxTelegramSum  = 9500
	inputName       = "input.pdf"
	outputStem      = "page"
)

// MonoPage holds a 1-bit-per-pixel rasterized page (MSB-first, 0=white, 1=black).
type MonoPage struct {
	Width        int
	Height       int
	BytesPerLine int
	Data         []byte
}

// PreviewPNG renders the first page of pdfBytes as a PNG image using pdftoppm.
func PreviewPNG(ctx context.Context, pdfBytes []byte) ([]byte, error) {
	return RenderPagePNG(ctx, pdfBytes, 1, previewDPI)
}

// PreviewAllPagesPNG renders every page of pdfBytes as a PNG preview.
// For single-page PDFs it returns page 1 directly; for multi-page PDFs it stitches all pages into a grid PNG.
func PreviewAllPagesPNG(ctx context.Context, pdfBytes []byte) ([]byte, error) {
	if len(pdfBytes) == 0 {
		return nil, errors.New("empty PDF input")
	}

	tmpDir, err := os.MkdirTemp("", "printbot-preview-all-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	inPath := filepath.Join(tmpDir, inputName)
	if err := os.WriteFile(inPath, pdfBytes, 0o600); err != nil {
		return nil, fmt.Errorf("write temp PDF: %w", err)
	}

	outPrefix := filepath.Join(tmpDir, outputStem)
	if err := runPDFToPPM(ctx, "-png", "-r", strconv.Itoa(previewDPI), "-forcenum", inPath, outPrefix); err != nil {
		return nil, err
	}

	matches, err := filepath.Glob(filepath.Join(tmpDir, outputStem+"-*.png"))
	if err != nil {
		return nil, fmt.Errorf("glob rendered PNG pages: %w", err)
	}
	if len(matches) == 0 {
		return nil, errors.New("pdftoppm produced no PNG pages")
	}

	sortByPageNumber(matches, ".png")
	if len(matches) == 1 {
		pngBytes, err := os.ReadFile(matches[0])
		if err != nil {
			return nil, fmt.Errorf("read rendered PNG: %w", err)
		}
		return pngBytes, nil
	}

	imgs := make([]image.Image, 0, len(matches))
	for _, p := range matches {
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", filepath.Base(p), err)
		}
		img, err := png.Decode(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", filepath.Base(p), err)
		}
		imgs = append(imgs, img)
	}

	stitched := stitchPageGrid(imgs)
	var out bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&out, stitched); err != nil {
		return nil, fmt.Errorf("encode stitched PNG: %w", err)
	}
	return out.Bytes(), nil
}

func stitchPageGrid(imgs []image.Image) image.Image {
	cols := int(math.Ceil(math.Sqrt(float64(len(imgs)))))
	rows := (len(imgs) + cols - 1) / cols

	var cellW, cellH int
	for _, img := range imgs {
		b := img.Bounds()
		if b.Dx() > cellW {
			cellW = b.Dx()
		}
		if b.Dy() > cellH {
			cellH = b.Dy()
		}
	}

	totalW := cols*cellW + (cols+1)*gridPaddingPx
	totalH := rows*cellH + (rows+1)*gridPaddingPx

	canvas := image.NewRGBA(image.Rect(0, 0, totalW, totalH))
	draw.Draw(canvas, canvas.Bounds(), image.NewUniform(color.RGBA{R: 248, G: 248, B: 248, A: 255}), image.Point{}, draw.Src)

	borderColor := image.NewUniform(color.RGBA{R: 180, G: 180, B: 180, A: 255})
	for idx, img := range imgs {
		r := idx / cols
		c := idx % cols
		b := img.Bounds()
		x0 := gridPaddingPx + c*(cellW+gridPaddingPx) + (cellW-b.Dx())/2
		y0 := gridPaddingPx + r*(cellH+gridPaddingPx) + (cellH-b.Dy())/2

		pageRect := image.Rect(x0, y0, x0+b.Dx(), y0+b.Dy())
		borderRect := image.Rect(x0-gridBorderPx, y0-gridBorderPx, x0+b.Dx()+gridBorderPx, y0+b.Dy()+gridBorderPx)
		draw.Draw(canvas, borderRect, borderColor, image.Point{}, draw.Src)
		draw.Draw(canvas, pageRect, img, b.Min, draw.Src)
	}

	if totalW+totalH > maxTelegramSum {
		scale := float64(maxTelegramSum) / float64(totalW+totalH)
		newW := max(1, int(math.Floor(float64(totalW)*scale)))
		newH := max(1, int(math.Floor(float64(totalH)*scale)))
		scaled := image.NewRGBA(image.Rect(0, 0, newW, newH))
		xdraw.BiLinear.Scale(scaled, scaled.Bounds(), canvas, canvas.Bounds(), xdraw.Over, nil)
		return scaled
	}
	return canvas
}

// RenderPagePNG renders a 1-based page of pdfBytes as a PNG image at the given DPI using pdftoppm.
func RenderPagePNG(ctx context.Context, pdfBytes []byte, page int, dpi int) ([]byte, error) {
	if len(pdfBytes) == 0 {
		return nil, errors.New("empty PDF input")
	}
	if page < 1 {
		return nil, fmt.Errorf("invalid page number %d", page)
	}
	if dpi <= 0 {
		dpi = previewDPI
	}

	tmpDir, err := os.MkdirTemp("", "printbot-preview-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	inPath := filepath.Join(tmpDir, inputName)
	if err := os.WriteFile(inPath, pdfBytes, 0o600); err != nil {
		return nil, fmt.Errorf("write temp PDF: %w", err)
	}

	outPrefix := filepath.Join(tmpDir, outputStem)
	pageStr := strconv.Itoa(page)
	if err := runPDFToPPM(ctx, "-png", "-r", strconv.Itoa(dpi), "-f", pageStr, "-l", pageStr, "-singlefile", inPath, outPrefix); err != nil {
		return nil, err
	}

	pngBytes, err := os.ReadFile(outPrefix + ".png")
	if err != nil {
		return nil, fmt.Errorf("read rendered PNG: %w", err)
	}
	return pngBytes, nil
}

// RasterizeMono600 renders every page of pdfBytes at 600 DPI monochrome using pdftoppm.
func RasterizeMono600(ctx context.Context, pdfBytes []byte) ([]MonoPage, error) {
	if len(pdfBytes) == 0 {
		return nil, errors.New("empty PDF input")
	}

	tmpDir, err := os.MkdirTemp("", "printbot-raster-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	inPath := filepath.Join(tmpDir, inputName)
	if err := os.WriteFile(inPath, pdfBytes, 0o600); err != nil {
		return nil, fmt.Errorf("write temp PDF: %w", err)
	}

	outPrefix := filepath.Join(tmpDir, outputStem)
	if err := runPDFToPPM(ctx, "-mono", "-r", strconv.Itoa(rasterDPI), "-forcenum", inPath, outPrefix); err != nil {
		return nil, err
	}

	matches, err := filepath.Glob(filepath.Join(tmpDir, outputStem+"-*.pbm"))
	if err != nil {
		return nil, fmt.Errorf("glob rendered pages: %w", err)
	}
	if len(matches) == 0 {
		return nil, errors.New("pdftoppm produced no PBM pages")
	}

	sortByPageNumber(matches, ".pbm")

	pages := make([]MonoPage, 0, len(matches))
	for _, pbmPath := range matches {
		raw, err := os.ReadFile(pbmPath)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", filepath.Base(pbmPath), err)
		}
		page, err := parsePBM(raw)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", filepath.Base(pbmPath), err)
		}
		pages = append(pages, page)
	}
	return pages, nil
}

func runPDFToPPM(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "pdftoppm", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("pdftoppm failed: %w: %s", err, msg)
		}
		return fmt.Errorf("pdftoppm failed: %w", err)
	}
	return nil
}

func sortByPageNumber(paths []string, ext string) {
	sort.Slice(paths, func(i, j int) bool {
		return pageNumFromPath(paths[i], ext) < pageNumFromPath(paths[j], ext)
	})
}

func pageNumFromPath(p, ext string) int {
	base := filepath.Base(p)
	base = strings.TrimSuffix(base, ext)
	idx := strings.LastIndexByte(base, '-')
	if idx < 0 {
		return 0
	}
	n, err := strconv.Atoi(base[idx+1:])
	if err != nil {
		return 0
	}
	return n
}

func parsePBM(data []byte) (MonoPage, error) {
	pos := 0
	readToken := func() (string, error) {
		for pos < len(data) {
			b := data[pos]
			if isNetpbmSpace(b) {
				pos++
				continue
			}
			if b == '#' {
				for pos < len(data) && data[pos] != '\n' && data[pos] != '\r' {
					pos++
				}
				continue
			}
			break
		}
		if pos >= len(data) {
			return "", errors.New("unexpected EOF in PBM header")
		}
		start := pos
		for pos < len(data) && !isNetpbmSpace(data[pos]) && data[pos] != '#' {
			pos++
		}
		return string(data[start:pos]), nil
	}

	magic, err := readToken()
	if err != nil {
		return MonoPage{}, err
	}
	if magic != "P4" {
		return MonoPage{}, fmt.Errorf("unsupported PBM magic %q", magic)
	}

	wStr, err := readToken()
	if err != nil {
		return MonoPage{}, err
	}
	hStr, err := readToken()
	if err != nil {
		return MonoPage{}, err
	}

	width, err := strconv.Atoi(wStr)
	if err != nil || width <= 0 {
		return MonoPage{}, fmt.Errorf("invalid PBM width %q", wStr)
	}
	height, err := strconv.Atoi(hStr)
	if err != nil || height <= 0 {
		return MonoPage{}, fmt.Errorf("invalid PBM height %q", hStr)
	}

	// Netpbm P4 specifies a single whitespace character immediately after height.
	if pos >= len(data) || !isNetpbmSpace(data[pos]) {
		return MonoPage{}, errors.New("missing whitespace before PBM raster payload")
	}
	pos++

	bytesPerLine := (width + 7) / 8
	expectedLen := bytesPerLine * height
	payload := data[pos:]
	if len(payload) < expectedLen {
		return MonoPage{}, fmt.Errorf("truncated PBM payload: got %d bytes, want %d", len(payload), expectedLen)
	}

	out := make([]byte, expectedLen)
	copy(out, payload[:expectedLen])
	return MonoPage{
		Width:        width,
		Height:       height,
		BytesPerLine: bytesPerLine,
		Data:         out,
	}, nil
}

func isNetpbmSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}
