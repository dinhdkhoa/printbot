package install_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/dinhdkhoa/printbot/internal/config"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	return filepath.Dir(wd)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func currentArch() string {
	switch runtime.GOARCH {
	case "amd64", "arm64":
		return runtime.GOARCH
	default:
		return "amd64"
	}
}

type releaseMock struct {
	tagName string
	assets  map[string][]byte
}

func (m *releaseMock) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		baseURL := "http://" + r.Host
		switch {
		case r.URL.Path == "/repos/dinhdkhoa/printbot/releases/latest":
			type asset struct {
				Name               string `json:"name"`
				BrowserDownloadURL string `json:"browser_download_url"`
			}
			var list []asset
			for name := range m.assets {
				list = append(list, asset{
					Name:               name,
					BrowserDownloadURL: baseURL + "/download/" + name,
				})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": m.tagName,
				"assets":   list,
			})
		case strings.HasPrefix(r.URL.Path, "/download/"):
			name := strings.TrimPrefix(r.URL.Path, "/download/")
			data, ok := m.assets[name]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

type updateFixture struct {
	root       string
	binDir     string
	binPath    string
	backupPath string
	symlink    string
	configPath string
	secretPath string
	shimDir    string
	callsLog   string
}

func setupUpdateFixture(t *testing.T) updateFixture {
	t.Helper()
	root := t.TempDir()
	binDir := filepath.Join(root, "opt", "printbot")
	etcDir := filepath.Join(root, "etc", "printbot")
	usrBin := filepath.Join(root, "usr", "local", "bin")
	shimDir := filepath.Join(root, "shims")
	for _, d := range []string{binDir, etcDir, usrBin, shimDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	binPath := filepath.Join(binDir, "printbot")
	writeExecutable(t, binPath, "#!/usr/bin/env bash\necho 'printbot v1.0.0'\n")
	symlink := filepath.Join(usrBin, "printbot")
	if err := os.Symlink(binPath, symlink); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	configPath := filepath.Join(etcDir, "config.toml")
	if err := os.WriteFile(configPath, []byte("printer_url = \"ipp://192.168.2.165/ipp/print\"\ngroup_id = -100123\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	secretPath := filepath.Join(etcDir, "secrets.env")
	if err := os.WriteFile(secretPath, []byte("TELEGRAM_BOT_TOKEN=123456:ABC\n"), 0o600); err != nil {
		t.Fatalf("write secrets: %v", err)
	}

	callsLog := filepath.Join(root, "systemctl.log")
	systemctlShim := fmt.Sprintf("#!/usr/bin/env bash\necho \"$*\" >> %q\n", callsLog)
	writeExecutable(t, filepath.Join(shimDir, "systemctl"), systemctlShim)

	return updateFixture{
		root:       root,
		binDir:     binDir,
		binPath:    binPath,
		backupPath: binPath + ".old",
		symlink:    symlink,
		configPath: configPath,
		secretPath: secretPath,
		shimDir:    shimDir,
		callsLog:   callsLog,
	}
}

func runUpdateScript(t *testing.T, fix updateFixture, apiBase, arch string) (string, error) {
	t.Helper()
	script := filepath.Join(repoRoot(t), "install", "update.sh")
	cmd := exec.Command("bash", script)
	cmd.Env = append(os.Environ(),
		"PATH="+fix.shimDir+":"+os.Getenv("PATH"),
		"PRINTBOT_GITHUB_API_BASE="+apiBase,
		"PRINTBOT_BIN_DIR="+fix.binDir,
		"PRINTBOT_SYMLINK="+fix.symlink,
		"PRINTBOT_CONFIG="+fix.configPath,
		"PRINTBOT_SECRETS="+fix.secretPath,
		"PRINTBOT_ARCH="+arch,
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestUpdateScript_Success(t *testing.T) {
	fix := setupUpdateFixture(t)
	arch := currentArch()
	assetName := "printbot-linux-" + arch
	otherArch := "arm64"
	if arch == "arm64" {
		otherArch = "amd64"
	}
	otherAsset := "printbot-linux-" + otherArch

	selftestLog := filepath.Join(fix.root, "selftest.log")
	newBin := []byte(fmt.Sprintf(`#!/usr/bin/env bash
if [[ "${1:-}" == "version" ]]; then
  echo "printbot v1.2.0"
  exit 0
fi
if [[ "${1:-}" == "selftest" ]]; then
  echo "$*" > %q
  exit 0
fi
exit 1
`, selftestLog))
	otherBin := []byte("other-arch-binary")
	sums := fmt.Sprintf("%s  %s\n%s  %s\n", sha256Hex(newBin), assetName, sha256Hex(otherBin), otherAsset)

	srv := (&releaseMock{
		tagName: "v1.2.0",
		assets: map[string][]byte{
			assetName:    newBin,
			otherAsset:   otherBin,
			"SHA256SUMS": []byte(sums),
		},
	}).server(t)

	out, err := runUpdateScript(t, fix, srv.URL, arch)
	if err != nil {
		t.Fatalf("update.sh failed: %v\noutput:\n%s", err, out)
	}

	gotBin, err := os.ReadFile(fix.binPath)
	if err != nil {
		t.Fatalf("read updated binary: %v", err)
	}
	if !bytes.Equal(gotBin, newBin) {
		t.Fatalf("updated binary mismatch")
	}

	gotOld, err := os.ReadFile(fix.backupPath)
	if err != nil {
		t.Fatalf("read backup binary: %v", err)
	}
	if !strings.Contains(string(gotOld), "v1.0.0") {
		t.Fatalf("backup .old = %q, want old v1.0.0 script", string(gotOld))
	}

	stArgs, err := os.ReadFile(selftestLog)
	if err != nil {
		t.Fatalf("read selftest log: %v", err)
	}
	wantSelftest := fmt.Sprintf("selftest --config %s --secrets %s", fix.configPath, fix.secretPath)
	if strings.TrimSpace(string(stArgs)) != wantSelftest {
		t.Fatalf("selftest args = %q, want %q", strings.TrimSpace(string(stArgs)), wantSelftest)
	}

	scCalls, err := os.ReadFile(fix.callsLog)
	if err != nil {
		t.Fatalf("read systemctl log: %v", err)
	}
	if strings.TrimSpace(string(scCalls)) != "restart printbot" {
		t.Fatalf("systemctl calls = %q, want %q", strings.TrimSpace(string(scCalls)), "restart printbot")
	}

	cfgBytes, _ := os.ReadFile(fix.configPath)
	if !strings.Contains(string(cfgBytes), "group_id = -100123") {
		t.Fatalf("config.toml was altered: %q", string(cfgBytes))
	}
	secInfo, err := os.Stat(fix.secretPath)
	if err != nil {
		t.Fatalf("stat secrets.env: %v", err)
	}
	if secInfo.Mode().Perm() != 0o600 {
		t.Fatalf("secrets.env mode = %o, want 0600", secInfo.Mode().Perm())
	}
}

func TestUpdateScript_ChecksumMismatchAborts(t *testing.T) {
	fix := setupUpdateFixture(t)
	arch := currentArch()
	assetName := "printbot-linux-" + arch
	newBin := []byte("#!/usr/bin/env bash\nexit 0\n")
	badSums := fmt.Sprintf("%s  %s\n", strings.Repeat("0", 64), assetName)

	srv := (&releaseMock{
		tagName: "v1.2.0",
		assets: map[string][]byte{
			assetName:    newBin,
			"SHA256SUMS": []byte(badSums),
		},
	}).server(t)

	out, err := runUpdateScript(t, fix, srv.URL, arch)
	if err == nil {
		t.Fatalf("expected checksum mismatch error, got success:\n%s", out)
	}
	if !strings.Contains(out, "checksum") {
		t.Fatalf("expected checksum error message, got:\n%s", out)
	}

	gotBin, _ := os.ReadFile(fix.binPath)
	if !strings.Contains(string(gotBin), "v1.0.0") {
		t.Fatalf("existing binary modified after checksum failure: %q", string(gotBin))
	}
	if _, statErr := os.Stat(fix.backupPath); !os.IsNotExist(statErr) {
		t.Fatalf("backup .old should not exist on checksum failure")
	}
	if _, statErr := os.Stat(fix.callsLog); !os.IsNotExist(statErr) {
		t.Fatalf("systemctl should not be called on checksum failure")
	}
}

func TestUpdateScript_SelftestFailureAborts(t *testing.T) {
	fix := setupUpdateFixture(t)
	arch := currentArch()
	assetName := "printbot-linux-" + arch
	failingBin := []byte("#!/usr/bin/env bash\necho 'bad config' >&2\nexit 1\n")
	sums := fmt.Sprintf("%s  %s\n", sha256Hex(failingBin), assetName)

	srv := (&releaseMock{
		tagName: "v1.2.0",
		assets: map[string][]byte{
			assetName:    failingBin,
			"SHA256SUMS": []byte(sums),
		},
	}).server(t)

	out, err := runUpdateScript(t, fix, srv.URL, arch)
	if err == nil {
		t.Fatalf("expected selftest failure, got success:\n%s", out)
	}
	if !strings.Contains(out, "selftest failed") {
		t.Fatalf("expected selftest error message, got:\n%s", out)
	}

	gotBin, _ := os.ReadFile(fix.binPath)
	if !strings.Contains(string(gotBin), "v1.0.0") {
		t.Fatalf("existing binary modified after selftest failure: %q", string(gotBin))
	}
	if _, statErr := os.Stat(fix.backupPath); !os.IsNotExist(statErr) {
		t.Fatalf("backup .old should not exist on selftest failure")
	}
	if _, statErr := os.Stat(fix.callsLog); !os.IsNotExist(statErr) {
		t.Fatalf("systemctl should not be called on selftest failure")
	}
}

func TestUpdateScript_UnsupportedArchAborts(t *testing.T) {
	fix := setupUpdateFixture(t)
	out, err := runUpdateScript(t, fix, "http://127.0.0.1:1", "mips64")
	if err == nil {
		t.Fatalf("expected error for unsupported arch, got success:\n%s", out)
	}
	if !strings.Contains(out, "unsupported architecture") {
		t.Fatalf("expected unsupported architecture error, got:\n%s", out)
	}
}

func TestUpdateScript_NestedGitHubReleaseJSON(t *testing.T) {
	fix := setupUpdateFixture(t)
	arch := currentArch()
	assetName := "printbot-linux-" + arch
	newBin := []byte("#!/usr/bin/env bash\nexit 0\n")
	sums := fmt.Sprintf("%s  %s\n", sha256Hex(newBin), assetName)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		baseURL := "http://" + r.Host
		switch r.URL.Path {
		case "/repos/dinhdkhoa/printbot/releases/latest":
			w.Header().Set("Content-Type", "application/json")
			// Realistic GitHub API JSON with nested uploader objects and browser_download_url before name.
			_, _ = fmt.Fprintf(w, `{
				"tag_name": "v2.0.1",
				"body": "Release \"notes\" with {braces}",
				"assets": [
					{
						"url": "https://api.github.com/assets/1",
						"uploader": {"login": "github-actions[bot]", "id": 41898282},
						"browser_download_url": "%s/bin",
						"name": "%s"
					},
					{
						"uploader": {"login": "github-actions[bot]"},
						"browser_download_url": "%s/sums",
						"name": "SHA256SUMS"
					}
				]
			}`, baseURL, assetName, baseURL)
		case "/bin":
			_, _ = w.Write(newBin)
		case "/sums":
			_, _ = w.Write([]byte(sums))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	out, err := runUpdateScript(t, fix, srv.URL, arch)
	if err != nil {
		t.Fatalf("update.sh failed on nested release JSON: %v\n%s", err, out)
	}
	gotBin, _ := os.ReadFile(fix.binPath)
	if !bytes.Equal(gotBin, newBin) {
		t.Fatalf("binary not updated")
	}
}

func runInstallHelper(t *testing.T, extraEnv []string, bashSnippet string) (string, error) {
	t.Helper()
	script := filepath.Join(repoRoot(t), "install", "install.sh")
	full := fmt.Sprintf("source %q\n%s", script, bashSnippet)
	cmd := exec.Command("bash", "-c", full)
	cmd.Env = append(os.Environ(), extraEnv...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestInstallHelpers_SelectLatestDebianTemplate(t *testing.T) {
	pveamOut := `system          debian-11-standard_11.7-1_amd64.tar.zst
system          debian-12-standard_12.2-1_amd64.tar.zst
system          debian-12-standard_12.7-1_amd64.tar.zst
system          debian-13-standard_13.0-1_amd64.tar.zst
system          ubuntu-24.04-standard_24.04-2_amd64.tar.zst`

	out, err := runInstallHelper(t, nil, fmt.Sprintf("select_latest_debian_template amd64 <<'EOF'\n%s\nEOF", pveamOut))
	if err != nil {
		t.Fatalf("select_latest_debian_template failed: %v\n%s", err, out)
	}
	if strings.TrimSpace(out) != "debian-13-standard_13.0-1_amd64.tar.zst" {
		t.Fatalf("got template %q, want debian-13-standard_13.0-1_amd64.tar.zst", strings.TrimSpace(out))
	}

	pveamArm := `system          debian-12-standard_12.7-1_arm64.tar.zst
system          debian-13-standard_13.0-1_arm64.tar.zst`
	outArm, err := runInstallHelper(t, nil, fmt.Sprintf("select_latest_debian_template arm64 <<'EOF'\n%s\nEOF", pveamArm))
	if err != nil {
		t.Fatalf("select_latest_debian_template arm64 failed: %v\n%s", err, outArm)
	}
	if strings.TrimSpace(outArm) != "debian-13-standard_13.0-1_arm64.tar.zst" {
		t.Fatalf("got arm64 template %q, want debian-13-standard_13.0-1_arm64.tar.zst", strings.TrimSpace(outArm))
	}
}

func TestInstallHelpers_ValidateTelegramToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/botvalid-token/getMe":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":42,"is_bot":true,"username":"home_print_bot"}}`))
		case "/botbad-token/getMe":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"Unauthorized"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	out, err := runInstallHelper(t, []string{"PRINTBOT_TELEGRAM_API_BASE=" + srv.URL}, `validate_telegram_token "valid-token"`)
	if err != nil {
		t.Fatalf("validate_telegram_token valid failed: %v\n%s", err, out)
	}
	if strings.TrimSpace(out) != "home_print_bot" {
		t.Fatalf("got username %q, want home_print_bot", strings.TrimSpace(out))
	}

	if out, err := runInstallHelper(t, []string{"PRINTBOT_TELEGRAM_API_BASE=" + srv.URL}, `validate_telegram_token "bad-token"`); err == nil {
		t.Fatalf("expected failure for bad token, got: %s", out)
	}
}

func buildTestIPPResponse(reqID uint32, statusCode uint16) []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, uint16(0x0101)) // IPP 1.1
	_ = binary.Write(&b, binary.BigEndian, statusCode)
	_ = binary.Write(&b, binary.BigEndian, reqID)
	b.WriteByte(0x01) // operation-attributes-tag
	writeIPPAttr := func(tag byte, name, val string) {
		b.WriteByte(tag)
		_ = binary.Write(&b, binary.BigEndian, uint16(len(name)))
		b.WriteString(name)
		_ = binary.Write(&b, binary.BigEndian, uint16(len(val)))
		b.WriteString(val)
	}
	writeIPPAttr(0x47, "attributes-charset", "utf-8")
	writeIPPAttr(0x48, "attributes-natural-language", "en")
	b.WriteByte(0x04) // printer-attributes-tag
	writeIPPAttr(0x42, "printer-name", "Brother HL-L2360DW")
	b.WriteByte(0x03) // end-of-attributes-tag
	return b.Bytes()
}

func TestInstallHelpers_CheckIPPPrinter(t *testing.T) {
	var mu sync.Mutex
	var gotContentType string
	var gotOp uint16
	var statusToReturn atomic.Uint32
	statusToReturn.Store(0x0000)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || len(body) < 8 {
			http.Error(w, "bad ipp frame", http.StatusBadRequest)
			return
		}
		mu.Lock()
		gotContentType = r.Header.Get("Content-Type")
		gotOp = binary.BigEndian.Uint16(body[2:4])
		mu.Unlock()
		reqID := binary.BigEndian.Uint32(body[4:8])
		w.Header().Set("Content-Type", "application/ipp")
		_, _ = w.Write(buildTestIPPResponse(reqID, uint16(statusToReturn.Load())))
	}))
	defer srv.Close()

	// Valid IPP response
	out, err := runInstallHelper(t, nil, fmt.Sprintf("check_ipp_printer %q", srv.URL+"/ipp/print"))
	if err != nil {
		t.Fatalf("check_ipp_printer failed: %v\n%s", err, out)
	}
	mu.Lock()
	ct := gotContentType
	op := gotOp
	mu.Unlock()
	if ct != "application/ipp" {
		t.Fatalf("Content-Type = %q, want application/ipp", ct)
	}
	if op != 0x000B {
		t.Fatalf("IPP operation = 0x%04X, want 0x000B (Get-Printer-Attributes)", op)
	}

	// IPP error status (server-error-internal-error 0x0500)
	statusToReturn.Store(0x0500)
	if out, err := runInstallHelper(t, nil, fmt.Sprintf("check_ipp_printer %q", srv.URL+"/ipp/print")); err == nil {
		t.Fatalf("expected error on IPP 0x0500 status, got:\n%s", out)
	}

	// Unreachable port
	if out, err := runInstallHelper(t, nil, `check_ipp_printer "http://127.0.0.1:1/ipp/print"`); err == nil {
		t.Fatalf("expected error on unreachable printer, got:\n%s", out)
	}

	// Bare IP normalization
	out, err = runInstallHelper(t, nil, `normalize_printer_uri "192.168.2.165"`)
	if err != nil {
		t.Fatalf("normalize_printer_uri failed: %v\n%s", err, out)
	}
	if strings.TrimSpace(out) != "ipp://192.168.2.165/ipp/print" {
		t.Fatalf("normalized URI = %q, want ipp://192.168.2.165/ipp/print", strings.TrimSpace(out))
	}
}

func TestInstallHelpers_PollGroupID(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bottok/getUpdates" {
			http.NotFound(w, r)
			return
		}
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			// First poll: private DM /print (ignore) and group message without /print (ignore)
			_, _ = w.Write([]byte(`{"ok":true,"result":[
				{"update_id":1,"message":{"message_id":10,"chat":{"id":999,"type":"private"},"text":"/print"}},
				{"update_id":2,"message":{"message_id":11,"chat":{"id":-100111,"type":"supergroup","title":"Home"},"text":"hello"}}
			]}`))
			return
		}
		// Second poll: supergroup /print@bot command
		_, _ = w.Write([]byte(`{"ok":true,"result":[
			{"update_id":3,"message":{"message_id":12,"chat":{"id":-1001987654321,"type":"supergroup","title":"Household"},"text":"/print@home_print_bot"}}
		]}`))
	}))
	defer srv.Close()

	out, err := runInstallHelper(t, []string{"PRINTBOT_TELEGRAM_API_BASE=" + srv.URL}, `poll_group_id "tok" 5 0`)
	if err != nil {
		t.Fatalf("poll_group_id failed: %v\n%s", err, out)
	}
	if strings.TrimSpace(out) != "-1001987654321" {
		t.Fatalf("got group_id %q, want -1001987654321", strings.TrimSpace(out))
	}
}

func TestInstallHelpers_RenderConfigAndSecrets(t *testing.T) {
	out, err := runInstallHelper(t, nil, `render_config_toml "ipp://192.168.2.165/ipp/print" "-1001987654321"`)
	if err != nil {
		t.Fatalf("render_config_toml failed: %v\n%s", err, out)
	}
	for _, want := range []string{
		`printer_url = "ipp://192.168.2.165/ipp/print"`,
		`group_id = -1001987654321`,
		`pending_ttl = "1h"`,
		`print_retry = "2m"`,
		`github_repo = "dinhdkhoa/printbot"`,
		`state_dir = "/var/lib/printbot"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("config.toml missing %q in:\n%s", want, out)
		}
	}

	secOut, err := runInstallHelper(t, nil, `render_secrets_env "123456:SECRET"`)
	if err != nil {
		t.Fatalf("render_secrets_env failed: %v\n%s", err, secOut)
	}
	if strings.TrimSpace(secOut) != "TELEGRAM_BOT_TOKEN=123456:SECRET" {
		t.Fatalf("secrets.env = %q", secOut)
	}

	// Verify rendered config.toml and secrets.env parse cleanly with internal/config.Load.
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	secPath := filepath.Join(dir, "secrets.env")
	if err := os.WriteFile(cfgPath, []byte(out), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.WriteFile(secPath, []byte(secOut), 0o600); err != nil {
		t.Fatalf("write secrets: %v", err)
	}
	cfg, err := config.Load(cfgPath, secPath)
	if err != nil {
		t.Fatalf("config.Load failed on rendered installer files: %v", err)
	}
	if cfg.PrinterURL != "ipp://192.168.2.165/ipp/print" || cfg.GroupID != -1001987654321 || cfg.StateDir != "/var/lib/printbot" || cfg.BotToken != "123456:SECRET" {
		t.Fatalf("unexpected loaded config: %+v", cfg)
	}
}
