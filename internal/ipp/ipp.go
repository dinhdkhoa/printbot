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
	opPrintJob             uint16 = 0x0002
	opGetPrinterAttributes uint16 = 0x000B

	tagOperationAttributes uint8 = 0x01
	tagJobAttributes       uint8 = 0x02
	tagEndOfAttributes     uint8 = 0x03

	tagInteger         uint8 = 0x21
	tagBoolean         uint8 = 0x22
	tagEnum            uint8 = 0x23
	tagResolution      uint8 = 0x32
	tagTextWithLang    uint8 = 0x35
	tagNameWithLang    uint8 = 0x36
	tagTextWithoutLang uint8 = 0x41
	tagNameWithoutLang uint8 = 0x42
	tagKeyword         uint8 = 0x44
	tagURI             uint8 = 0x45
	tagCharset         uint8 = 0x47
	tagNaturalLanguage uint8 = 0x48
	tagMimeMediaType   uint8 = 0x49

	defaultInitialBackoff = 2 * time.Second
	defaultMaxBackoff     = 15 * time.Second
	minAdaptiveBackoff    = 10 * time.Millisecond
)

// PrintOptions configures job-level IPP attributes for Print-Job.
type PrintOptions struct {
	Copies int
	Duplex bool
}

// PrintResult summarizes non-fatal warnings and status from a submitted print job.
type PrintResult struct {
	TonerLow bool
}

// PrinterError describes a categorized printer or IPP failure with retryability metadata.
type PrinterError struct {
	Reason    string
	Retryable bool
	Err       error
}

// Error implements the error interface.
func (e *PrinterError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Reason, e.Err)
	}
	return e.Reason
}

// Unwrap returns the underlying error, if any.
func (e *PrinterError) Unwrap() error {
	return e.Err
}

// Option configures optional Client behavior such as retry budget and clock hooks.
type Option func(*Client)

// WithRetryTimeout sets the maximum duration PrintJob retries transient errors.
func WithRetryTimeout(d time.Duration) Option {
	return func(c *Client) {
		if d < 0 {
			d = 0
		}
		c.retryTimeout = d
	}
}

// WithClock overrides the clock function used to track retry deadlines.
func WithClock(now func() time.Time) Option {
	return func(c *Client) {
		if now != nil {
			c.now = now
		}
	}
}

// WithSleep overrides the sleep function used between retry attempts.
func WithSleep(sleep func(context.Context, time.Duration) error) Option {
	return func(c *Client) {
		if sleep != nil {
			c.sleep = sleep
		}
	}
}

