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
	pwgDPI        = 600
)

// EncodePWGRaster encodes 600 DPI monochrome pages into an image/pwg-raster stream
// with the RaS2 sync word, 1796-byte page headers, and PackBits line compression.
func EncodePWGRaster(pages []render.MonoPage) []byte {
	var out bytes.Buffer
	out.WriteString(pwgSyncWord)

	totalPages := uint32(len(pages))
	for _, p := range pages {
		out.Write(buildPWGPageHeader(p, totalPages))
		encodePackBitsPage(&out, p)
	}
	return out.Bytes()
}

func buildPWGPageHeader(p render.MonoPage, totalPages uint32) []byte {
	hdr := make([]byte, pwgHeaderSize)
	copy(hdr[0:64], "PwgRaster")

	binary.BigEndian.PutUint32(hdr[276:280], pwgDPI) // HWResolution X
	binary.BigEndian.PutUint32(hdr[280:284], pwgDPI) // HWResolution Y
	binary.BigEndian.PutUint32(hdr[340:344], 1)      // NumCopies

	wPt := uint32(math.Round(float64(p.Width) * 72.0 / pwgDPI))
	hPt := uint32(math.Round(float64(p.Height) * 72.0 / pwgDPI))
	binary.BigEndian.PutUint32(hdr[352:356], wPt) // PageSize width in points
	binary.BigEndian.PutUint32(hdr[356:360], hPt) // PageSize height in points

	binary.BigEndian.PutUint32(hdr[372:376], uint32(p.Width))
	binary.BigEndian.PutUint32(hdr[376:380], uint32(p.Height))
	binary.BigEndian.PutUint32(hdr[384:388], 1) // cupsBitsPerColor
	binary.BigEndian.PutUint32(hdr[388:392], 1) // cupsBitsPerPixel
	binary.BigEndian.PutUint32(hdr[392:396], uint32(p.BytesPerLine))
	binary.BigEndian.PutUint32(hdr[396:400], 0) // cupsColorOrder = Chunky
	binary.BigEndian.PutUint32(hdr[400:404], 3) // cupsColorSpace = Black (1-bit, 0=white, 1=black)
	binary.BigEndian.PutUint32(hdr[420:424], 1) // cupsNumColors

	binary.BigEndian.PutUint32(hdr[452:456], totalPages) // PWG TotalPageCount
	binary.BigEndian.PutUint32(hdr[456:460], 1)          // PWG CrossFeedTransform
	binary.BigEndian.PutUint32(hdr[460:464], 1)          // PWG FeedTransform

	copy(hdr[1732:1796], "iso_a4_210x297mm")
	return hdr
}

func encodePackBitsPage(out *bytes.Buffer, p render.MonoPage) {
	bpl := p.BytesPerLine
	var encodedLine bytes.Buffer
	y := 0
	for y < p.Height {
		row := p.Data[y*bpl : (y+1)*bpl]
		repeat := 1
		for y+repeat < p.Height && repeat < 256 {
			next := p.Data[(y+repeat)*bpl : (y+repeat+1)*bpl]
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
