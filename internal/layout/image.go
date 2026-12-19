package layout

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/jpeg"
	"image/png"
	"io"
	"math"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
	_ "golang.org/x/image/webp"
)

const (
	defaultImageDPI      = 72.0
	minReasonableDPI     = 36.0
	maxReasonableDPI     = 2400.0
	embeddedAreaRatioMax = 0.40
)

// NormalizedImage holds a decoded raster image along with pixel dimensions and optional DPI metadata.
type NormalizedImage struct {
	Image  image.Image
	Format string
	Width  int
	Height int
	DPIX   float64
	DPIY   float64
}

// DecodeImage decodes a JPEG, PNG, or WebP image, applies JPEG EXIF orientation,
// and extracts optional physical DPI metadata.
func DecodeImage(imgBytes []byte) (*NormalizedImage, error) {
	if len(imgBytes) == 0 {
		return nil, errors.New("empty image input")
	}
	img, format, err := image.Decode(bytes.NewReader(imgBytes))
	if err != nil {
		return nil, fmt.Errorf("decode image: %w", err)
	}
	var dpiX, dpiY float64
	if format == "jpeg" {
		meta := extractJPEGMetadata(imgBytes)
		if meta.orientation > 1 {
			img = applyEXIFOrientation(img, meta.orientation)
		}
		dpiX, dpiY = meta.dpiX, meta.dpiY
	} else {
		dpiX, dpiY = extractImageDPI(imgBytes, format)
	}
	b := img.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return nil, errors.New("invalid empty image dimensions")
	}
	return &NormalizedImage{
		Image:  img,
		Format: format,
		Width:  b.Dx(),
		Height: b.Dy(),
		DPIX:   dpiX,
		DPIY:   dpiY,
	}, nil
}

// ImageToA4PDF converts a JPEG, PNG, or WebP image into a 1-page portrait A4 PDF,
// auto-rotating landscape images 90 degrees when that fits plain A4 better without clipping.
func ImageToA4PDF(imgBytes []byte) ([]byte, error) {
	norm, err := DecodeImage(imgBytes)
	if err != nil {
		return nil, err
	}
	return norm.ToA4PDF()
}

// ToA4PDF converts the decoded image into a 1-page portrait A4 PDF without clipping.
func (n *NormalizedImage) ToA4PDF() ([]byte, error) {
	if n == nil || n.Image == nil {
		return nil, errors.New("nil normalized image")
	}
	src := n.Image
	if n.Width > n.Height {
		src = rotateImage90CW(src)
	}
	pngBytes, err := encodeOpaquePNG(src)
	if err != nil {
		return nil, err
	}
	return importPNGToPagePDF(pngBytes, A4WidthPt, A4HeightPt)
}

// PrepareImageForLabel decodes and auto-crops an image for 1/4-A4 quarter placement.
func PrepareImageForLabel(imgBytes []byte) (PreparedLabel, error) {
	norm, err := DecodeImage(imgBytes)
	if err != nil {
		return PreparedLabel{}, err
	}
	return norm.PrepareForLabel()
}

// PrepareForLabel crops the image to its non-white content bounds and builds a 1-page PreparedLabel PDF
// preserving 100% physical size from DPI metadata (or 72 DPI natural size when DPI is absent).
func (n *NormalizedImage) PrepareForLabel() (PreparedLabel, error) {
	if n == nil || n.Image == nil {
		return PreparedLabel{}, errors.New("nil normalized image")
	}
	cropped := n.Image
	if box, ok := DetectContentBBox(n.Image); ok {
		cropped = cropImage(n.Image, box)
	}
	b := cropped.Bounds()
	wPx, hPx := b.Dx(), b.Dy()
	if wPx <= 0 || hPx <= 0 {
		return PreparedLabel{}, errors.New("cropped image has zero dimensions")
	}

	dpiX, dpiY := n.effectiveDPI()
	wPt := float64(wPx) * defaultImageDPI / dpiX
	hPt := float64(hPx) * defaultImageDPI / dpiY

	pngBytes, err := encodeOpaquePNG(cropped)
	if err != nil {
		return PreparedLabel{}, err
	}
	pdfBytes, err := importPNGToPagePDF(pngBytes, wPt, hPt)
	if err != nil {
		return PreparedLabel{}, err
	}
	return PreparedLabel{
		PDFBytes: pdfBytes,
		PageNr:   1,
		WidthPt:  wPt,
		HeightPt: hPt,
		PageRot:  0,
	}, nil
}