// PrinterAttributes describes the state and capabilities returned by Get-Printer-Attributes.
type PrinterAttributes struct {
	Name                     string
	State                    int
	StateReasons             []string
	DocumentFormatsSupported []string
	PWGRasterTypes           []string
	PWGRasterResolutions     []int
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

// SupportsPWGType reports whether the printer advertises kind in pwg-raster-document-type-supported.
func (a PrinterAttributes) SupportsPWGType(kind string) bool {
	for _, t := range a.PWGRasterTypes {
		if strings.EqualFold(strings.TrimSpace(t), kind) {
			return true
		}
	}
	return false
}

// Client communicates directly with a network printer over IPP/HTTP.
type Client struct {
	printerURI     string
	httpURL        string
	httpClient     *http.Client
	reqCounter     atomic.Uint32
	retryTimeout   time.Duration
	initialBackoff time.Duration
	maxBackoff     time.Duration
	now            func() time.Time
	sleep          func(context.Context, time.Duration) error
}

// NewClient constructs an IPP client for printerURL (ipp://, ipps://, http://, or https://).
func NewClient(printerURL string, httpClient *http.Client, opts ...Option) (*Client, error) {
	httpURL, printerURI, err := normalizePrinterURL(printerURL)
	if err != nil {
		return nil, err
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	c := &Client{
		printerURI:     printerURI,
		httpURL:        httpURL,
		httpClient:     httpClient,
		initialBackoff: defaultInitialBackoff,
		maxBackoff:     defaultMaxBackoff,
		now:            time.Now,
		sleep:          sleepWithContext,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c, nil
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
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
		"pwg-raster-document-type-supported",
		"pwg-raster-document-resolution-supported",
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
	attrs.PWGRasterTypes = resp.strings("pwg-raster-document-type-supported")
	attrs.PWGRasterResolutions = resp.resolutionsDPI("pwg-raster-document-resolution-supported")
	return attrs, nil
}

// PrintJob inspects printer readiness, negotiates format, and submits pdfBytes via Print-Job
// with default options (1 copy, single-sided), retrying transient errors with exponential backoff.
func (c *Client) PrintJob(ctx context.Context, jobName string, pdfBytes []byte) (PrintResult, error) {
	return c.PrintJobWithOptions(ctx, jobName, pdfBytes, PrintOptions{Copies: 1})
}

// PrintJobWithOptions inspects printer readiness, negotiates format, and submits pdfBytes via Print-Job
// with the requested copies and duplex options, retrying transient errors up to the configured retry timeout.
func (c *Client) PrintJobWithOptions(ctx context.Context, jobName string, pdfBytes []byte, opts PrintOptions) (PrintResult, error) {
	if len(pdfBytes) == 0 {
		return PrintResult{}, errors.New("empty PDF payload")
	}
	if strings.TrimSpace(jobName) == "" {
		jobName = "printbot-job"
	}
	if opts.Copies < 1 {
		opts.Copies = 1
	}

	deadline := c.now().Add(c.retryTimeout)
	backoff := c.initialRetryBackoff()
	var cachedFmt string
	var cachedPayload []byte

	for {
		res, err := c.attemptPrint(ctx, jobName, pdfBytes, opts, &cachedFmt, &cachedPayload)
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil || !isRetryable(err) {
			return PrintResult{}, err
		}

		remaining := deadline.Sub(c.now())
		if remaining <= 0 {
			return PrintResult{}, err
		}

		wait := backoff
		if wait > remaining {
			wait = remaining
		}
		if sleepErr := c.sleep(ctx, wait); sleepErr != nil {
			return PrintResult{}, sleepErr
		}

		backoff *= 2
		if backoff > c.maxBackoff {
			backoff = c.maxBackoff
		}
	}
}

func (c *Client) initialRetryBackoff() time.Duration {
	b := c.initialBackoff
	if c.retryTimeout > 0 && c.retryTimeout < b*4 {
		b = c.retryTimeout / 4
		if b < minAdaptiveBackoff {
			b = minAdaptiveBackoff
		}
		if b > c.retryTimeout {
			b = c.retryTimeout
		}
	}
	return b
}

func (c *Client) attemptPrint(ctx context.Context, jobName string, pdfBytes []byte, opts PrintOptions, cachedFmt *string, cachedPayload *[]byte) (PrintResult, error) {
	attrs, err := c.GetPrinterAttributes(ctx)
	if err != nil {
		return PrintResult{}, err
	}

	stateRes, err := inspectPrinterState(attrs)
	if err != nil {
		return PrintResult{}, err
	}

	docFormat, payload, err := selectAndPreparePayload(ctx, attrs, pdfBytes, cachedFmt, cachedPayload)
	if err != nil {
		return PrintResult{}, err
	}

	copies := opts.Copies
	if copies < 1 {
		copies = 1
	}
	sides := "one-sided"
	if opts.Duplex {
		sides = "two-sided-long-edge"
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
	frame.WriteByte(tagJobAttributes)
	writeIntAttr(&frame, tagInteger, "copies", int32(copies))
	writeAttr(&frame, tagKeyword, "sides", sides)
	frame.WriteByte(tagEndOfAttributes)
	frame.Write(payload)

	if _, err := c.doIPP(ctx, frame.Bytes()); err != nil {
		return PrintResult{}, err
	}
	return stateRes, nil
}

func selectAndPreparePayload(ctx context.Context, attrs PrinterAttributes, pdfBytes []byte, cachedFmt *string, cachedPayload *[]byte) (string, []byte, error) {
	switch {
	case attrs.SupportsFormat("application/pdf"):
		return "application/pdf", pdfBytes, nil
	case attrs.SupportsFormat("image/pwg-raster"):
		if *cachedFmt == "image/pwg-raster" && len(*cachedPayload) > 0 {
			return *cachedFmt, *cachedPayload, nil
		}
		dpi := pickPWGRasterDPI(attrs.PWGRasterResolutions)
		var encoded []byte
		switch pickPWGRasterType(attrs.PWGRasterTypes) {
		case "black_1":
			pages, err := render.RasterizeMono(ctx, pdfBytes, dpi)
			if err != nil {
				return "", nil, fmt.Errorf("rasterize mono PDF for PWG raster: %w", err)
			}
			encoded = EncodePWGRasterMono(pages, dpi)
		case "srgb_8":
			pages, err := render.RasterizeGray(ctx, pdfBytes, dpi)
			if err != nil {
				return "", nil, fmt.Errorf("rasterize gray PDF for PWG raster: %w", err)
			}
			encoded = EncodePWGRasterSRGB(pages, dpi)
		default: // "sgray_8"
			pages, err := render.RasterizeGray(ctx, pdfBytes, dpi)
			if err != nil {
				return "", nil, fmt.Errorf("rasterize gray PDF for PWG raster: %w", err)
			}
			encoded = EncodePWGRasterGray(pages, dpi)
		}
		*cachedFmt = "image/pwg-raster"
		*cachedPayload = encoded
		return *cachedFmt, *cachedPayload, nil
	default:
		return "", nil, fmt.Errorf("printer supports neither application/pdf nor image/pwg-raster (supported: %v)", attrs.DocumentFormatsSupported)
	}
}

func pickPWGRasterType(supported []string) string {
	if len(supported) == 0 {
		return "sgray_8"
	}
	has := func(want string) bool {
		for _, t := range supported {
			if strings.EqualFold(strings.TrimSpace(t), want) {
				return true
			}
		}
		return false
	}
	switch {
	case has("sgray_8"):
		return "sgray_8"
	case has("black_1"):
		return "black_1"
	case has("srgb_8"):
		return "srgb_8"
	default:
		return "sgray_8"
	}
}

func pickPWGRasterDPI(supported []int) int {
	if len(supported) == 0 {
		return pwgDefaultDPI
	}
	best := 0
	for _, r := range supported {
		if r == pwgDefaultDPI {
			return pwgDefaultDPI
		}
		if r > best {
			best = r
		}
	}
	if best > 0 {
		return best
	}
	return pwgDefaultDPI
}

func isRetryable(err error) bool {
	var pe *PrinterError
	return errors.As(err, &pe) && pe.Retryable
}

func inspectPrinterState(attrs PrinterAttributes) (PrintResult, error) {
	var res PrintResult
	bestPriority := 0
	fatalReason := ""
	var stoppedReason string
	var errorReason string

	setFatal := func(priority int, msg string) {
		if priority > bestPriority {
			bestPriority = priority
			fatalReason = msg
		}
	}

	for _, raw := range attrs.StateReasons {
		trimmed := strings.ToLower(strings.TrimSpace(raw))
		base := normalizeStateReason(trimmed)
		if base == "" || base == "none" || base == "other" {
			continue
		}
		switch base {
		case "toner-low", "marker-supply-low":
			res.TonerLow = true
		case "door-open", "cover-open", "interlock-open":
			setFatal(10, "Printer door/cover is open")
		case "media-empty", "media-needed":
			setFatal(9, "Printer is out of paper")
		case "media-jam":
			setFatal(8, "Printer has a paper jam")
		case "marker-supply-empty", "toner-empty":
			setFatal(7, "Printer toner is empty")
		case "input-tray-missing":
			setFatal(6, "Printer paper tray is missing")
		case "output-area-full":
			setFatal(5, "Printer output tray is full")
		case "offline":
			setFatal(4, "Printer is offline")
		case "shutdown":
			setFatal(3, "Printer is shut down")
		case "paused", "moving-to-paused":
			setFatal(2, "Printer is paused")
		case "stopped", "stopped-partly":
			setFatal(1, "Printer is stopped")
		default:
			if strings.HasSuffix(trimmed, "-error") && errorReason == "" {
				errorReason = base
			} else if stoppedReason == "" && !strings.HasSuffix(trimmed, "-report") && !strings.HasSuffix(trimmed, "-warning") {
				stoppedReason = base
			}
		}
	}

	// Specific fatal states (out of paper, door open, offline, etc.) take precedence over generic "stopped".
	if bestPriority >= 2 {
		return PrintResult{}, &PrinterError{Reason: fatalReason, Retryable: false}
	}
	if errorReason != "" {
		return PrintResult{}, &PrinterError{Reason: fmt.Sprintf("Printer error (%s)", errorReason), Retryable: false}
	}
	if bestPriority > 0 {
		if stoppedReason != "" {
			return PrintResult{}, &PrinterError{Reason: fmt.Sprintf("Printer is stopped (%s)", stoppedReason), Retryable: false}
		}
		return PrintResult{}, &PrinterError{Reason: fatalReason, Retryable: false}
	}
	if attrs.State == 5 {
		if stoppedReason != "" {
			return PrintResult{}, &PrinterError{Reason: fmt.Sprintf("Printer is stopped (%s)", stoppedReason), Retryable: false}
		}
		return PrintResult{}, &PrinterError{Reason: "Printer is stopped", Retryable: false}
	}
	return res, nil
}

func normalizeStateReason(reason string) string {
	for _, suffix := range []string{"-error", "-warning", "-report"} {
		if strings.HasSuffix(reason, suffix) {
			return strings.TrimSuffix(reason, suffix)
		}
	}
	return reason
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
		if ctx.Err() != nil {
			return ippResponse{}, ctx.Err()
		}
		return ippResponse{}, &PrinterError{
			Reason:    "Printer is unreachable",
			Retryable: true,
			Err:       fmt.Errorf("IPP HTTP request to %s: %w", c.httpURL, err),
		}
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		if ctx.Err() != nil {
			return ippResponse{}, ctx.Err()
		}
		return ippResponse{}, &PrinterError{
			Reason:    "Printer connection interrupted",
			Retryable: true,
			Err:       fmt.Errorf("read IPP HTTP response: %w", err),
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if isTransientHTTPStatus(resp.StatusCode) {
			return ippResponse{}, &PrinterError{
				Reason:    fmt.Sprintf("Printer temporarily unavailable (HTTP %d)", resp.StatusCode),
				Retryable: true,
			}
		}
		return ippResponse{}, &PrinterError{
			Reason:    fmt.Sprintf("Printer HTTP error %d", resp.StatusCode),
			Retryable: false,
			Err:       errors.New(strings.TrimSpace(string(raw))),
		}
	}

	parsed, err := parseResponse(raw)
	if err != nil {
		return ippResponse{}, err
	}
	if parsed.statusCode >= 0x0100 {
		return parsed, classifyIPPStatusError(parsed)
	}
	return parsed, nil
}

func isTransientHTTPStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func classifyIPPStatusError(parsed ippResponse) error {
	msg := ""
	if msgs := parsed.strings("status-message"); len(msgs) > 0 {
		msg = msgs[0]
	}
	statusErr := fmt.Errorf("IPP error status 0x%04x", parsed.statusCode)
	if msg != "" {
		statusErr = fmt.Errorf("IPP error status 0x%04x (%s)", parsed.statusCode, msg)
	}

	switch parsed.statusCode {
	case 0x0507: // server-error-busy
		return &PrinterError{Reason: "Printer is busy", Retryable: true, Err: statusErr}
	case 0x0502: // server-error-service-unavailable
		return &PrinterError{Reason: "Printer service unavailable", Retryable: true, Err: statusErr}
	case 0x0505: // server-error-temporary-error
		return &PrinterError{Reason: "Printer temporary error", Retryable: true, Err: statusErr}
	default:
		return statusErr
	}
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

func writeIntAttr(b *bytes.Buffer, tag uint8, name string, val int32) {
	b.WriteByte(tag)
	_ = binary.Write(b, binary.BigEndian, uint16(len(name)))
	b.WriteString(name)
	_ = binary.Write(b, binary.BigEndian, uint16(4))
	_ = binary.Write(b, binary.BigEndian, val)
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

func (r ippResponse) resolutionsDPI(name string) []int {
	vals := r.attrs[name]
	if len(vals) == 0 {
		return nil
	}
	var out []int
	for _, v := range vals {
		if v.tag != tagResolution || len(v.raw) != 9 {
			continue
		}
		xres := int(int32(binary.BigEndian.Uint32(v.raw[0:4])))
		yres := int(int32(binary.BigEndian.Uint32(v.raw[4:8])))
		units := v.raw[8]
		if xres <= 0 || xres != yres {
			continue
		}
		switch units {
		case 3: // dots per inch
			out = append(out, xres)
		case 4: // dots per cm -> convert to dpi
			out = append(out, int(float64(xres)*2.54+0.5))
		}
	}
	return out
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
