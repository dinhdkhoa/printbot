package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIVersion(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := runCLI(context.Background(), []string{"version"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%s)", code, errBuf.String())
	}
	if !strings.HasPrefix(out.String(), "printbot ") {
		t.Fatalf("unexpected version output: %q", out.String())
	}
}

func TestCLISelftestPassAndFail(t *testing.T) {
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"PrintBot","username":"cli_printbot"}}`))
	}))
	defer tgSrv.Close()

	failIPP := false
	ippSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		reqID := binary.BigEndian.Uint32(body[4:8])
		if failIPP {
			http.Error(w, "printer offline", http.StatusServiceUnavailable)
			return
		}
		var b bytes.Buffer
		b.Write([]byte{0x02, 0x00, 0x00, 0x00})
		_ = binary.Write(&b, binary.BigEndian, reqID)
		b.WriteByte(0x01)
		writeAttr := func(tag byte, name, val string) {
			b.WriteByte(tag)
			_ = binary.Write(&b, binary.BigEndian, uint16(len(name)))
			b.WriteString(name)
			_ = binary.Write(&b, binary.BigEndian, uint16(len(val)))
			b.WriteString(val)
		}
		writeAttr(0x47, "attributes-charset", "utf-8")
		writeAttr(0x48, "attributes-natural-language", "en")
		b.WriteByte(0x04)
		b.WriteByte(0x23)
		_ = binary.Write(&b, binary.BigEndian, uint16(len("printer-state")))
		b.WriteString("printer-state")
		_ = binary.Write(&b, binary.BigEndian, uint16(4))
		_ = binary.Write(&b, binary.BigEndian, int32(3))
		writeAttr(0x42, "printer-name", "Brother")
		writeAttr(0x49, "document-format-supported", "application/pdf")
		b.WriteByte(0x03)

		w.Header().Set("Content-Type", "application/ipp")
		_, _ = w.Write(b.Bytes())
	}))
	defer ippSrv.Close()

	t.Setenv("TELEGRAM_BOT_TOKEN", "")
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	secPath := filepath.Join(dir, "secrets.env")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf(`
printer_url = %q
group_id = -100555
telegram_api_base = %q
`, ippSrv.URL+"/ipp/print", tgSrv.URL)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secPath, []byte("TELEGRAM_BOT_TOKEN=tok-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	code := runCLI(context.Background(), []string{"selftest", "--config", cfgPath, "--secrets", secPath}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("selftest pass exit code = %d, stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "@cli_printbot") || !strings.Contains(out.String(), "Brother") {
		t.Fatalf("unexpected selftest output: %q", out.String())
	}

	failIPP = true
	out.Reset()
	errBuf.Reset()
	code = runCLI(context.Background(), []string{"selftest", "--config", cfgPath, "--secrets", secPath}, &out, &errBuf)
	if code == 0 {
		t.Fatalf("expected non-zero exit code when printer fails")
	}
}

func TestCLIUnknownSubcommand(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := runCLI(context.Background(), []string{"bogus"}, &out, &errBuf)
	if code == 0 {
		t.Fatal("expected non-zero exit code for unknown subcommand")
	}
}