// ImageToLabelPDF crops and places an image into the top-left quarter of a plain A4 sheet with dashed cut lines.
func ImageToLabelPDF(ctx context.Context, imgBytes []byte) ([]byte, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	lbl, err := PrepareImageForLabel(imgBytes)
	if err != nil {
		return nil, err
	}
	return BuildLabelSheets([]PreparedLabel{lbl})
}

// GuessImageMode inspects an image and chooses ModeLabel or ModeA4 as the initial default mode.
func GuessImageMode(imgBytes []byte) (Mode, error) {
	norm, err := DecodeImage(imgBytes)
	if err != nil {
		return ModeA4, err
	}
	return norm.GuessMode(), nil
}

// GuessMode chooses ModeLabel or ModeA4 based on physical DPI dimensions, natural label size, or embedded label ratio.
func (n *NormalizedImage) GuessMode() Mode {
	if n == nil || n.Image == nil {
		return ModeA4
	}
	box, ok := DetectContentBBox(n.Image)
	if !ok {
		return ModeA4
	}
	cw, ch := float64(box.Dx()), float64(box.Dy())

	if n.DPIX > 0 && n.DPIY > 0 {
		wPt := cw * defaultImageDPI / n.DPIX
		hPt := ch * defaultImageDPI / n.DPIY
		shortPt, longPt := orderedPair(wPt, hPt)
		if shortPt <= labelShortMax && longPt <= labelLongMax {
			return ModeLabel
		}
		return ModeA4
	}

	shortPx, longPx := orderedPair(cw, ch)
	if shortPx <= labelShortMax && longPx <= labelLongMax {
		return ModeLabel
	}

	totalArea := float64(n.Width) * float64(n.Height)
	contentArea := cw * ch
	if totalArea > 0 && contentArea/totalArea < embeddedAreaRatioMax {
		return ModeLabel
	}
	return ModeA4
}

func (n *NormalizedImage) effectiveDPI() (float64, float64) {
	dpiX, dpiY := n.DPIX, n.DPIY
	if dpiX <= 0 || dpiY <= 0 {
		return defaultImageDPI, defaultImageDPI
	}
	return dpiX, dpiY
}

func importPNGToPagePDF(pngBytes []byte, pageWidthPt, pageHeightPt float64) ([]byte, error) {
	imp := &pdfcpu.Import{
		PageDim:  &types.Dim{Width: pageWidthPt, Height: pageHeightPt},
		Pos:      types.Center,
		Scale:    1.0,
		ScaleAbs: false,
		InpUnit:  types.POINTS,
	}
	var out bytes.Buffer
	conf := newPDFConfig()
	if err := api.ImportImages(nil, &out, []io.Reader{bytes.NewReader(pngBytes)}, imp, conf); err != nil {
		return nil, fmt.Errorf("import image into PDF: %w", err)
	}
	return out.Bytes(), nil
}

func encodeOpaquePNG(img image.Image) ([]byte, error) {
	b := img.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.Draw(dst, dst.Bounds(), img, b.Min, draw.Over)

	var buf bytes.Buffer
	if err := png.Encode(&buf, dst); err != nil {
		return nil, fmt.Errorf("encode normalized PNG: %w", err)
	}
	return buf.Bytes(), nil
}

func cropImage(img image.Image, box image.Rectangle) image.Image {
	b := box.Intersect(img.Bounds())
	if b.Empty() {
		return img
	}
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.Draw(dst, dst.Bounds(), img, b.Min, draw.Over)
	return dst
}

