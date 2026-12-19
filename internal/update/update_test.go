package update_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/dinhdkhoa/printbot/internal/update"
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

type mockReleaseServer struct {
	tagName  string
	assets   map[string][]byte
	status   int
	requests []string
}

func (m *mockReleaseServer) handler(baseURL *string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.requests = append(m.requests, r.URL.Path)
		if m.status != 0 && m.status != http.StatusOK {
			http.Error(w, "error", m.status)
			return
		}
		if r.URL.Path == "/repos/dinhdkhoa/printbot/releases/latest" {
			type asset struct {
				Name               string `json:"name"`
				BrowserDownloadURL string `json:"browser_download_url"`
			}
			var list []asset
			for name := range m.assets {
				list = append(list, asset{
					Name:               name,
					BrowserDownloadURL: *baseURL + "/download/" + name,
				})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": m.tagName,
				"assets":   list,
			})
			return
		}
		if strings.HasPrefix(r.URL.Path, "/download/") {
			name := strings.TrimPrefix(r.URL.Path, "/download/")
			data, ok := m.assets[name]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
			return
		}
		http.NotFound(w, r)
	})
}

func TestIsNewerVersion(t *testing.T) {
	tests := []struct {
		current string
		latest  string
		want    bool
		wantErr bool
	}{
		{"v1.0.0", "v1.0.1", true, false},
		{"v1.9.0", "v1.10.0", true, false},
		{"v1.2.3", "v2.0.0", true, false},
		{"v1.2.3", "v1.2.3", false, false},
		{"v1.3.0", "v1.2.9", false, false},
		{"v1.2.3-rc1", "v1.2.3", true, false},
		{"v1.2.3", "v1.2.3-rc1", false, false},
		{"dev", "v0.1.0", true, false},
		{"1.0.0", "v1.0.1", true, false},
		{"v1.0.0", "not-a-version", false, true},
	}
	for _, tc := range tests {
		t.Run(tc.current+"_to_"+tc.latest, func(t *testing.T) {
			got, err := update.IsNewerVersion(tc.current, tc.latest)
			if (err != nil) != tc.wantErr {
				t.Fatalf("IsNewerVersion(%q, %q) err = %v, wantErr = %v", tc.current, tc.latest, err, tc.wantErr)
			}
			if !tc.wantErr && got != tc.want {
				t.Fatalf("IsNewerVersion(%q, %q) = %v, want %v", tc.current, tc.latest, got, tc.want)
			}
		})
	}
}

