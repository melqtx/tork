package updater

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestVersionCompare(t *testing.T) {
	cases := []struct {
		cand, cur string
		want      bool
	}{
		{"v0.7.0", "0.6.1", true},
		{"v0.6.2", "v0.6.1", true},
		{"v0.6.1", "v0.6.1", false},
		{"v0.6.0", "v0.6.1", false},
		{"v0.7.0", "v0.7.0-rc1", true},
		{"v0.7.0-rc1", "v0.7.0", false},
		{"v0.7.0-rc2", "v0.7.0-rc1", true},
		{"dev", "v0.6.1", false},
		{"v0.6.1", "dev", false},
	}
	for _, tc := range cases {
		if got := Newer(tc.cand, tc.cur); got != tc.want {
			t.Errorf("Newer(%q, %q) = %v, want %v", tc.cand, tc.cur, got, tc.want)
		}
	}
}

func TestTagFromRedirectLocation(t *testing.T) {
	tag, ok := TagFromRedirectLocation("https://github.com/melqtx/tork/releases/tag/v0.7.2/")
	if !ok || tag != "v0.7.2" {
		t.Fatalf("got (%q, %v), want (v0.7.2, true)", tag, ok)
	}
	if _, ok := TagFromRedirectLocation("https://github.com/melqtx/tork/releases"); ok {
		t.Fatalf("expected false for non-tag URL")
	}
}

func TestParseSHA256File(t *testing.T) {
	h1 := strings.Repeat("a", 64)
	h2 := strings.Repeat("b", 64)
	content := fmt.Sprintf("%s  tork-linux-amd64.tar.gz\n%s  *tork-darwin-arm64.tar.gz\n", h1, h2)
	got, err := ParseSHA256File(content, "tork-darwin-arm64.tar.gz")
	if err != nil || got != h2 {
		t.Fatalf("got (%q, %v), want (%q, nil)", got, err, h2)
	}
	got2, err := ParseSHA256File(h1+"\n", "tork-darwin-arm64.tar.gz")
	if err != nil || got2 != h1 {
		t.Fatalf("single-line digest: got (%q, %v), want (%q, nil)", got2, err, h1)
	}
}

