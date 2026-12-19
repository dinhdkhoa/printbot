package render

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	previewDPI  = 150
	rasterDPI   = 600
	inputName   = "input.pdf"
	outputStem  = "page"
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

	sortByPageNumber(matches)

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

func sortByPageNumber(paths []string) {
	sort.Slice(paths, func(i, j int) bool {
		return pageNumFromPath(paths[i]) < pageNumFromPath(paths[j])
	})
}

func pageNumFromPath(p string) int {
	base := filepath.Base(p)
	base = strings.TrimSuffix(base, ".pbm")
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
