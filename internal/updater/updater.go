// Package updater implements self-updates for tork: rate-limit-free GitHub
// release discovery, SHA-256 verified binary downloads, smoke-test validation,
// state backups, atomic executable swaps, rollback, and source-build fallback.
package updater

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultRepo    = "melqtx/tork"
	DefaultBaseURL = "https://github.com"
	CheckInterval  = 6 * time.Hour
	CheckedFile    = "update.json"

	maxArchiveBytes  = 128 << 20 // 128 MiB
	maxBinaryBytes   = 128 << 20 // 128 MiB
	maxChecksumBytes = 4 << 10   // 4 KiB
)

var (
	// ErrNoReleaseAsset indicates the GitHub release exists but does not publish
	// a prebuilt archive for this platform yet.
	ErrNoReleaseAsset = errors.New("release does not include a prebuilt binary for this platform")
	// ErrNoRollback indicates no previous binary backup exists.
	ErrNoRollback = errors.New("no previous binary backup found for rollback")
)

// ManagedInstallError reports that tork is owned by an external package manager
// (Homebrew, Nix, etc.) and should be upgraded through that manager instead of
// mutating its store directly.
type ManagedInstallError struct {
	Manager string
	Path    string
	Hint    string
}

func (e *ManagedInstallError) Error() string {
	return fmt.Sprintf("tork at %s is managed by %s; update it with: %s", e.Path, e.Manager, e.Hint)
}

// Version represents a semantic version tag such as v0.6.1 or 0.7.0-rc1.
type Version struct {
	Major      uint64
	Minor      uint64
	Patch      uint64
	Prerelease string
}

// ParseVersion parses a semantic version string (with or without a leading "v").
func ParseVersion(raw string) (Version, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	if s == "" {
		return Version{}, false
	}
	if plus := strings.IndexByte(s, '+'); plus >= 0 {
		s = s[:plus]
	}
	var pre string
	if dash := strings.IndexByte(s, '-'); dash >= 0 {
		pre = s[dash+1:]
		s = s[:dash]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return Version{}, false
	}
	maj, err1 := strconv.ParseUint(parts[0], 10, 64)
	min, err2 := strconv.ParseUint(parts[1], 10, 64)
	pat, err3 := strconv.ParseUint(parts[2], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return Version{}, false
	}
	return Version{Major: maj, Minor: min, Patch: pat, Prerelease: pre}, true
}

func (v Version) String() string {
	base := fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
	if v.Prerelease != "" {
		return base + "-" + v.Prerelease
	}
	return base
}

func (v Version) Tag() string {
	return "v" + v.String()
}

// After reports whether v is strictly newer than other. A final release is
// considered newer than a prerelease of the same major.minor.patch.
func (v Version) After(other Version) bool {
	if v.Major != other.Major {
		return v.Major > other.Major
	}
	if v.Minor != other.Minor {
		return v.Minor > other.Minor
	}
	if v.Patch != other.Patch {
		return v.Patch > other.Patch
	}
	if v.Prerelease == other.Prerelease {
		return false
	}
	if v.Prerelease == "" {
		return true
	}
	if other.Prerelease == "" {
		return false
	}
	return v.Prerelease > other.Prerelease
}

// Newer reports whether candidate parses as a strictly newer semver than current.
func Newer(candidate, current string) bool {
	c, ok1 := ParseVersion(candidate)
	cur, ok2 := ParseVersion(current)
	if !ok1 || !ok2 {
		return false
	}
	return c.After(cur)
}

// NormalizeTag converts "0.6.1" or "v0.6.1" into a canonical "v0.6.1" tag.
func NormalizeTag(raw string) (string, error) {
	v, ok := ParseVersion(raw)
	if !ok {
		return "", fmt.Errorf("invalid version %q (expected semver like v0.6.1)", raw)
	}
	return v.Tag(), nil
}

// Target returns the release target name and archive extension for goos/goarch.
func Target(goos, goarch string) (target, ext string, ok bool) {
	switch goos + "/" + goarch {
	case "darwin/arm64":
		return "darwin-arm64", ".tar.gz", true
	case "darwin/amd64":
		return "darwin-amd64", ".tar.gz", true
	case "linux/amd64":
		return "linux-amd64", ".tar.gz", true
	case "linux/arm64":
		return "linux-arm64", ".tar.gz", true
	case "windows/amd64":
		return "windows-amd64", ".zip", true
	default:
		return "", "", false
	}
}

