package update

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultAPIBase is the standard GitHub REST API base URL.
	DefaultAPIBase = "https://api.github.com"

	maxReleaseJSONBytes = 1 << 20   // 1 MiB
	maxChecksumsBytes   = 1 << 20   // 1 MiB
	maxBinaryBytes      = 128 << 20 // 128 MiB
	checksumsAssetName  = "SHA256SUMS"
)

// SelftestRunner validates a candidate binary before swapping it into place.
type SelftestRunner func(ctx context.Context, binaryPath, configPath, secretsPath string) error

// ExitFunc terminates the process so systemd can restart into the updated binary.
type ExitFunc func(code int)

// Options configures an Updater instance.
type Options struct {
	Repo           string
	CurrentVersion string
	APIBase        string
	GOOS           string
	GOARCH         string
	BinaryPath     string
	ConfigPath     string
	SecretsPath    string
	MarkerPath     string
	HTTPClient     *http.Client
	SelftestRunner SelftestRunner
	ExitFn         ExitFunc
}

// CheckResult describes the outcome of checking GitHub Releases for a newer version.
type CheckResult struct {
	CurrentVersion  string
	LatestVersion   string
	UpdateAvailable bool
	BinaryAssetName string
	BinaryURL       string
	ChecksumsURL    string
}

// ApplyResult describes a completed binary self-update ready for restart.
type ApplyResult struct {
	PreviousVersion string
	NewVersion      string
	BackupPath      string
}

// Semver represents a parsed semantic version (vMAJOR.MINOR.PATCH[-PRERELEASE]).
type Semver struct {
	Major      int
	Minor      int
	Patch      int
	Prerelease string
}

// Updater checks GitHub Releases, verifies checksums, runs candidate selftest,
// atomically swaps binaries with a .old backup, and manages the post-restart marker.
type Updater struct {
	repo           string
	currentVersion string
	apiBase        string
	goos           string
	goarch         string
	binaryPath     string
	configPath     string
	secretsPath    string
	markerPath     string
	httpClient     *http.Client
	selftest       SelftestRunner
	exitFn         ExitFunc
}

// New constructs an Updater with defaults applied for omitted runtime fields.
func New(opts Options) (*Updater, error) {
	repo := strings.TrimSpace(opts.Repo)
	if repo == "" {
		return nil, errors.New("github_repo is required")
	}
	cur := strings.TrimSpace(opts.CurrentVersion)
	if cur == "" {
		cur = "dev"
	}
	apiBase := strings.TrimRight(strings.TrimSpace(opts.APIBase), "/")
	if apiBase == "" {
		apiBase = DefaultAPIBase
	}
	goos := strings.TrimSpace(opts.GOOS)
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := strings.TrimSpace(opts.GOARCH)
	if goarch == "" {
		goarch = runtime.GOARCH
	}

	binPath := strings.TrimSpace(opts.BinaryPath)
	if binPath == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("resolve executable path: %w", err)
		}
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		binPath = exe
	}

	markerPath := strings.TrimSpace(opts.MarkerPath)
	if markerPath == "" {
		if stateDir := strings.TrimSpace(os.Getenv("STATE_DIRECTORY")); stateDir != "" {
			markerPath = filepath.Join(stateDir, "update-marker")
		} else {
			markerPath = filepath.Join(filepath.Dir(binPath), ".printbot-updated")
		}
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second}
	}
	selftest := opts.SelftestRunner
	if selftest == nil {
		selftest = DefaultSelftestRunner
	}
	exitFn := opts.ExitFn
	if exitFn == nil {
		exitFn = os.Exit
	}

	return &Updater{
		repo:           repo,
		currentVersion: cur,
		apiBase:        apiBase,
		goos:           goos,
		goarch:         goarch,
		binaryPath:     binPath,
		configPath:     strings.TrimSpace(opts.ConfigPath),
		secretsPath:    strings.TrimSpace(opts.SecretsPath),
		markerPath:     markerPath,
		httpClient:     httpClient,
		selftest:       selftest,
		exitFn:         exitFn,
	}, nil
}

// CurrentVersion returns the running version string.
func (u *Updater) CurrentVersion() string {
	return u.currentVersion
}