func TestCheckLatest_UpToDateAndNewer(t *testing.T) {
	assetName := fmt.Sprintf("printbot-%s-%s", runtime.GOOS, runtime.GOARCH)
	binBytes := []byte("new-binary-content")
	sums := fmt.Sprintf("%s  %s\n", sha256Hex(binBytes), assetName)

	mock := &mockReleaseServer{
		tagName: "v1.2.0",
		assets: map[string][]byte{
			assetName:    binBytes,
			"SHA256SUMS": []byte(sums),
		},
	}
	var baseURL string
	srv := httptest.NewServer(mock.handler(&baseURL))
	defer srv.Close()
	baseURL = srv.URL

	dir := t.TempDir()
	binPath := filepath.Join(dir, "printbot")
	if err := os.WriteFile(binPath, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Up to date
	uSame, err := update.New(update.Options{
		Repo:           "dinhdkhoa/printbot",
		CurrentVersion: "v1.2.0",
		APIBase:        srv.URL,
		BinaryPath:     binPath,
		MarkerPath:     filepath.Join(dir, "marker"),
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := uSame.CheckLatest(context.Background())
	if err != nil {
		t.Fatalf("CheckLatest: %v", err)
	}
	if res.UpdateAvailable {
		t.Fatalf("expected UpdateAvailable=false for v1.2.0 -> v1.2.0")
	}

	// Newer available
	uOld, err := update.New(update.Options{
		Repo:           "dinhdkhoa/printbot",
		CurrentVersion: "v1.0.0",
		APIBase:        srv.URL,
		BinaryPath:     binPath,
		MarkerPath:     filepath.Join(dir, "marker"),
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err = uOld.CheckLatest(context.Background())
	if err != nil {
		t.Fatalf("CheckLatest: %v", err)
	}
	if !res.UpdateAvailable || res.LatestVersion != "v1.2.0" || res.CurrentVersion != "v1.0.0" {
		t.Fatalf("unexpected CheckResult: %+v", res)
	}
}

func TestApplyUpdate_Success_Backup_Marker_And_Exit(t *testing.T) {
	assetName := fmt.Sprintf("printbot-%s-%s", runtime.GOOS, runtime.GOARCH)
	oldContent := []byte("#!/bin/sh\necho old\n")
	newContent := []byte("#!/bin/sh\nif [ \"$1\" = \"selftest\" ]; then echo selftest-ok; exit 0; fi\nexit 1\n")
	sums := fmt.Sprintf("%s  %s\n", sha256Hex(newContent), assetName)

	mock := &mockReleaseServer{
		tagName: "v1.2.0",
		assets: map[string][]byte{
			assetName:    newContent,
			"SHA256SUMS": []byte(sums),
		},
	}
	var baseURL string
	srv := httptest.NewServer(mock.handler(&baseURL))
	defer srv.Close()
	baseURL = srv.URL

	dir := t.TempDir()
	binPath := filepath.Join(dir, "printbot")
	if err := os.WriteFile(binPath, oldContent, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.toml")
	secPath := filepath.Join(dir, "secrets.env")
	markerPath := filepath.Join(dir, "state", "update-marker")

	var testedBin, testedCfg, testedSec string
	exitCalled := false
	exitCode := -1

	u, err := update.New(update.Options{
		Repo:           "dinhdkhoa/printbot",
		CurrentVersion: "v1.0.0",
		APIBase:        srv.URL,
		BinaryPath:     binPath,
		ConfigPath:     cfgPath,
		SecretsPath:    secPath,
		MarkerPath:     markerPath,
		SelftestRunner: func(ctx context.Context, candidate, cfg, sec string) error {
			testedBin = candidate
			testedCfg = cfg
			testedSec = sec
			// Verify candidate is executable and in the same directory as active binary.
			if filepath.Dir(candidate) != dir {
				return fmt.Errorf("candidate dir = %s, want %s", filepath.Dir(candidate), dir)
			}
			return nil
		},
		ExitFn: func(code int) {
			exitCalled = true
			exitCode = code
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := u.ApplyUpdate(context.Background(), "v1.2.0")
	if err != nil {
		t.Fatalf("ApplyUpdate() unexpected error: %v", err)
	}
	if res.NewVersion != "v1.2.0" || res.PreviousVersion != "v1.0.0" {
		t.Fatalf("unexpected ApplyResult: %+v", res)
	}
	if testedBin == "" || testedCfg != cfgPath || testedSec != secPath {
		t.Fatalf("selftest args mismatch: bin=%q cfg=%q sec=%q", testedBin, testedCfg, testedSec)
	}

	gotBin, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotBin) != string(newContent) {
		t.Fatalf("active binary not updated")
	}

	gotOld, err := os.ReadFile(binPath + ".old")
	if err != nil {
		t.Fatalf("missing .old backup: %v", err)
	}
	if string(gotOld) != string(oldContent) {
		t.Fatalf(".old backup content mismatch")
	}

	ver, ok, err := u.ReadMarker()
	if err != nil || !ok || ver != "v1.2.0" {
		t.Fatalf("ReadMarker() = (%q, %v, %v), want (v1.2.0, true, nil)", ver, ok, err)
	}
	if err := u.ClearMarker(); err != nil {
		t.Fatalf("ClearMarker: %v", err)
	}
	ver, ok, err = u.ReadMarker()
	if err != nil || ok || ver != "" {
		t.Fatalf("expected empty marker after clear, got (%q, %v, %v)", ver, ok, err)
	}

	u.TriggerRestart()
	if !exitCalled || exitCode != 0 {
		t.Fatalf("TriggerRestart exitCalled=%v exitCode=%d, want true, 0", exitCalled, exitCode)
	}
}

func TestApplyUpdate_DefaultSelftestRunnerExecutesCandidate(t *testing.T) {
	assetName := fmt.Sprintf("printbot-%s-%s", runtime.GOOS, runtime.GOARCH)
	dir := t.TempDir()
	argsOut := filepath.Join(dir, "args.txt")
	newContent := []byte(fmt.Sprintf("#!/bin/sh\necho \"$@\" > %q\nexit 0\n", argsOut))
	sums := fmt.Sprintf("%s  %s\n", sha256Hex(newContent), assetName)

	mock := &mockReleaseServer{
		tagName: "v1.1.0",
		assets: map[string][]byte{
			assetName:    newContent,
			"SHA256SUMS": []byte(sums),
		},
	}
	var baseURL string
	srv := httptest.NewServer(mock.handler(&baseURL))
	defer srv.Close()
	baseURL = srv.URL

	binPath := filepath.Join(dir, "printbot")
	if err := os.WriteFile(binPath, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}

	u, err := update.New(update.Options{
		Repo:           "dinhdkhoa/printbot",
		CurrentVersion: "v1.0.0",
		APIBase:        srv.URL,
		BinaryPath:     binPath,
		ConfigPath:     "/tmp/cfg.toml",
		SecretsPath:    "/tmp/sec.env",
		MarkerPath:     filepath.Join(dir, "marker"),
		ExitFn:         func(int) {},
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := u.ApplyUpdate(context.Background(), "v1.1.0"); err != nil {
		t.Fatalf("ApplyUpdate with default runner failed: %v", err)
	}

	gotArgs, err := os.ReadFile(argsOut)
	if err != nil {
		t.Fatal(err)
	}
	wantArgs := "selftest --config /tmp/cfg.toml --secrets /tmp/sec.env"
	if strings.TrimSpace(string(gotArgs)) != wantArgs {
		t.Fatalf("candidate args = %q, want %q", strings.TrimSpace(string(gotArgs)), wantArgs)
	}
}

func TestApplyUpdate_ChecksumMismatchAbortsSafely(t *testing.T) {
	assetName := fmt.Sprintf("printbot-%s-%s", runtime.GOOS, runtime.GOARCH)
	oldContent := []byte("original-binary")
	badBinary := []byte("corrupted-binary")
	goodSum := sha256Hex([]byte("expected-binary"))
	sums := fmt.Sprintf("%s  %s\n", goodSum, assetName)

	mock := &mockReleaseServer{
		tagName: "v1.2.0",
		assets: map[string][]byte{
			assetName:    badBinary,
			"SHA256SUMS": []byte(sums),
		},
	}
	var baseURL string
	srv := httptest.NewServer(mock.handler(&baseURL))
	defer srv.Close()
	baseURL = srv.URL

	dir := t.TempDir()
	binPath := filepath.Join(dir, "printbot")
	if err := os.WriteFile(binPath, oldContent, 0o755); err != nil {
		t.Fatal(err)
	}
	markerPath := filepath.Join(dir, "marker")

	selftestCalled := false
	u, err := update.New(update.Options{
		Repo:           "dinhdkhoa/printbot",
		CurrentVersion: "v1.0.0",
		APIBase:        srv.URL,
		BinaryPath:     binPath,
		MarkerPath:     markerPath,
		SelftestRunner: func(context.Context, string, string, string) error {
			selftestCalled = true
			return nil
		},
		ExitFn: func(int) {},
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := u.ApplyUpdate(context.Background(), "v1.2.0"); err == nil {
		t.Fatal("expected checksum mismatch error")
	}
	if selftestCalled {
		t.Fatal("selftest must NOT run when checksum fails")
	}

	gotBin, _ := os.ReadFile(binPath)
	if string(gotBin) != string(oldContent) {
		t.Fatalf("active binary modified after checksum failure")
	}
	if _, err := os.Stat(binPath + ".old"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no .old backup on abort")
	}
	if _, err := os.Stat(markerPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no marker on abort")
	}
}

func TestApplyUpdate_SelftestFailureAbortsSafely(t *testing.T) {
	assetName := fmt.Sprintf("printbot-%s-%s", runtime.GOOS, runtime.GOARCH)
	oldContent := []byte("original-binary")
	newContent := []byte("bad-runtime-binary")
	sums := fmt.Sprintf("%s  %s\n", sha256Hex(newContent), assetName)

	mock := &mockReleaseServer{
		tagName: "v1.2.0",
		assets: map[string][]byte{
			assetName:    newContent,
			"SHA256SUMS": []byte(sums),
		},
	}
	var baseURL string
	srv := httptest.NewServer(mock.handler(&baseURL))
	defer srv.Close()
	baseURL = srv.URL

	dir := t.TempDir()
	binPath := filepath.Join(dir, "printbot")
	if err := os.WriteFile(binPath, oldContent, 0o755); err != nil {
		t.Fatal(err)
	}
	markerPath := filepath.Join(dir, "marker")

	u, err := update.New(update.Options{
		Repo:           "dinhdkhoa/printbot",
		CurrentVersion: "v1.0.0",
		APIBase:        srv.URL,
		BinaryPath:     binPath,
		MarkerPath:     markerPath,
		SelftestRunner: func(context.Context, string, string, string) error {
			return errors.New("printer unreachable")
		},
		ExitFn: func(int) {},
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := u.ApplyUpdate(context.Background(), "v1.2.0"); err == nil {
		t.Fatal("expected selftest failure error")
	}

	gotBin, _ := os.ReadFile(binPath)
	if string(gotBin) != string(oldContent) {
		t.Fatalf("active binary modified after selftest failure")
	}
	if _, err := os.Stat(binPath + ".old"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no .old backup on abort")
	}
	if _, err := os.Stat(markerPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no marker on abort")
	}
}