func AssetName(target, ext string) string {
	return "tork-" + target + ext
}

func ChecksumAssetName(asset string) string {
	return asset + ".sha256"
}

func BinaryName(goos string) string {
	if goos == "windows" {
		return "tork.exe"
	}
	return "tork"
}

// CheckedState persists release-check timestamps and refused broken releases
// under <configDir>/update.json.
type CheckedState struct {
	Latest           string `json:"latest,omitempty"`
	CheckedAt        int64  `json:"checked_at,omitempty"`
	FailedAt         int64  `json:"failed_at,omitempty"`
	InstallFailedAt  int64  `json:"install_failed_at,omitempty"`
	Refused          string `json:"refused,omitempty"`
	InstalledVersion string `json:"installed_version,omitempty"`
	InstalledAt      int64  `json:"installed_at,omitempty"`
}

func ReadCheckedState(configDir string) CheckedState {
	if configDir == "" {
		return CheckedState{}
	}
	data, err := os.ReadFile(filepath.Join(configDir, CheckedFile))
	if err != nil {
		return CheckedState{}
	}
	var st CheckedState
	if json.Unmarshal(data, &st) != nil {
		return CheckedState{}
	}
	return st
}

func WriteCheckedState(configDir string, st CheckedState) error {
	if configDir == "" {
		return nil
	}
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeFileAtomic(filepath.Join(configDir, CheckedFile), data, 0o600)
}

// Client fetches release metadata and verified release artifacts.
type Client struct {
	Repo    string
	BaseURL string
	HTTP    *http.Client
}

func NewClient(httpClient *http.Client) *Client {
	return &Client{
		Repo:    DefaultRepo,
		BaseURL: DefaultBaseURL,
		HTTP:    httpClient,
	}
}

func (c *Client) repo() string {
	if strings.TrimSpace(c.Repo) != "" {
		return strings.Trim(strings.TrimSpace(c.Repo), "/")
	}
	return DefaultRepo
}

func (c *Client) baseURL() string {
	if strings.TrimSpace(c.BaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	}
	return DefaultBaseURL
}

func (c *Client) httpClient(timeout time.Duration, followRedirects bool) *http.Client {
	var tr http.RoundTripper
	if c.HTTP != nil && c.HTTP.Transport != nil {
		tr = c.HTTP.Transport
	}
	cl := &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}
	if !followRedirects {
		cl.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	return cl
}

// TagFromRedirectLocation extracts a semver tag from a GitHub release redirect
// Location header like "https://github.com/melqtx/tork/releases/tag/v0.6.1".
func TagFromRedirectLocation(location string) (string, bool) {
	loc := strings.TrimRight(strings.TrimSpace(location), "/")
	idx := strings.LastIndex(loc, "/tag/")
	if idx < 0 {
		return "", false
	}
	raw := loc[idx+len("/tag/"):]
	if q := strings.IndexAny(raw, "?#"); q >= 0 {
		raw = raw[:q]
	}
	v, ok := ParseVersion(raw)
	if !ok {
		return "", false
	}
	return v.Tag(), true
}

// LatestTag discovers the latest published release tag by reading GitHub's
// /releases/latest redirect (avoiding GitHub REST API's 60 req/hr rate limit).
func (c *Client) LatestTag(ctx context.Context) (string, error) {
	latestURL := fmt.Sprintf("%s/%s/releases/latest", c.baseURL(), c.repo())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, latestURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "tork-updater")
	resp, err := c.httpClient(20*time.Second, false).Do(req)
	if err != nil {
		return "", fmt.Errorf("check latest release: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		loc := resp.Header.Get("Location")
		if tag, ok := TagFromRedirectLocation(loc); ok {
			return tag, nil
		}
		return "", fmt.Errorf("unexpected release redirect %q", loc)
	}
	if resp.StatusCode == http.StatusNotFound {
		return "", errors.New("no releases published yet")
	}
	return "", fmt.Errorf("check latest release: HTTP %d", resp.StatusCode)
}

