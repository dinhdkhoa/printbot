package ipp

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/dinhdkhoa/printbot/internal/render"
)

const (
	opPrintJob              uint16 = 0x0002
	opGetPrinterAttributes  uint16 = 0x000B

	tagOperationAttributes uint8 = 0x01
	tagJobAttributes       uint8 = 0x02
	tagEndOfAttributes     uint8 = 0x03

	tagInteger         uint8 = 0x21
	tagBoolean         uint8 = 0x22
	tagEnum            uint8 = 0x23
	tagTextWithLang    uint8 = 0x35
	tagNameWithLang    uint8 = 0x36
	tagTextWithoutLang uint8 = 0x41
	tagNameWithoutLang uint8 = 0x42
	tagKeyword         uint8 = 0x44
	tagURI             uint8 = 0x45
	tagCharset         uint8 = 0x47
	tagNaturalLanguage uint8 = 0x48
	tagMimeMediaType   uint8 = 0x49
)

// PrinterAttributes describes the state and capabilities returned by Get-Printer-Attributes.
type PrinterAttributes struct {
	Name                     string
	State                    int
	StateReasons             []string
	DocumentFormatsSupported []string
}

// StateString returns a human-readable printer state label.
func (a PrinterAttributes) StateString() string {
	switch a.State {
	case 3:
		return "idle"
	case 4:
		return "processing"
	case 5:
		return "stopped"
	default:
		return fmt.Sprintf("unknown(%d)", a.State)
	}
}

// SupportsFormat reports whether the printer advertises mimeType in document-format-supported.
func (a PrinterAttributes) SupportsFormat(mimeType string) bool {
	for _, f := range a.DocumentFormatsSupported {
		if strings.EqualFold(strings.TrimSpace(f), mimeType) {
			return true
		}
	}
	return false
}

// Client communicates directly with a network printer over IPP/HTTP.
type Client struct {
	printerURI string
	httpURL    string
	httpClient *http.Client
	reqCounter atomic.Uint32
}

// NewClient constructs an IPP client for printerURL (ipp://, ipps://, http://, or https://).
func NewClient(printerURL string, httpClient *http.Client) (*Client, error) {
	httpURL, printerURI, err := normalizePrinterURL(printerURL)
	if err != nil {
		return nil, err
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{
		printerURI: printerURI,
		httpURL:    httpURL,
		httpClient: httpClient,
	}, nil
}

func normalizePrinterURL(raw string) (httpURL, printerURI string, err error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", "", fmt.Errorf("parse printer URL: %w", err)
	}
	if u.Host == "" {
		return "", "", errors.New("printer URL host is required")
	}
	printerURI = u.String()

	httpCopy := *u
	switch strings.ToLower(u.Scheme) {
	case "ipp":
		httpCopy.Scheme = "http"
		if httpCopy.Port() == "" {
			httpCopy.Host = u.Hostname() + ":631"
		}
	case "ipps":
		httpCopy.Scheme = "https"
		if httpCopy.Port() == "" {
			httpCopy.Host = u.Hostname() + ":443"
		}
	case "http", "https":
	default:
		return "", "", fmt.Errorf("unsupported IPP URL scheme %q", u.Scheme)
	}
	if httpCopy.Path == "" {
		httpCopy.Path = "/ipp/print"
	}
	return httpCopy.String(), printerURI, nil
}

