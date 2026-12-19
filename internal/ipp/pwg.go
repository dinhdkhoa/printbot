package ipp

import (
	"bytes"
	"encoding/binary"
	"math"

	"github.com/dinhdkhoa/printbot/internal/render"
)

const (
	pwgHeaderSize = 1796
	pwgSyncWord   = "RaS2"
	pwgDefaultDPI = 600

	pwgColorSpaceBlack = 3
	pwgColorSpaceSGray = 18
	pwgColorSpaceSRGB  = 19
)

type pwgPageSpec struct {
	width        int
	height       int
	bytesPerLine int
	bitsPerColor int
	bitsPerPixel int
	colorSpace   int
	numColors    int
	dpi          int
	data         []byte
}

// EncodePWGRaster encodes 600 DPI 1-bit monochrome (black_1) pages into an image/pwg-raster stream.
func EncodePWGRaster(pages []render.MonoPage) []byte {
	return EncodePWGRasterMono(pages, pwgDefaultDPI)
}

// EncodePWGRasterMono encodes 1-bit monochrome (black_1) pages at the given DPI into image/pwg-raster.
func EncodePWGRasterMono(pages []render.MonoPage, dpi int) []byte {
	if dpi <= 0 {
		dpi = pwgDefaultDPI
	}
	specs := make([]pwgPageSpec, len(pages))
	for i, p := range pages {
		specs[i] = pwgPageSpec{
			width:        p.Width,
			height:       p.Height,
			bytesPerLine: p.BytesPerLine,
			bitsPerColor: 1,
			bitsPerPixel: 1,
			colorSpace:   pwgColorSpaceBlack,
			numColors:    1,
			dpi:          dpi,
			data:         p.Data,
		}
	}
	return encodePWGRasterSpecs(specs)
}

// EncodePWGRasterGray encodes 8-bit grayscale (sgray_8) pages at the given DPI into image/pwg-raster.
func EncodePWGRasterGray(pages []render.GrayPage, dpi int) []byte {
	if dpi <= 0 {
		dpi = pwgDefaultDPI
	}
	specs := make([]pwgPageSpec, len(pages))
	for i, p := range pages {
		specs[i] = pwgPageSpec{
			width:        p.Width,
			height:       p.Height,
			bytesPerLine: p.Width,
			bitsPerColor: 8,
			bitsPerPixel: 8,
			colorSpace:   pwgColorSpaceSGray,
			numColors:    1,
			dpi:          dpi,
			data:         p.Data,
		}
	}
	return encodePWGRasterSpecs(specs)
}

// EncodePWGRasterSRGB encodes 8-bit grayscale pages as srgb_8 (24-bit RGB) into image/pwg-raster.
func EncodePWGRasterSRGB(pages []render.GrayPage, dpi int) []byte {
	if dpi <= 0 {
		dpi = pwgDefaultDPI
	}
	specs := make([]pwgPageSpec, len(pages))
	for i, p := range pages {
		rgb := make([]byte, len(p.Data)*3)
		for j, g := range p.Data {
			rgb[j*3] = g
			rgb[j*3+1] = g
			rgb[j*3+2] = g
		}
		specs[i] = pwgPageSpec{
			width:        p.Width,
			height:       p.Height,
			bytesPerLine: p.Width * 3,
			bitsPerColor: 8,
			bitsPerPixel: 24,
			colorSpace:   pwgColorSpaceSRGB,
			numColors:    3,
			dpi:          dpi,
			data:         rgb,
		}
	}
	return encodePWGRasterSpecs(specs)
}

func encodePWGRasterSpecs(pages []pwgPageSpec) []byte {
	var out bytes.Buffer
	out.WriteString(pwgSyncWord)

	totalPages := uint32(len(pages))
	for _, p := range pages {
		out.Write(buildPWGPageHeader(p, totalPages))
		encodePackBitsPage(&out, p)
	}
	return out.Bytes()
}

func buildPWGPageHeader(p pwgPageSpec, totalPages uint32) []byte {
	hdr := make([]byte, pwgHeaderSize)
	copy(hdr[0:64], "PwgRaster")

	binary.BigEndian.PutUint32(hdr[276:280], uint32(p.dpi)) // HWResolution X
	binary.BigEndian.PutUint32(hdr[280:284], uint32(p.dpi)) // HWResolution Y
	binary.BigEndian.PutUint32(hdr[340:344], 1)             // NumCopies

	wPt := uint32(math.Round(float64(p.width) * 72.0 / float64(p.dpi)))
	hPt := uint32(math.Round(float64(p.height) * 72.0 / float64(p.dpi)))
	binary.BigEndian.PutUint32(hdr[352:356], wPt) // PageSize width in points
	binary.BigEndian.PutUint32(hdr[356:360], hPt) // PageSize height in points

	binary.BigEndian.PutUint32(hdr[372:376], uint32(p.width))
	binary.BigEndian.PutUint32(hdr[376:380], uint32(p.height))
	binary.BigEndian.PutUint32(hdr[384:388], uint32(p.bitsPerColor))
	binary.BigEndian.PutUint32(hdr[388:392], uint32(p.bitsPerPixel))
	binary.BigEndian.PutUint32(hdr[392:396], uint32(p.bytesPerLine))
	binary.BigEndian.PutUint32(hdr[396:400], 0) // cupsColorOrder = Chunky
	binary.BigEndian.PutUint32(hdr[400:404], uint32(p.colorSpace))
	binary.BigEndian.PutUint32(hdr[420:424], uint32(p.numColors))

	binary.BigEndian.PutUint32(hdr[452:456], totalPages) // PWG TotalPageCount
	binary.BigEndian.PutUint32(hdr[456:460], 1)          // PWG CrossFeedTransform
	binary.BigEndian.PutUint32(hdr[460:464], 1)          // PWG FeedTransform

	copy(hdr[1732:1796], "iso_a4_210x297mm")
	return hdr
}

func encodePackBitsPage(out *bytes.Buffer, p pwgPageSpec) {
	bpl := p.bytesPerLine
	var encodedLine bytes.Buffer
	y := 0
	for y < p.height {
		row := p.data[y*bpl : (y+1)*bpl]
		repeat := 1
		for y+repeat < p.height && repeat < 256 {
			next := p.data[(y+repeat)*bpl : (y+repeat+1)*bpl]
			if !bytes.Equal(row, next) {
				break
			}
			repeat++
		}
		out.WriteByte(byte(repeat - 1))
		encodedLine.Reset()
		packBitsLine(&encodedLine, row)
		out.Write(encodedLine.Bytes())
		y += repeat
	}
}

func packBitsLine(out *bytes.Buffer, row []byte) {
	i := 0
	n := len(row)
	for i < n {
		// Check for a run of 2..128 identical bytes.
		if i+1 < n && row[i] == row[i+1] {
			runLen := 2
			for i+runLen < n && runLen < 128 && row[i+runLen] == row[i] {
				runLen++
			}
			out.WriteByte(byte(runLen - 1))
			out.WriteByte(row[i])
			i += runLen
			continue
		}

		// Collect non-repeating literal bytes (stop before a run of 2+ identical bytes).
		start := i
		litLen := 1
		i++
		for i < n && litLen < 128 {
			if i+1 < n && row[i] == row[i+1] {
				break
			}
			litLen++
			i++
		}
		if litLen == 1 {
			out.WriteByte(0x00)
			out.WriteByte(row[start])
		} else {
			out.WriteByte(byte(257 - litLen))
			out.Write(row[start : start+litLen])
		}
	}
}
