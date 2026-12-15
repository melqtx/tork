package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/melqtx/tork/internal/config"
	"github.com/melqtx/tork/internal/engine"
	"github.com/melqtx/tork/internal/provider"
	"github.com/melqtx/tork/internal/state"
)

func TestProxyURLFromArgsKeepsCredentialsOutOfCommandLine(t *testing.T) {
	raw, err := proxyURLFromArgs([]string{"socks5://127.0.0.1:1080"})
	if err != nil || raw != "socks5://127.0.0.1:1080" {
		t.Fatalf("generic URL = %q, %v", raw, err)
	}
	_, err = proxyURLFromArgs([]string{"socks5://alice:secret@127.0.0.1:1080"})
	if err == nil || !strings.Contains(err.Error(), "run 'tork proxy set'") {
		t.Fatalf("credentialed argument error = %v", err)
	}
	if strings.Contains(err.Error(), "alice") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("credentialed argument error leaked URL data: %v", err)
	}
}

func TestNormalizeEntryPathsInfersLegacyDirWhenDataExists(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "payload.dat")
	if err := os.WriteFile(path, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	e := state.Entry{Name: "payload.dat"}
	normalizeEntryPaths(&e, dir)
	if e.DownloadDir != dir {
		t.Fatalf("DownloadDir = %q, want %q", e.DownloadDir, dir)
	}
	if e.DataPath != path {
		t.Fatalf("DataPath = %q, want file under default dir", e.DataPath)
	}
	if e.NeedsRelink || e.Paused {
		t.Fatalf("entry should be resumable: %+v", e)
	}
}

func TestNormalizeEntryPathsMarksLegacyMissing(t *testing.T) {
	dir := t.TempDir()
	e := state.Entry{Name: "payload.dat"}
	normalizeEntryPaths(&e, dir)
	if !e.NeedsRelink || !e.Paused {
		t.Fatalf("legacy entry without data should need relink and be paused: %+v", e)
	}
	if e.DownloadDir != "" {
		t.Fatalf("DownloadDir = %q, want empty so it cannot resume into a guessed folder", e.DownloadDir)
	}
	if e.DataPath != filepath.Join(dir, "payload.dat") {
		t.Fatalf("DataPath = %q, want display hint under legacy dir", e.DataPath)
	}
}

func TestEntryDataPresent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "payload.dat")
	if entryDataPresent(state.Entry{DataPath: path}) {
		t.Fatal("missing file reported present")
	}
	if err := os.WriteFile(path, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !entryDataPresent(state.Entry{DataPath: path}) {
		t.Fatal("existing file reported missing")
	}
}

func TestEntryDataPresentAcceptsPartFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "payload.dat")
	if err := os.WriteFile(path+".part", []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !entryDataPresent(state.Entry{DataPath: path}) {
		t.Fatal("part file reported missing")
	}
}

func TestResolveOpenTargetRejectsConflictingInputs(t *testing.T) {
	if _, err := resolveOpenTarget([]string{"one", "two"}, ""); err == nil {
		t.Fatal("accepted multiple positional inputs")
	}
	if _, err := resolveOpenTarget([]string{"0123456789abcdef0123456789abcdef01234567"}, "https://example.test/download?id=1"); err == nil {
		t.Fatal("accepted positional input with --torrent-url")
	}
}

func TestResolveOpenTargetAcceptsExplicitAmbiguousURL(t *testing.T) {
	target, err := resolveOpenTarget(nil, "https://example.test/download?id=1")
	if err != nil {
		t.Fatal(err)
	}
	if target == nil || target.Value != "https://example.test/download?id=1" {
		t.Fatalf("target = %+v", target)
	}
}

type autopilotStubProvider struct {
	results []provider.Result
}

func (autopilotStubProvider) Name() string { return "stub" }