// DefaultSelftestRunner executes `<binaryPath> selftest` with the active config and secrets flags.
func DefaultSelftestRunner(ctx context.Context, binaryPath, configPath, secretsPath string) error {
	args := []string{"selftest"}
	if configPath != "" {
		args = append(args, "--config", configPath)
	}
	if secretsPath != "" {
		args = append(args, "--secrets", secretsPath)
	}
	cmd := exec.CommandContext(ctx, binaryPath, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			return err
		}
		return fmt.Errorf("%w: %s", err, msg)
	}
	return nil
}

type githubRelease struct {
	TagName string        `json:"tag_name"`
	Assets  []githubAsset `json:"assets"`
}

type githubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// CheckLatest queries `/repos/<repo>/releases/latest` and compares versions.
func (u *Updater) CheckLatest(ctx context.Context) (CheckResult, error) {
	rel, err := u.fetchLatestRelease(ctx)
	if err != nil {
		return CheckResult{}, err
	}

	newer, err := IsNewerVersion(u.currentVersion, rel.TagName)
	if err != nil {
		return CheckResult{}, fmt.Errorf("invalid release tag %q: %w", rel.TagName, err)
	}

	assetName := fmt.Sprintf("printbot-%s-%s", u.goos, u.goarch)
	var binURL, sumsURL string
	for _, a := range rel.Assets {
		switch a.Name {
		case assetName:
			binURL = a.BrowserDownloadURL
		case checksumsAssetName:
			sumsURL = a.BrowserDownloadURL
		}
	}

	return CheckResult{
		CurrentVersion:  u.currentVersion,
		LatestVersion:   rel.TagName,
		UpdateAvailable: newer,
		BinaryAssetName: assetName,
		BinaryURL:       binURL,
		ChecksumsURL:    sumsURL,
	}, nil
}

// ApplyUpdate downloads the release binary and SHA256SUMS, verifies the checksum,
// executes candidate selftest, atomically swaps the binary keeping a .old backup,
// and writes the post-restart marker.
func (u *Updater) ApplyUpdate(ctx context.Context, expectedTag string) (ApplyResult, error) {
	check, err := u.CheckLatest(ctx)
	if err != nil {
		return ApplyResult{}, err
	}
	if expectedTag != "" && check.LatestVersion != expectedTag {
		return ApplyResult{}, fmt.Errorf("latest release is now %s (expected %s); run /update again", check.LatestVersion, expectedTag)
	}
	if !check.UpdateAvailable {
		return ApplyResult{}, fmt.Errorf("already up to date (%s)", u.currentVersion)
	}
	if check.BinaryURL == "" {
		return ApplyResult{}, fmt.Errorf("release %s missing asset %s", check.LatestVersion, check.BinaryAssetName)
	}
	if check.ChecksumsURL == "" {
		return ApplyResult{}, fmt.Errorf("release %s missing %s", check.LatestVersion, checksumsAssetName)
	}

	expectedDigest, err := u.fetchExpectedDigest(ctx, check.ChecksumsURL, check.BinaryAssetName)
	if err != nil {
		return ApplyResult{}, err
	}

	tmpPath, err := u.downloadAndVerifyBinary(ctx, check.BinaryURL, expectedDigest)
	if err != nil {
		return ApplyResult{}, err
	}
	defer func() {
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := u.selftest(ctx, tmpPath, u.configPath, u.secretsPath); err != nil {
		return ApplyResult{}, fmt.Errorf("candidate selftest failed: %w", err)
	}

	backupPath := u.binaryPath + ".old"
	if err := backupAndSwap(u.binaryPath, backupPath, tmpPath); err != nil {
		return ApplyResult{}, err
	}
	tmpPath = "" // ownership transferred to u.binaryPath

	if err := u.writeMarker(check.LatestVersion); err != nil {
		return ApplyResult{}, fmt.Errorf("write restart marker: %w", err)
	}

	return ApplyResult{
		PreviousVersion: u.currentVersion,
		NewVersion:      check.LatestVersion,
		BackupPath:      backupPath,
	}, nil
}

// TriggerRestart invokes the configured exit function (os.Exit(0) in production).
func (u *Updater) TriggerRestart() {
	u.exitFn(0)
}

// ReadMarker returns the pending post-update version if a marker file exists.
func (u *Updater) ReadMarker() (string, bool, error) {
	data, err := os.ReadFile(u.markerPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	ver := strings.TrimSpace(string(data))
	if ver == "" {
		return "", false, nil
	}
	return ver, true, nil
}

// ClearMarker removes the post-restart notification marker file.
func (u *Updater) ClearMarker() error {
	err := os.Remove(u.markerPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (u *Updater) writeMarker(version string) error {
	dir := filepath.Dir(u.markerPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".printbot-marker-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.WriteString(strings.TrimSpace(version) + "\n"); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, u.markerPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func (u *Updater) fetchLatestRelease(ctx context.Context) (githubRelease, error) {
	url := fmt.Sprintf("%s/repos/%s/releases/latest", u.apiBase, u.repo)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return githubRelease{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "printbot/"+u.currentVersion)

	resp, err := u.httpClient.Do(req)
	if err != nil {
		return githubRelease{}, fmt.Errorf("fetch latest release: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return githubRelease{}, fmt.Errorf("github releases HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReleaseJSONBytes+1))
	if err != nil {
		return githubRelease{}, fmt.Errorf("read release JSON: %w", err)
	}
	if len(raw) > maxReleaseJSONBytes {
		return githubRelease{}, errors.New("release JSON exceeds size limit")
	}

	var rel githubRelease
	if err := json.Unmarshal(raw, &rel); err != nil {
		return githubRelease{}, fmt.Errorf("decode release JSON: %w", err)
	}
	if strings.TrimSpace(rel.TagName) == "" {
		return githubRelease{}, errors.New("release missing tag_name")
	}
	return rel, nil
}

func (u *Updater) fetchExpectedDigest(ctx context.Context, sumsURL, assetName string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sumsURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "printbot/"+u.currentVersion)

	resp, err := u.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", checksumsAssetName, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("download %s HTTP %d", checksumsAssetName, resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxChecksumsBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", checksumsAssetName, err)
	}
	if len(raw) > maxChecksumsBytes {
		return nil, fmt.Errorf("%s exceeds size limit", checksumsAssetName)
	}

	return parseSHA256SUMS(raw, assetName)
}

func parseSHA256SUMS(data []byte, assetName string) ([]byte, error) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		hexSum := fields[0]
		name := strings.TrimPrefix(fields[1], "*")
		name = strings.TrimPrefix(name, "./")
		if name != assetName {
			continue
		}
		digest, err := hex.DecodeString(hexSum)
		if err != nil || len(digest) != sha256.Size {
			return nil, fmt.Errorf("invalid SHA-256 checksum for %s in %s", assetName, checksumsAssetName)
		}
		return digest, nil
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan %s: %w", checksumsAssetName, err)
	}
	return nil, fmt.Errorf("%s missing entry for %s", checksumsAssetName, assetName)
}