func makeTarGz(t *testing.T, name string, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name: name,
		Mode: 0o755,
		Size: int64(len(payload)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeZip(t *testing.T, name string, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestLatestTagAndDownloadAndVerify(t *testing.T) {
	payload := []byte("#!/bin/sh\necho 'tork 0.7.0'\n")
	tarball := makeTarGz(t, "tork", payload)
	sum := sha256.Sum256(tarball)
	sumLine := fmt.Sprintf("%s  tork-darwin-arm64.tar.gz\n", hex.EncodeToString(sum[:]))

	zipBytes := makeZip(t, "tork.exe", []byte("MZ-fake-pe"))
	zipSum := sha256.Sum256(zipBytes)
	zipSumLine := fmt.Sprintf("%s  tork-windows-amd64.zip\n", hex.EncodeToString(zipSum[:]))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/melqtx/tork/releases/latest":
			w.Header().Set("Location", "https://github.com/melqtx/tork/releases/tag/v0.7.0")
			w.WriteHeader(http.StatusFound)
		case "/melqtx/tork/releases/download/v0.7.0/tork-darwin-arm64.tar.gz":
			_, _ = w.Write(tarball)
		case "/melqtx/tork/releases/download/v0.7.0/tork-darwin-arm64.tar.gz.sha256":
			_, _ = w.Write([]byte(sumLine))
		case "/melqtx/tork/releases/download/v0.7.0/tork-windows-amd64.zip":
			_, _ = w.Write(zipBytes)
		case "/melqtx/tork/releases/download/v0.7.0/tork-windows-amd64.zip.sha256":
			_, _ = w.Write([]byte(zipSumLine))
		case "/melqtx/tork/releases/download/v0.7.0/tork-linux-arm64.tar.gz.sha256":
			_, _ = w.Write([]byte(strings.Repeat("0", 64) + "  tork-linux-arm64.tar.gz\n"))
		case "/melqtx/tork/releases/download/v0.7.0/tork-linux-arm64.tar.gz":
			_, _ = w.Write(tarball)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cl := &Client{Repo: "melqtx/tork", BaseURL: srv.URL, HTTP: srv.Client()}

	tag, err := cl.LatestTag(context.Background())
	if err != nil || tag != "v0.7.0" {
		t.Fatalf("LatestTag = (%q, %v), want (v0.7.0, nil)", tag, err)
	}

	stage := t.TempDir()
	bin, err := cl.DownloadAndVerify(context.Background(), "v0.7.0", "darwin", "arm64", stage)
	if err != nil {
		t.Fatalf("DownloadAndVerify tar.gz: %v", err)
	}
	got, err := os.ReadFile(bin)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("extracted payload mismatch: %q, err=%v", got, err)
	}

	winStage := t.TempDir()
	winBin, err := cl.DownloadAndVerify(context.Background(), "v0.7.0", "windows", "amd64", winStage)
	if err != nil {
		t.Fatalf("DownloadAndVerify zip: %v", err)
	}
	if filepath.Base(winBin) != "tork.exe" {
		t.Fatalf("expected tork.exe, got %s", winBin)
	}

	// Bad checksum must fail loudly.
	if _, err := cl.DownloadAndVerify(context.Background(), "v0.7.0", "linux", "arm64", t.TempDir()); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch error, got %v", err)
	}

	// Missing asset returns ErrNoReleaseAsset.
	if _, err := cl.DownloadAndVerify(context.Background(), "v0.7.0", "linux", "amd64", t.TempDir()); !errors.Is(err, ErrNoReleaseAsset) {
		t.Fatalf("expected ErrNoReleaseAsset, got %v", err)
	}
}

func TestReplaceSmokeAndRollback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script smoke test is unix-only")
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, "tork")
	v1 := []byte("#!/bin/sh\necho 'tork 0.6.1'\n")
	v2 := []byte("#!/bin/sh\necho 'tork 0.7.0'\n")
	if err := os.WriteFile(exe, v1, 0o755); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(t.TempDir(), "tork")
	if err := os.WriteFile(staged, v2, 0o755); err != nil {
		t.Fatal(err)
	}

	if out, err := SmokeTest(context.Background(), staged); err != nil || out != "tork 0.7.0" {
		t.Fatalf("SmokeTest = (%q, %v)", out, err)
	}
	backup, err := ReplaceExecutable(exe, staged)
	if err != nil {
		t.Fatalf("ReplaceExecutable: %v", err)
	}
	wantBackup := exe + ".prev"
	if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil {
		wantBackup = resolved + ".prev"
	}
	if backup != wantBackup {
		t.Fatalf("unexpected backup path: %s (want %s)", backup, wantBackup)
	}
	if out, err := SmokeTest(context.Background(), exe); err != nil || out != "tork 0.7.0" {
		t.Fatalf("post-replace binary = (%q, %v)", out, err)
	}

	rolled, err := RollbackExecutable(context.Background(), exe)
	if err != nil || rolled != "tork 0.6.1" {
		t.Fatalf("RollbackExecutable = (%q, %v)", rolled, err)
	}
	if out, err := SmokeTest(context.Background(), exe); err != nil || out != "tork 0.6.1" {
		t.Fatalf("post-rollback binary = (%q, %v)", out, err)
	}
}

func TestBackupStateAndCheckedState(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(`{"downloads":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	bak, err := BackupState(dir, "v0.6.1")
	if err != nil {
		t.Fatalf("BackupState: %v", err)
	}
	if filepath.Base(bak) != "state.before-0.6.1.bak" {
		t.Fatalf("unexpected backup filename: %s", bak)
	}
	st := CheckedState{Latest: "v0.7.0", CheckedAt: 12345, Refused: "v0.6.9"}
	if err := WriteCheckedState(dir, st); err != nil {
		t.Fatalf("WriteCheckedState: %v", err)
	}
	got := ReadCheckedState(dir)
	if got != st {
		t.Fatalf("ReadCheckedState = %+v, want %+v", got, st)
	}
}

func TestDetectManagedInstall(t *testing.T) {
	if m := DetectManagedInstall("/opt/homebrew/Cellar/tork/0.6.1/bin/tork"); m == nil || m.Manager != "Homebrew" {
		t.Fatalf("expected Homebrew detection, got %+v", m)
	}
	if m := DetectManagedInstall("/nix/store/abc-tork-0.6.1/bin/tork"); m == nil || m.Manager != "Nix" {
		t.Fatalf("expected Nix detection, got %+v", m)
	}
	if m := DetectManagedInstall("/Users/alice/go/bin/tork"); m != nil {
		t.Fatalf("expected nil for go/bin, got %+v", m)
	}
}