func (p autopilotStubProvider) Search(ctx context.Context, _ string, out chan<- provider.Result) error {
	for _, r := range p.results {
		select {
		case out <- r:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func TestAutopilotDryRunDoesNotLockPieceDB(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DOWNLOAD_DIR", filepath.Join(home, "Downloads"))

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	// Hold the exclusive bolt piece-completion DB lock just like a running
	// background tork session.
	eng, err := engine.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(eng.Close)

	// Confirm the piece DB is genuinely locked against another engine instance.
	if _, lockErr := engine.New(cfg); lockErr == nil || !strings.Contains(lockErr.Error(), "piece database is locked") {
		t.Fatalf("expected second engine.New to report locked piece DB, got: %v", lockErr)
	}

	stub := autopilotStubProvider{
		results: []provider.Result{{
			Title:     "Ubuntu 24.04 LTS ISO",
			Provider:  "stub",
			Category:  "Linux",
			Size:      "2 GiB",
			SizeBytes: 2 << 30,
			Seeders:   150,
			Magnet:    "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Ubuntu",
		}},
	}
	var out bytes.Buffer
	unusedDir := filepath.Join(home, "should-not-be-created")
	err = runAutopilotWith(
		[]string{"--dry-run", "-d", unusedDir, "ubuntu 24.04"},
		func(*config.Config) []provider.Provider { return []provider.Provider{stub} },
		&out,
	)
	if err != nil {
		t.Fatalf("autopilot --dry-run failed while engine held piece DB: %v", err)
	}
	if !strings.Contains(out.String(), "dry run - nothing queued") {
		t.Fatalf("expected dry-run output, got:\n%s", out.String())
	}
	if _, statErr := os.Stat(unusedDir); !os.IsNotExist(statErr) {
		t.Fatalf("dry-run should not create -d directory %q (stat err=%v)", unusedDir, statErr)
	}
}

func TestResumeAllParallelRaceSafetyAndDeterminism(t *testing.T) {
	cfg, err := config.LoadFrom(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Health.Enabled = false
	cfg.SeedAfterComplete = true

	dlDir := filepath.Join(t.TempDir(), "downloads")
	legacyDir := filepath.Join(t.TempDir(), "legacy")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatal(err)
	}

	const completedDirectCount = 12
	var entries []state.Entry

	// 1. Completed direct downloads with verified payloads on disk (will be added
	// concurrently by the worker pool and verified via SHA-256).
	for i := range completedDirectCount {
		name := fmt.Sprintf("file-%02d.bin", i)
		payload := []byte(fmt.Sprintf("payload-content-%02d", i))
		path := filepath.Join(dlDir, name)
		if err := os.WriteFile(path, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, state.Entry{
			Magnet:       fmt.Sprintf("https://example.invalid/%s", name),
			Name:         name,
			DownloadDir:  dlDir,
			DataPath:     path,
			SHA256:       fmt.Sprintf("%x", sha256.Sum256(payload)),
			ExpectedSize: int64(len(payload)),
			AddedAt:      time.Now().UTC(),
			Seed:         state.Bool(false),
		})
	}

	// 2. Legacy entry whose file exists in legacyDir (must be inferred).
	legacyPayload := []byte("legacy-existing-data")
	legacyPath := filepath.Join(legacyDir, "legacy-ok.bin")
	if err := os.WriteFile(legacyPath, legacyPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	legacyOKIdx := len(entries)
	entries = append(entries, state.Entry{
		Magnet:       "https://example.invalid/legacy-ok.bin",
		Name:         "legacy-ok.bin",
		SHA256:       fmt.Sprintf("%x", sha256.Sum256(legacyPayload)),
		ExpectedSize: int64(len(legacyPayload)),
		AddedAt:      time.Now().UTC(),
		Seed:         state.Bool(false),
	})

	// 3. Legacy entry missing from legacyDir (must be marked NeedsRelink + Paused).
	legacyMissingIdx := len(entries)
	entries = append(entries, state.Entry{
		Magnet:  "https://example.invalid/legacy-missing.bin",
		Name:    "legacy-missing.bin",
		AddedAt: time.Now().UTC(),
		Seed:    state.Bool(false),
	})

	// 4. Completed non-seeding entry (must be skipped without adding to engine).
	entries = append(entries, state.Entry{
		Magnet:      "https://example.invalid/done-noseed.bin",
		Name:        "done-noseed.bin",
		DownloadDir: dlDir,
		DataPath:    filepath.Join(dlDir, "done-noseed.bin"),
		Done:        true,
		Seed:        state.Bool(false),
	})

	// 5. Paused entry (must be skipped).
	entries = append(entries, state.Entry{
		Magnet:      "https://example.invalid/paused.bin",
		Name:        "paused.bin",
		DownloadDir: dlDir,
		Paused:      true,
	})

	eng, err := engine.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(eng.Close)

	st := &state.State{Entries: entries}
	resumeAll(eng, st, cfg, legacyDir)

	if st.Entries[legacyOKIdx].DownloadDir != legacyDir || st.Entries[legacyOKIdx].NeedsRelink || st.Entries[legacyOKIdx].Paused {
		t.Fatalf("legacy existing entry not normalized properly: %+v", st.Entries[legacyOKIdx])
	}
	if !st.Entries[legacyMissingIdx].NeedsRelink || !st.Entries[legacyMissingIdx].Paused {
		t.Fatalf("legacy missing entry not marked NeedsRelink+Paused: %+v", st.Entries[legacyMissingIdx])
	}

	wantActive := completedDirectCount + 1 // 12 completed direct + 1 legacy-ok
	snaps := eng.Snapshots()
	if len(snaps) != wantActive {
		t.Fatalf("engine snapshots = %d, want %d", len(snaps), wantActive)
	}
	for _, snap := range snaps {
		if snap.State != engine.StateDone {
			t.Errorf("snapshot %q state = %v, want %v", snap.Name, snap.State, engine.StateDone)
		}
	}
}