// GetPrinterAttributes queries printer-state, printer-state-reasons, and document-format-supported.
func (c *Client) GetPrinterAttributes(ctx context.Context) (PrinterAttributes, error) {
	reqID := c.nextReqID()
	var frame bytes.Buffer
	writeHeader(&frame, opGetPrinterAttributes, reqID)
	frame.WriteByte(tagOperationAttributes)
	writeAttr(&frame, tagCharset, "attributes-charset", "utf-8")
	writeAttr(&frame, tagNaturalLanguage, "attributes-natural-language", "en")
	writeAttr(&frame, tagURI, "printer-uri", c.printerURI)
	writeAttr(&frame, tagNameWithoutLang, "requesting-user-name", "printbot")
	writeMultiAttr(&frame, tagKeyword, "requested-attributes", []string{
		"printer-name",
		"printer-state",
		"printer-state-reasons",
		"document-format-supported",
	})
	frame.WriteByte(tagEndOfAttributes)

	resp, err := c.doIPP(ctx, frame.Bytes())
	if err != nil {
		return PrinterAttributes{}, err
	}

	var attrs PrinterAttributes
	if names := resp.strings("printer-name"); len(names) > 0 {
		attrs.Name = names[0]
	}
	if st, ok := resp.firstInt("printer-state"); ok {
		attrs.State = st
	}
	attrs.StateReasons = resp.strings("printer-state-reasons")
	attrs.DocumentFormatsSupported = resp.strings("document-format-supported")
	return attrs, nil
}

// PrintJob negotiates document format via Get-Printer-Attributes and submits pdfBytes via Print-Job.
func (c *Client) PrintJob(ctx context.Context, jobName string, pdfBytes []byte) error {
	if len(pdfBytes) == 0 {
		return errors.New("empty PDF payload")
	}
	attrs, err := c.GetPrinterAttributes(ctx)
	if err != nil {
		return fmt.Errorf("query printer capabilities: %w", err)
	}

	var docFormat string
	var payload []byte
	switch {
	case attrs.SupportsFormat("application/pdf"):
		docFormat = "application/pdf"
		payload = pdfBytes
	case attrs.SupportsFormat("image/pwg-raster"):
		pages, err := render.RasterizeMono600(ctx, pdfBytes)
		if err != nil {
			return fmt.Errorf("rasterize PDF for PWG raster: %w", err)
		}
		docFormat = "image/pwg-raster"
		payload = EncodePWGRaster(pages)
	default:
		return fmt.Errorf("printer supports neither application/pdf nor image/pwg-raster (supported: %v)", attrs.DocumentFormatsSupported)
	}

	if strings.TrimSpace(jobName) == "" {
		jobName = "printbot-job"
	}

	reqID := c.nextReqID()
	var frame bytes.Buffer
	writeHeader(&frame, opPrintJob, reqID)
	frame.WriteByte(tagOperationAttributes)
	writeAttr(&frame, tagCharset, "attributes-charset", "utf-8")
	writeAttr(&frame, tagNaturalLanguage, "attributes-natural-language", "en")
	writeAttr(&frame, tagURI, "printer-uri", c.printerURI)
	writeAttr(&frame, tagNameWithoutLang, "requesting-user-name", "printbot")
	writeAttr(&frame, tagNameWithoutLang, "job-name", jobName)
	writeAttr(&frame, tagMimeMediaType, "document-format", docFormat)
	frame.WriteByte(tagEndOfAttributes)
	frame.Write(payload)

	_, err = c.doIPP(ctx, frame.Bytes())
	return err
}

func (c *Client) nextReqID() uint32 {
	return c.reqCounter.Add(1)
}

