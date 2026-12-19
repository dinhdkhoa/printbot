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
	previewDPI     = 150
	rasterDPI      = 600
	gridPaddingPx  = 24
	gridBorderPx   = 2
	maxTelegramSum = 9500
	inputName      = "input.pdf"
	outputStem     = "page"
)

// MonoPage holds a 1-bit-per-pixel rasterized page (MSB-first, 0=white, 1=black).
type MonoPage struct {
	Width        int
	Height       int
	BytesPerLine int
	Data         []byte
}

// GrayPage holds an 8-bit-per-pixel grayscale rasterized page (0=black, 255=white).
type GrayPage struct {
	Width  int
	Height int
	Data   []byte
}

// PreviewPNG renders the first page of pdfBytes as a PNG image using pdftoppm.
func PreviewPNG(ctx context.Context, pdfBytes []byte) ([]byte, error) {
	return RenderPagePNG(ctx, pdfBytes, 1, previewDPI)
}

func withTempPDF(prefix string, pdfBytes []byte, fn func(tmpDir, inPath, outPrefix string) error) error {
	tmpDir, err := os.MkdirTemp("", prefix)
	if err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	inPath := filepath.Join(tmpDir, inputName)
	if err := os.WriteFile(inPath, pdfBytes, 0o600); err != nil {
		return fmt.Errorf("write temp PDF: %w", err)
	}
	return fn(tmpDir, inPath, filepath.Join(tmpDir, outputStem))
}

// PreviewAllPagesPNG renders every page of pdfBytes as a PNG preview.
// For single-page PDFs it returns page 1 directly; for multi-page PDFs it stitches all pages into a grid PNG.
func PreviewAllPagesPNG(ctx context.Context, pdfBytes []byte) ([]byte, error) {
	if len(pdfBytes) == 0 {
		return nil, errors.New("empty PDF input")
	}

	var result []byte
	err := withTempPDF("printbot-preview-all-*", pdfBytes, func(tmpDir, inPath, outPrefix string) error {
		if err := runPDFToPPM(ctx, "-png", "-r", strconv.Itoa(previewDPI), "-forcenum", inPath, outPrefix); err != nil {
			return err
		}

		matches, err := filepath.Glob(filepath.Join(tmpDir, outputStem+"-*.png"))
		if err != nil {
			return fmt.Errorf("glob rendered PNG pages: %w", err)
		}
		if len(matches) == 0 {
			return errors.New("pdftoppm produced no PNG pages")
		}

		sortByPageNumber(matches, ".png")
		if len(matches) == 1 {
			pngBytes, err := os.ReadFile(matches[0])
			if err != nil {
				return fmt.Errorf("read rendered PNG: %w", err)
			}
			result = pngBytes
			return nil
		}

		imgs := make([]image.Image, 0, len(matches))
		for _, p := range matches {
			raw, err := os.ReadFile(p)
			if err != nil {
				return fmt.Errorf("read %s: %w", filepath.Base(p), err)
			}
			img, err := png.Decode(bytes.NewReader(raw))
			if err != nil {
				return fmt.Errorf("decode %s: %w", filepath.Base(p), err)
			}
			imgs = append(imgs, img)
		}

		stitched := stitchPageGrid(imgs)
		var out bytes.Buffer
		enc := png.Encoder{CompressionLevel: png.BestSpeed}
		if err := enc.Encode(&out, stitched); err != nil {
			return fmt.Errorf("encode stitched PNG: %w", err)
		}
		result = out.Bytes()
		return nil
	})
	return result, err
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

	var result []byte
	err := withTempPDF("printbot-preview-*", pdfBytes, func(_ string, inPath, outPrefix string) error {
		pageStr := strconv.Itoa(page)
		if err := runPDFToPPM(ctx, "-png", "-r", strconv.Itoa(dpi), "-f", pageStr, "-l", pageStr, "-singlefile", inPath, outPrefix); err != nil {
			return err
		}
		pngBytes, err := os.ReadFile(outPrefix + ".png")
		if err != nil {
			return fmt.Errorf("read rendered PNG: %w", err)
		}
		result = pngBytes
		return nil
	})
	return result, err
}

// RasterizeMono600 renders every page of pdfBytes at 600 DPI monochrome using pdftoppm.
func RasterizeMono600(ctx context.Context, pdfBytes []byte) ([]MonoPage, error) {
	return RasterizeMono(ctx, pdfBytes, rasterDPI)
}

// RasterizeMono renders every page of pdfBytes at the given DPI monochrome using pdftoppm.
func RasterizeMono(ctx context.Context, pdfBytes []byte, dpi int) ([]MonoPage, error) {
	if dpi <= 0 {
		dpi = rasterDPI
	}
	return rasterizePages(ctx, pdfBytes, "printbot-raster-*", "-mono", dpi, ".pbm", parsePBM)
}