// DownloadAndVerify downloads the platform archive and its .sha256 checksum for
// tag, verifies the digest, and extracts the tork executable into stagingDir.
func (c *Client) DownloadAndVerify(ctx context.Context, tag, goos, goarch, stagingDir string) (string, error) {
	target, ext, ok := Target(goos, goarch)
	if !ok {
		return "", ErrNoReleaseAsset
	}
	asset := AssetName(target, ext)
	checksumAsset := ChecksumAssetName(asset)

	base := fmt.Sprintf("%s/%s/releases/download/%s", c.baseURL(), c.repo(), url.PathEscape(tag))
	checksumBytes, err := c.fetchBytes(ctx, base+"/"+checksumAsset, maxChecksumBytes)
	if err != nil {
		return "", err
	}
	wantHash, err := ParseSHA256File(string(checksumBytes), asset)
	if err != nil {
		return "", fmt.Errorf("parse %s: %w", checksumAsset, err)
	}

	archiveBytes, err := c.fetchBytes(ctx, base+"/"+asset, maxArchiveBytes)
	if err != nil {
		return "", err
	}
	gotSum := sha256.Sum256(archiveBytes)
	gotHash := hex.EncodeToString(gotSum[:])
	if !strings.EqualFold(gotHash, wantHash) {
		return "", fmt.Errorf("%s checksum mismatch (got %s, want %s)", asset, gotHash, wantHash)
	}

	wantBin := BinaryName(goos)
	outPath := filepath.Join(stagingDir, wantBin)
	switch ext {
	case ".tar.gz":
		if err := extractBinaryFromTarGz(archiveBytes, wantBin, outPath); err != nil {
			return "", err
		}
	case ".zip":
		if err := extractBinaryFromZip(archiveBytes, wantBin, outPath); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("unsupported archive format %q", ext)
	}
	if goos != "windows" {
		if err := os.Chmod(outPath, 0o755); err != nil {
			return "", err
		}
	}
	return outPath, nil
}

func (c *Client) fetchBytes(ctx context.Context, rawURL string, maxBytes int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "tork-updater")
	resp, err := c.httpClient(2*time.Minute, true).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrNoReleaseAsset
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: HTTP %d", rawURL, resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("download %s exceeds %d bytes", rawURL, maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("download %s exceeds %d bytes", rawURL, maxBytes)
	}
	return data, nil
}

// ParseSHA256File parses standard sha256sum / shasum output and returns the
// lowercase 64-hex digest for asset (or the sole digest in a single-line file).
func ParseSHA256File(text, asset string) (string, error) {
	var fallback string
	lines := strings.Split(text, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		digest := strings.ToLower(fields[0])
		if len(digest) != 64 {
			continue
		}
		if _, err := hex.DecodeString(digest); err != nil {
			continue
		}
		if len(fields) == 1 {
			if fallback == "" {
				fallback = digest
			}
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		name = filepath.Base(name)
		if name == asset {
			return digest, nil
		}
		if fallback == "" {
			fallback = digest
		}
	}
	if fallback != "" {
		return fallback, nil
	}
	return "", errors.New("no valid SHA-256 digest found")
}

func extractBinaryFromTarGz(archive []byte, wantName, dstPath string) error {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return fmt.Errorf("open gzip: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if filepath.Base(hdr.Name) != wantName {
			continue
		}
		if hdr.Size <= 0 || hdr.Size > maxBinaryBytes {
			return fmt.Errorf("unexpected binary size %d in archive", hdr.Size)
		}
		return writeStreamToFile(dstPath, io.LimitReader(tr, maxBinaryBytes+1), maxBinaryBytes)
	}
	return fmt.Errorf("binary %q not found in archive", wantName)
}

func extractBinaryFromZip(archive []byte, wantName, dstPath string) error {
	zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return fmt.Errorf("open zip: %w", err)
	}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if filepath.Base(f.Name) != wantName {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		err = writeStreamToFile(dstPath, io.LimitReader(rc, maxBinaryBytes+1), maxBinaryBytes)
		_ = rc.Close()
		return err
	}
	return fmt.Errorf("binary %q not found in zip archive", wantName)
}

func writeStreamToFile(dstPath string, r io.Reader, maxBytes int64) error {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, r)
	if err != nil {
		_ = f.Close()
		_ = os.Remove(dstPath)
		return err
	}
	if n > maxBytes {
		_ = f.Close()
		_ = os.Remove(dstPath)
		return fmt.Errorf("extracted binary exceeds %d bytes", maxBytes)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(dstPath)
		return err
	}
	return f.Close()
}