func transformImage(img image.Image, outW, outH int, mapSrc func(dx, dy, w, h int) (int, int)) image.Image {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, outW, outH))
	for dy := 0; dy < outH; dy++ {
		for dx := 0; dx < outW; dx++ {
			sx, sy := mapSrc(dx, dy, w, h)
			dst.Set(dx, dy, img.At(b.Min.X+sx, b.Min.Y+sy))
		}
	}
	return dst
}

func rotateImage90CW(img image.Image) image.Image {
	b := img.Bounds()
	return transformImage(img, b.Dy(), b.Dx(), func(dx, dy, _, h int) (int, int) {
		return dy, h - 1 - dx
	})
}

func applyEXIFOrientation(img image.Image, orientation int) image.Image {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	switch orientation {
	case 2: // flip horizontal
		return transformImage(img, w, h, func(dx, dy, w, _ int) (int, int) { return w - 1 - dx, dy })
	case 3: // rotate 180
		return transformImage(img, w, h, func(dx, dy, w, h int) (int, int) { return w - 1 - dx, h - 1 - dy })
	case 4: // flip vertical
		return transformImage(img, w, h, func(dx, dy, _, h int) (int, int) { return dx, h - 1 - dy })
	case 5: // transpose
		return transformImage(img, h, w, func(dx, dy, _, _ int) (int, int) { return dy, dx })
	case 6: // rotate 90 CW
		return rotateImage90CW(img)
	case 7: // transverse
		return transformImage(img, h, w, func(dx, dy, w, h int) (int, int) { return w - 1 - dy, h - 1 - dx })
	case 8: // rotate 270 CW (90 CCW)
		return transformImage(img, h, w, func(dx, dy, w, _ int) (int, int) { return w - 1 - dy, dx })
	default:
		return img
	}
}

type jpegMetadata struct {
	dpiX        float64
	dpiY        float64
	orientation int
}

func extractImageDPI(raw []byte, format string) (float64, float64) {
	switch format {
	case "png":
		return extractPNGDPI(raw)
	case "jpeg":
		m := extractJPEGMetadata(raw)
		return m.dpiX, m.dpiY
	default:
		return 0, 0
	}
}

func extractPNGDPI(raw []byte) (float64, float64) {
	const pngSig = "\x89PNG\r\n\x1a\n"
	if len(raw) < len(pngSig) || string(raw[:len(pngSig)]) != pngSig {
		return 0, 0
	}
	pos := len(pngSig)
	for pos+12 <= len(raw) {
		length := int(binary.BigEndian.Uint32(raw[pos : pos+4]))
		chunkType := string(raw[pos+4 : pos+8])
		dataStart := pos + 8
		if length < 0 || dataStart+length+4 > len(raw) {
			break
		}
		if chunkType == "pHYs" && length == 9 {
			ppux := binary.BigEndian.Uint32(raw[dataStart : dataStart+4])
			ppuy := binary.BigEndian.Uint32(raw[dataStart+4 : dataStart+8])
			unit := raw[dataStart+8]
			if unit == 1 && ppux > 0 && ppuy > 0 {
				return sanitizeDPI(float64(ppux)*0.0254, float64(ppuy)*0.0254)
			}
			return 0, 0
		}
		if chunkType == "IDAT" || chunkType == "IEND" {
			break
		}
		pos = dataStart + length + 4
	}
	return 0, 0
}