func (u *Updater) downloadAndVerifyBinary(ctx context.Context, binURL string, expectedDigest []byte) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, binURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "printbot/"+u.currentVersion)

	resp, err := u.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("download binary: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("download binary HTTP %d", resp.StatusCode)
	}

	dir := filepath.Dir(u.binaryPath)
	tmp, err := os.CreateTemp(dir, ".printbot-update-*")
	if err != nil {
		return "", fmt.Errorf("create temp binary in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	limited := io.LimitReader(resp.Body, maxBinaryBytes+1)
	written, err := io.Copy(io.MultiWriter(tmp, hasher), limited)
	if err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write candidate binary: %w", err)
	}
	if written > maxBinaryBytes {
		_ = tmp.Close()
		return "", fmt.Errorf("candidate binary exceeds %d byte limit", maxBinaryBytes)
	}
	if err := tmp.Chmod(0o755); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("chmod candidate binary: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close candidate binary: %w", err)
	}

	actualDigest := hasher.Sum(nil)
	if subtle.ConstantTimeCompare(actualDigest, expectedDigest) != 1 {
		return "", fmt.Errorf("SHA-256 checksum mismatch (got %s, want %s)",
			hex.EncodeToString(actualDigest), hex.EncodeToString(expectedDigest))
	}

	cleanup = false
	return tmpPath, nil
}

func backupAndSwap(binaryPath, backupPath, candidatePath string) error {
	if err := createBackup(binaryPath, backupPath); err != nil {
		return fmt.Errorf("create backup %s: %w", backupPath, err)
	}
	if err := os.Rename(candidatePath, binaryPath); err != nil {
		return fmt.Errorf("atomic swap %s: %w", binaryPath, err)
	}
	return nil
}