// SmokeTest runs `<binaryPath> --version` to verify the candidate executable
// launches cleanly before replacing the installed binary.
func SmokeTest(ctx context.Context, binaryPath string) (string, error) {
	tCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(tCtx, binaryPath, "--version")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("smoke test failed (%w): %s", err, strings.TrimSpace(string(out)))
	}
	text := strings.TrimSpace(string(out))
	if !strings.HasPrefix(text, "tork ") {
		return "", fmt.Errorf("smoke test returned unexpected version %q", text)
	}
	return text, nil
}

// DetectManagedInstall inspects a resolved executable path and reports whether
// an external package manager owns it.
func DetectManagedInstall(resolvedPath string) *ManagedInstallError {
	clean := filepath.Clean(resolvedPath)
	switch {
	case strings.HasPrefix(clean, "/nix/store/"):
		return &ManagedInstallError{
			Manager: "Nix",
			Path:    clean,
			Hint:    "nix profile upgrade tork  (or `nix run github:melqtx/tork`)",
		}
	case strings.Contains(clean, "/Cellar/tork/"):
		return &ManagedInstallError{
			Manager: "Homebrew",
			Path:    clean,
			Hint:    "brew upgrade tork",
		}
	case clean == "/usr/bin/tork":
		return &ManagedInstallError{
			Manager: "your system package manager",
			Path:    clean,
			Hint:    "upgrade tork via your OS package manager (e.g. yay -S tork)",
		}
	default:
		return nil
	}
}

// BackupPath returns the sibling backup path used for rollback.
func BackupPath(exePath string) string {
	return exePath + ".prev"
}

// BackupState copies <configDir>/state.json to state.before-<ver>.bak before an
// update swaps binaries, leaving existing backups untouched if state is absent.
func BackupState(configDir, fromVersion string) (string, error) {
	if configDir == "" {
		return "", nil
	}
	src := filepath.Join(configDir, "state.json")
	data, err := os.ReadFile(src)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	label := sanitizeVersionLabel(fromVersion)
	dst := filepath.Join(configDir, fmt.Sprintf("state.before-%s.bak", label))
	if err := writeFileAtomic(dst, data, 0o600); err != nil {
		return "", err
	}
	return dst, nil
}