// RasterizeGray renders every page of pdfBytes at the given DPI 8-bit grayscale using pdftoppm.
func RasterizeGray(ctx context.Context, pdfBytes []byte, dpi int) ([]GrayPage, error) {
	if dpi <= 0 {
		dpi = rasterDPI
	}
	return rasterizePages(ctx, pdfBytes, "printbot-gray-*", "-gray", dpi, ".pgm", parsePGM)
}

func rasterizePages[T any](ctx context.Context, pdfBytes []byte, tmpPrefix, modeFlag string, dpi int, ext string, parse func([]byte) (T, error)) ([]T, error) {
	if len(pdfBytes) == 0 {
		return nil, errors.New("empty PDF input")
	}

	var pages []T
	err := withTempPDF(tmpPrefix, pdfBytes, func(tmpDir, inPath, outPrefix string) error {
		if err := runPDFToPPM(ctx, modeFlag, "-r", strconv.Itoa(dpi), "-forcenum", inPath, outPrefix); err != nil {
			return err
		}

		matches, err := filepath.Glob(filepath.Join(tmpDir, outputStem+"-*"+ext))
		if err != nil {
			return fmt.Errorf("glob rendered pages: %w", err)
		}
		if len(matches) == 0 {
			return fmt.Errorf("pdftoppm produced no %s pages", ext)
		}

		sortByPageNumber(matches, ext)

		pages = make([]T, 0, len(matches))
		for _, path := range matches {
			raw, err := os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("read %s: %w", filepath.Base(path), err)
			}
			page, err := parse(raw)
			if err != nil {
				return fmt.Errorf("parse %s: %w", filepath.Base(path), err)
			}
			pages = append(pages, page)
		}
		return nil
	})
	return pages, err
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

func parseNetpbmHeader(data []byte, wantMagic string, hasMaxVal bool) (width, height, maxVal, payloadOffset int, err error) {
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
			return "", errors.New("unexpected EOF in Netpbm header")
		}
		start := pos
		for pos < len(data) && !isNetpbmSpace(data[pos]) && data[pos] != '#' {
			pos++
		}
		return string(data[start:pos]), nil
	}

	magic, err := readToken()
	if err != nil {
		return 0, 0, 0, 0, err
	}
	if magic != wantMagic {
		return 0, 0, 0, 0, fmt.Errorf("unsupported Netpbm magic %q", magic)
	}

	wStr, err := readToken()
	if err != nil {
		return 0, 0, 0, 0, err
	}
	hStr, err := readToken()
	if err != nil {
		return 0, 0, 0, 0, err
	}
	width, err = strconv.Atoi(wStr)
	if err != nil || width <= 0 {
		return 0, 0, 0, 0, fmt.Errorf("invalid Netpbm width %q", wStr)
	}
	height, err = strconv.Atoi(hStr)
	if err != nil || height <= 0 {
		return 0, 0, 0, 0, fmt.Errorf("invalid Netpbm height %q", hStr)
	}

	if hasMaxVal {
		mStr, err := readToken()
		if err != nil {
			return 0, 0, 0, 0, err
		}
		maxVal, err = strconv.Atoi(mStr)
		if err != nil || maxVal <= 0 || maxVal > 65535 {
			return 0, 0, 0, 0, fmt.Errorf("invalid Netpbm maxval %q", mStr)
		}
	}

	if pos >= len(data) || !isNetpbmSpace(data[pos]) {
		return 0, 0, 0, 0, errors.New("missing whitespace before Netpbm raster payload")
	}
	return width, height, maxVal, pos + 1, nil
}

func parsePBM(data []byte) (MonoPage, error) {
	width, height, _, pos, err := parseNetpbmHeader(data, "P4", false)
	if err != nil {
		return MonoPage{}, err
	}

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

func parsePGM(data []byte) (GrayPage, error) {
	width, height, maxVal, pos, err := parseNetpbmHeader(data, "P5", true)
	if err != nil {
		return GrayPage{}, err
	}
	if maxVal > 255 {
		return GrayPage{}, fmt.Errorf("unsupported 16-bit PGM maxval %d", maxVal)
	}

	expectedLen := width * height
	payload := data[pos:]
	if len(payload) < expectedLen {
		return GrayPage{}, fmt.Errorf("truncated PGM payload: got %d bytes, want %d", len(payload), expectedLen)
	}

	out := make([]byte, expectedLen)
	if maxVal == 255 {
		copy(out, payload[:expectedLen])
	} else {
		for i, b := range payload[:expectedLen] {
			out[i] = byte(int(b) * 255 / maxVal)
		}
	}
	return GrayPage{
		Width:  width,
		Height: height,
		Data:   out,
	}, nil
}

func isNetpbmSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}