func extractJPEGMetadata(raw []byte) jpegMetadata {
	if len(raw) < 4 || raw[0] != 0xFF || raw[1] != 0xD8 {
		return jpegMetadata{}
	}
	var meta jpegMetadata
	pos := 2
	for pos+4 <= len(raw) {
		if raw[pos] != 0xFF {
			break
		}
		for pos < len(raw) && raw[pos] == 0xFF {
			pos++
		}
		if pos >= len(raw) {
			break
		}
		marker := raw[pos]
		pos++
		if marker == 0xD9 || marker == 0xDA { // EOI or SOS
			break
		}
		if marker == 0x00 || (marker >= 0xD0 && marker <= 0xD7) || marker == 0x01 {
			continue
		}
		if pos+2 > len(raw) {
			break
		}
		segLen := int(binary.BigEndian.Uint16(raw[pos : pos+2]))
		if segLen < 2 || pos+segLen > len(raw) {
			break
		}
		seg := raw[pos+2 : pos+segLen]
		if marker == 0xE0 && len(seg) >= 12 && string(seg[:5]) == "JFIF\x00" && meta.dpiX == 0 {
			units := seg[7]
			xd := float64(binary.BigEndian.Uint16(seg[8:10]))
			yd := float64(binary.BigEndian.Uint16(seg[10:12]))
			switch units {
			case 1: // dots per inch
				meta.dpiX, meta.dpiY = sanitizeDPI(xd, yd)
			case 2: // dots per cm
				meta.dpiX, meta.dpiY = sanitizeDPI(xd*2.54, yd*2.54)
			}
		}
		if marker == 0xE1 && len(seg) >= 14 && string(seg[:6]) == "Exif\x00\x00" {
			orient, ex, ey := parseEXIFHeader(seg[6:])
			if meta.orientation == 0 && orient >= 1 && orient <= 8 {
				meta.orientation = orient
			}
			if meta.dpiX == 0 && ex > 0 && ey > 0 {
				meta.dpiX, meta.dpiY = sanitizeDPI(ex, ey)
			}
		}
		pos += segLen
	}
	return meta
}

func parseEXIFHeader(tiff []byte) (orientation int, dpiX, dpiY float64) {
	if len(tiff) < 8 {
		return 0, 0, 0
	}
	var order binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 0, 0, 0
	}
	if order.Uint16(tiff[2:4]) != 0x002A {
		return 0, 0, 0
	}
	ifdOff := int(order.Uint32(tiff[4:8]))
	if ifdOff < 8 || ifdOff+2 > len(tiff) {
		return 0, 0, 0
	}
	count := int(order.Uint16(tiff[ifdOff : ifdOff+2]))
	resUnit := 2 // EXIF default is inches (2)
	var rawX, rawY float64
	for i := 0; i < count; i++ {
		off := ifdOff + 2 + i*12
		if off+12 > len(tiff) {
			break
		}
		tag := order.Uint16(tiff[off : off+2])
		typ := order.Uint16(tiff[off+2 : off+4])
		cnt := order.Uint32(tiff[off+4 : off+8])
		switch tag {
		case 0x0112: // Orientation (SHORT)
			if typ == 3 && cnt >= 1 {
				orientation = int(order.Uint16(tiff[off+8 : off+10]))
			}
		case 0x0128: // ResolutionUnit (SHORT)
			if typ == 3 && cnt >= 1 {
				resUnit = int(order.Uint16(tiff[off+8 : off+10]))
			}
		case 0x011A, 0x011B: // XResolution / YResolution (RATIONAL)
			if typ == 5 && cnt >= 1 {
				valOff := int(order.Uint32(tiff[off+8 : off+12]))
				if valOff >= 0 && valOff+8 <= len(tiff) {
					num := order.Uint32(tiff[valOff : valOff+4])
					den := order.Uint32(tiff[valOff+4 : valOff+8])
					if den > 0 {
						val := float64(num) / float64(den)
						if tag == 0x011A {
							rawX = val
						} else {
							rawY = val
						}
					}
				}
			}
		}
	}
	if rawX > 0 && rawY > 0 {
		switch resUnit {
		case 2:
			return orientation, rawX, rawY
		case 3:
			return orientation, rawX * 2.54, rawY * 2.54
		}
	}
	return orientation, 0, 0
}

func sanitizeDPI(x, y float64) (float64, float64) {
	if math.IsNaN(x) || math.IsNaN(y) || x < minReasonableDPI || y < minReasonableDPI || x > maxReasonableDPI || y > maxReasonableDPI {
		return 0, 0
	}
	return x, y
}