func sanitizeVersionLabel(v string) string {
	v = strings.TrimSpace(strings.TrimPrefix(v, "v"))
	if v == "" {
		return "unknown"
	}
	var b strings.Builder
	for _, r := range v {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

// ReplaceExecutable atomically replaces exePath with stagedPath, saving the
// previous binary to <exePath>.prev for rollback.
func ReplaceExecutable(exePath, stagedPath string) (string, error) {
	resolved, err := filepath.EvalSymlinks(exePath)
	if err != nil {
		resolved = exePath
	}
	if managed := DetectManagedInstall(resolved); managed != nil {
		return "", managed
	}

	dir := filepath.Dir(resolved)
	tmp, err := os.CreateTemp(dir, ".tork-update-*")
	if err != nil {
		return "", fmt.Errorf("stage binary in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	src, err := os.Open(stagedPath)
	if err != nil {
		_ = tmp.Close()
		return "", err
	}
	if _, err := io.Copy(tmp, src); err != nil {
		_ = src.Close()
		_ = tmp.Close()
		return "", err
	}
	_ = src.Close()

	mode := os.FileMode(0o755)
	if fi, statErr := os.Stat(resolved); statErr == nil {
		mode = fi.Mode().Perm() | 0o111
	}
	if runtime.GOOS != "windows" {
		if err := tmp.Chmod(mode); err != nil {
			_ = tmp.Close()
			return "", err
		}
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}

	backupPath := BackupPath(resolved)
	if _, err := os.Stat(resolved); err == nil {
		// Copy existing binary to .prev (or rename on Windows where overwriting
		// a running executable is forbidden).
		if runtime.GOOS == "windows" {
			_ = os.Remove(backupPath)
			if err := os.Rename(resolved, backupPath); err != nil {
				return "", fmt.Errorf("move current binary aside: %w", err)
			}
		} else {
			if err := copyFileAtomic(resolved, backupPath, mode); err != nil {
				return "", fmt.Errorf("backup previous binary: %w", err)
			}
		}
	}

	if err := os.Rename(tmpPath, resolved); err != nil {
		// Best-effort restore on Windows if rename failed after moving resolved.
		if runtime.GOOS == "windows" {
			_ = os.Rename(backupPath, resolved)
		}
		return "", fmt.Errorf("install updated binary: %w", err)
	}
	cleanupTmp = false
	return backupPath, nil
}

// RollbackExecutable restores <exePath>.prev over exePath after verifying it.
func RollbackExecutable(ctx context.Context, exePath string) (string, error) {
	resolved, err := filepath.EvalSymlinks(exePath)
	if err != nil {
		resolved = exePath
	}
	if managed := DetectManagedInstall(resolved); managed != nil {
		return "", managed
	}
	backupPath := BackupPath(resolved)
	if _, err := os.Stat(backupPath); err != nil {
		if os.IsNotExist(err) {
			return "", ErrNoRollback
		}
		return "", err
	}
	verOut, err := SmokeTest(ctx, backupPath)
	if err != nil {
		return "", fmt.Errorf("backup binary failed verification: %w", err)
	}

	dir := filepath.Dir(resolved)
	tmp, err := os.CreateTemp(dir, ".tork-rollback-*")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	src, err := os.Open(backupPath)
	if err != nil {
		_ = tmp.Close()
		return "", err
	}
	if _, err := io.Copy(tmp, src); err != nil {
		_ = src.Close()
		_ = tmp.Close()
		return "", err
	}
	_ = src.Close()
	if runtime.GOOS != "windows" {
		_ = tmp.Chmod(0o755)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}

	if runtime.GOOS == "windows" {
		old := resolved + ".rolled-back"
		_ = os.Remove(old)
		if err := os.Rename(resolved, old); err != nil {
			return "", err
		}
	}
	if err := os.Rename(tmpPath, resolved); err != nil {
		return "", err
	}
	cleanupTmp = false
	return verOut, nil
}

// BuildFromSource compiles tork into stagingDir using `go build` (for a local
// git checkout) or `GOBIN=<stagingDir> go install github.com/<repo>/cmd/tork@<tag>`.
func BuildFromSource(ctx context.Context, repo, tag, localRepoDir, stagingDir string) (string, error) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		return "", errors.New("go toolchain not found in PATH; install Go or wait for a release with prebuilt binaries")
	}
	verLabel := strings.TrimPrefix(strings.TrimSpace(tag), "v")
	if verLabel == "" {
		verLabel = "dev"
	}
	ldflags := fmt.Sprintf("-s -w -X main.version=%s", verLabel)
	outBin := filepath.Join(stagingDir, BinaryName(runtime.GOOS))

	var cmd *exec.Cmd
	if localRepoDir != "" {
		cmd = exec.CommandContext(ctx, goBin, "build", "-ldflags", ldflags, "-o", outBin, "./cmd/tork")
		cmd.Dir = localRepoDir
	} else {
		if strings.TrimSpace(repo) == "" {
			repo = DefaultRepo
		}
		ref := tag
		if ref == "" {
			ref = "latest"
		}
		pkg := fmt.Sprintf("github.com/%s/cmd/tork@%s", strings.Trim(repo, "/"), ref)
		cmd = exec.CommandContext(ctx, goBin, "install", "-ldflags", ldflags, pkg)
	}

	env := append([]string(nil), os.Environ()...)
	if localRepoDir == "" {
		env = setEnv(env, "GOBIN", stagingDir)
	}
	// On macOS, avoid Nix's clang wrapper picking incompatible SDK flags during cgo builds.
	if runtime.GOOS == "darwin" {
		if _, err := os.Stat("/usr/bin/clang"); err == nil {
			env = setEnv(env, "CC", "/usr/bin/clang")
		}
		if _, err := os.Stat("/usr/bin/clang++"); err == nil {
			env = setEnv(env, "CXX", "/usr/bin/clang++")
		}
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("source build failed (%w): %s", err, strings.TrimSpace(string(out)))
	}
	if _, err := os.Stat(outBin); err != nil {
		return "", fmt.Errorf("source build did not produce %s", outBin)
	}
	return outBin, nil
}

func setEnv(env []string, key, val string) []string {
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			env[i] = prefix + val
			return env
		}
	}
	return append(env, prefix+val)
}

func copyFileAtomic(src, dst string, mode os.FileMode) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return writeFileAtomic(dst, data, mode)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tork-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if runtime.GOOS != "windows" {
		if err := tmp.Chmod(mode); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