func createBackup(srcPath, backupPath string) error {
	dir := filepath.Dir(backupPath)
	tmpBackup, err := os.CreateTemp(dir, ".printbot-backup-*")
	if err != nil {
		return err
	}
	tmpName := tmpBackup.Name()
	_ = tmpBackup.Close()
	_ = os.Remove(tmpName)

	// Prefer a hardlink so the backup is instantaneous and shares the old inode;
	// fall back to copying if the filesystem forbids hardlinks.
	if err := os.Link(srcPath, tmpName); err != nil {
		if copyErr := copyFile(srcPath, tmpName, 0o755); copyErr != nil {
			_ = os.Remove(tmpName)
			return copyErr
		}
	}
	if err := os.Rename(tmpName, backupPath); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// ParseSemver parses strings like "v1.2.3" or "1.2.3-rc.1+build".
func ParseSemver(s string) (Semver, error) {
	raw := strings.TrimSpace(s)
	raw = strings.TrimPrefix(raw, "v")
	if raw == "" {
		return Semver{}, errors.New("empty version")
	}
	if idx := strings.IndexByte(raw, '+'); idx >= 0 {
		raw = raw[:idx]
	}

	var prerelease string
	if idx := strings.IndexByte(raw, '-'); idx >= 0 {
		prerelease = raw[idx+1:]
		if prerelease == "" {
			return Semver{}, fmt.Errorf("empty prerelease in %q", s)
		}
		raw = raw[:idx]
	}

	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return Semver{}, fmt.Errorf("expected MAJOR.MINOR.PATCH in %q", s)
	}
	maj, err := parseNonNegInt(parts[0])
	if err != nil {
		return Semver{}, fmt.Errorf("invalid major version in %q: %w", s, err)
	}
	min, err := parseNonNegInt(parts[1])
	if err != nil {
		return Semver{}, fmt.Errorf("invalid minor version in %q: %w", s, err)
	}
	pat, err := parseNonNegInt(parts[2])
	if err != nil {
		return Semver{}, fmt.Errorf("invalid patch version in %q: %w", s, err)
	}

	return Semver{
		Major:      maj,
		Minor:      min,
		Patch:      pat,
		Prerelease: prerelease,
	}, nil
}

func parseNonNegInt(s string) (int, error) {
	if s == "" {
		return 0, errors.New("empty component")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("non-numeric %q", s)
		}
	}
	return strconv.Atoi(s)
}

// CompareSemver returns -1 if a < b, 0 if a == b, and +1 if a > b.
func CompareSemver(a, b Semver) int {
	if a.Major != b.Major {
		return cmpInt(a.Major, b.Major)
	}
	if a.Minor != b.Minor {
		return cmpInt(a.Minor, b.Minor)
	}
	if a.Patch != b.Patch {
		return cmpInt(a.Patch, b.Patch)
	}
	if a.Prerelease == b.Prerelease {
		return 0
	}
	if a.Prerelease == "" {
		return 1
	}
	if b.Prerelease == "" {
		return -1
	}
	return comparePrerelease(a.Prerelease, b.Prerelease)
}

func comparePrerelease(a, b string) int {
	ap := strings.Split(a, ".")
	bp := strings.Split(b, ".")
	n := len(ap)
	if len(bp) < n {
		n = len(bp)
	}
	for i := 0; i < n; i++ {
		an, aErr := parseNonNegInt(ap[i])
		bn, bErr := parseNonNegInt(bp[i])
		switch {
		case aErr == nil && bErr == nil:
			if an != bn {
				return cmpInt(an, bn)
			}
		case aErr == nil && bErr != nil:
			return -1
		case aErr != nil && bErr == nil:
			return 1
		default:
			if ap[i] != bp[i] {
				if ap[i] < bp[i] {
					return -1
				}
				return 1
			}
		}
	}
	return cmpInt(len(ap), len(bp))
}

func cmpInt(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

// IsNewerVersion returns true if latest is strictly newer than current.
// A non-semver running version (such as "dev") is treated as older than any valid semver release.
func IsNewerVersion(current, latest string) (bool, error) {
	lat, err := ParseSemver(latest)
	if err != nil {
		return false, err
	}
	cur, err := ParseSemver(current)
	if err != nil {
		return true, nil
	}
	return CompareSemver(cur, lat) < 0, nil
}