func (c *Client) doIPP(ctx context.Context, body []byte) (ippResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.httpURL, bytes.NewReader(body))
	if err != nil {
		return ippResponse{}, fmt.Errorf("create IPP HTTP request: %w", err)
	}
	req.Header.Set("Content-Type", "application/ipp")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return ippResponse{}, fmt.Errorf("IPP HTTP request to %s: %w", c.httpURL, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return ippResponse{}, fmt.Errorf("read IPP HTTP response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ippResponse{}, fmt.Errorf("IPP HTTP status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	parsed, err := parseResponse(raw)
	if err != nil {
		return ippResponse{}, err
	}
	if parsed.statusCode >= 0x0100 {
		msg := ""
		if msgs := parsed.strings("status-message"); len(msgs) > 0 {
			msg = msgs[0]
		}
		if msg != "" {
			return parsed, fmt.Errorf("IPP error status 0x%04x (%s)", parsed.statusCode, msg)
		}
		return parsed, fmt.Errorf("IPP error status 0x%04x", parsed.statusCode)
	}
	return parsed, nil
}

func writeHeader(b *bytes.Buffer, opID uint16, reqID uint32) {
	b.Write([]byte{0x02, 0x00}) // IPP/2.0
	_ = binary.Write(b, binary.BigEndian, opID)
	_ = binary.Write(b, binary.BigEndian, reqID)
}

func writeAttr(b *bytes.Buffer, tag uint8, name, val string) {
	b.WriteByte(tag)
	_ = binary.Write(b, binary.BigEndian, uint16(len(name)))
	b.WriteString(name)
	_ = binary.Write(b, binary.BigEndian, uint16(len(val)))
	b.WriteString(val)
}

func writeMultiAttr(b *bytes.Buffer, tag uint8, name string, vals []string) {
	for i, v := range vals {
		attrName := ""
		if i == 0 {
			attrName = name
		}
		writeAttr(b, tag, attrName, v)
	}
}

type ippValue struct {
	tag uint8
	raw []byte
}

type ippResponse struct {
	statusCode uint16
	requestID  uint32
	attrs      map[string][]ippValue
}

func (r ippResponse) strings(name string) []string {
	vals := r.attrs[name]
	if len(vals) == 0 {
		return nil
	}
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		switch v.tag {
		case tagTextWithLang, tagNameWithLang:
			out = append(out, decodeWithLang(v.raw))
		default:
			out = append(out, string(v.raw))
		}
	}
	return out
}

func (r ippResponse) firstInt(name string) (int, bool) {
	vals := r.attrs[name]
	for _, v := range vals {
		if (v.tag == tagInteger || v.tag == tagEnum) && len(v.raw) == 4 {
			return int(int32(binary.BigEndian.Uint32(v.raw))), true
		}
	}
	return 0, false
}

func decodeWithLang(raw []byte) string {
	if len(raw) < 4 {
		return string(raw)
	}
	langLen := int(binary.BigEndian.Uint16(raw[0:2]))
	pos := 2 + langLen
	if pos+2 > len(raw) {
		return string(raw)
	}
	valLen := int(binary.BigEndian.Uint16(raw[pos : pos+2]))
	pos += 2
	if pos+valLen > len(raw) {
		return string(raw)
	}
	return string(raw[pos : pos+valLen])
}

func parseResponse(data []byte) (ippResponse, error) {
	if len(data) < 8 {
		return ippResponse{}, fmt.Errorf("IPP response too short (%d bytes)", len(data))
	}
	resp := ippResponse{
		statusCode: binary.BigEndian.Uint16(data[2:4]),
		requestID:  binary.BigEndian.Uint32(data[4:8]),
		attrs:      make(map[string][]ippValue),
	}

	pos := 8
	var curName string
	for pos < len(data) {
		tag := data[pos]
		pos++
		if tag == tagEndOfAttributes {
			break
		}
		if tag <= 0x0F {
			curName = ""
			continue
		}
		if pos+2 > len(data) {
			return ippResponse{}, errors.New("truncated IPP attribute name length")
		}
		nameLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		pos += 2
		if pos+nameLen > len(data) {
			return ippResponse{}, errors.New("truncated IPP attribute name")
		}
		if nameLen > 0 {
			curName = string(data[pos : pos+nameLen])
			pos += nameLen
		}
		if pos+2 > len(data) {
			return ippResponse{}, errors.New("truncated IPP attribute value length")
		}
		valLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		pos += 2
		if pos+valLen > len(data) {
			return ippResponse{}, errors.New("truncated IPP attribute value")
		}
		val := make([]byte, valLen)
		copy(val, data[pos:pos+valLen])
		pos += valLen

		if curName != "" {
			resp.attrs[curName] = append(resp.attrs[curName], ippValue{tag: tag, raw: val})
		}
	}
	return resp, nil
}
