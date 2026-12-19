package tui

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/melqtx/tork/internal/clipboard"
	"github.com/melqtx/tork/internal/config"
	"github.com/melqtx/tork/internal/engine"
	"github.com/melqtx/tork/internal/filemove"
	"github.com/melqtx/tork/internal/state"
)

func init() { filemove.SetSkipOSTrashForTests(true) }

func TestDownloadItemsShowsMissingCompletedData(t *testing.T) {
	cfg := &config.Config{DownloadDir: t.TempDir(), SeedAfterComplete: true}
	st := &state.State{}
	st.Upsert(state.Entry{
		Magnet:      "magnet:?xt=urn:btih:abc",
		Name:        "gone",
		AddedAt:     time.Now().UTC(),
		Done:        true,
		DownloadDir: cfg.DownloadDir,
		DataPath:    filepath.Join(cfg.DownloadDir, "gone"),
	})
	app := &App{cfg: cfg, st: st, downloads: newDownloadsModel()}
	cmd := app.startDownloadPathCheck(true)
	app.onDownloadPaths(cmd().(downloadPathsMsg))

	items := app.downloadItems()
	if len(items) != 1 {
		t.Fatalf("downloadItems returned %d items, want 1", len(items))
	}
	if items[0].State != engine.StateMissing {
		t.Fatalf("state = %s, want missing data", items[0].State)
	}
}

func TestUncheckedCompletedPathDoesNotTouchFilesystemFromViewModel(t *testing.T) {
	st := &state.State{}
	st.Upsert(state.Entry{
		Magnet:   "magnet:?xt=urn:btih:unchecked",
		Name:     "remote payload",
		Done:     true,
		DataPath: "/a/path/not-yet-checked-in-the-background",
	})
	app := &App{st: st, downloads: newDownloadsModel()}

	item := app.downloadItems()[0]
	if item.State != engine.StateDone || !strings.Contains(item.Note, "checking files") {
		t.Fatalf("unchecked item = state %s note %q", item.State, item.Note)
	}
}

func TestDownloadItemsShowsRelinkNeededData(t *testing.T) {
	cfg := &config.Config{DownloadDir: t.TempDir(), SeedAfterComplete: true}
	st := &state.State{}
	st.Upsert(state.Entry{
		Magnet:      "magnet:?xt=urn:btih:def",
		Name:        "legacy",
		AddedAt:     time.Now().UTC(),
		NeedsRelink: true,
	})
	app := &App{cfg: cfg, st: st}

	items := app.downloadItems()
	if len(items) != 1 {
		t.Fatalf("downloadItems returned %d items, want 1", len(items))
	}
	if items[0].State != engine.StateMissing {
		t.Fatalf("state = %s, want missing data", items[0].State)
	}
}

func TestDownloadProjectionIsCachedAndActiveItemsLead(t *testing.T) {
	st := &state.State{Entries: []state.Entry{
		{Magnet: "done", Name: "old", Done: true, Length: 100, BytesCompleted: 100, DataPath: "/done"},
		{Magnet: "active", Name: "new"},
	}}
	a := &App{width: 100, height: 30, st: st, downloads: newDownloadsModel()}
	a.downloads.pathExists["/done"] = true
	a.downloads.snaps = []engine.Snapshot{{
		Magnet: "active", Name: "new", State: engine.StateDownloading,
		Length: 200, BytesCompleted: 50, SpeedBps: 25,
	}}
	a.refreshDownloadItems()

	first := a.downloadItems()
	second := a.downloadItems()
	if len(first) != 2 || &first[0] != &second[0] {
		t.Fatal("download projection was rebuilt instead of reused")
	}
	if first[0].Magnet != "active" {
		t.Fatalf("queue begins with %q, want active transfer", first[0].Magnet)
	}

	a.downloads.win.cursor = 0
	a.downloads.syncSelection(first)
	a.downloads.selectionPinned = true
	a.downloads.snaps[0].State = engine.StateDone
	a.downloads.snaps[0].BytesCompleted = 200
	a.refreshDownloadItems()
	if got := a.downloadItems()[a.downloads.win.cursor].Magnet; got != "active" {
		t.Fatalf("selection moved to %q when active item joined history", got)
	}
}

func TestDownloadMetricsAreWeightedAcrossQueue(t *testing.T) {
	m := summarizeDownloads([]downloadItem{
		{State: engine.StateDownloading, Length: 1000, BytesCompleted: 250, SpeedBps: 100, PeersActive: 2, PeersTotal: 5, Seeders: 1},
		{State: engine.StateDone, Length: 500, BytesCompleted: 500},
		{State: engine.StatePaused, Length: 500, BytesCompleted: 250},
	})
	if m.Total != 3 || m.Active != 1 || m.Done != 1 || m.Paused != 1 {
		t.Fatalf("state metrics = %+v", m)
	}
	if m.Length != 2000 || m.BytesCompleted != 1000 || m.Progress() != 0.5 {
		t.Fatalf("byte metrics = completed %d length %d progress %.2f", m.BytesCompleted, m.Length, m.Progress())
	}
	if m.ETA() != 7500*time.Millisecond {
		t.Fatalf("queue ETA = %s, want 7.5s", m.ETA())
	}
}

func TestDownloadsDashboardShowsTransferFactsAndFits(t *testing.T) {
	a := &App{width: 100, height: 32, screen: screenDownloads, downloads: newDownloadsModel()}
	a.downloads.snaps = []engine.Snapshot{{
		Magnet: "magnet:?xt=urn:btih:active", Name: "A very useful Linux image",
		State: engine.StateDownloading, Length: 4 << 30, BytesCompleted: 1 << 30,
		SpeedBps: 12 << 20, ETA: 4 * time.Minute, PeersActive: 8, PeersTotal: 21, Seeders: 5,
		DownloadDir: "/downloads", DataPath: "/downloads/linux.iso",
		Metadata: engine.MetadataStatus{Trackers: 7, Source: engine.MetadataPeers, DHTEnabled: true},
	}}
	a.refreshDownloadItems()
	view := a.viewDownloads()
	for _, want := range []string{
		"queue", "1 total", "1 active", "25.0%", "12.0 MiB/s", "ETA 4m",
		"selected", "save", "/downloads/linux.iso", "info", "torrent",
		"peers 8/21", "5 seeders", "7 trackers", "DHT on", "actions",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("dashboard omits %q", want)
		}
	}
	if !strings.Contains(view, "╭") || !strings.Contains(view, "╰") {
		t.Error("selected download is not presented as a detail card")
	}
	assertRenderFits(t, view, a.width)

	a.width, a.height = 32, 14
	assertRenderFits(t, a.viewDownloads(), a.width)
}

func TestDeleteDownloadDataRefusesUnsafePath(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "payload")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := deleteDownloadData(downloadItem{DownloadDir: dir, DataPath: outside})
	if err == nil || !strings.Contains(err.Error(), "unsafe") {
		t.Fatalf("deleteDownloadData err = %v, want unsafe refusal", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("unsafe path was removed: %v", err)
	}
}

func TestMovePayloadMovesPartFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	oldPath := filepath.Join(dir, "image.iso")
	newPath := filepath.Join(dir, "moved", "image.iso")
	if err := os.MkdirAll(filepath.Dir(newPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldPath+".part", []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldPath+".part.meta", []byte("manifest"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := movePayload(oldPath, newPath); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(oldPath + ".part"); !os.IsNotExist(err) {
		t.Fatalf("old part still exists: %v", err)
	}
	got, err := os.ReadFile(newPath + ".part")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "partial" {
		t.Fatalf("moved part = %q", got)
	}
	got, err = os.ReadFile(newPath + ".part.meta")
	if err != nil || string(got) != "manifest" {
		t.Fatalf("moved manifest = %q, %v", got, err)
	}
}

func TestMovePayloadRefusesDanglingDestination(t *testing.T) {
	dir := t.TempDir()
	oldPath, newPath := filepath.Join(dir, "old"), filepath.Join(dir, "new")
	if err := os.WriteFile(oldPath, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "missing"), newPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := movePayload(oldPath, newPath); err == nil {
		t.Fatal("overwrote a dangling destination symlink")
	}
	if data, err := os.ReadFile(oldPath); err != nil || string(data) != "keep me" {
		t.Fatalf("failed move changed the source: %v", err)
	}
}

func TestMoveDownloadRefusesTheDownloadRoot(t *testing.T) {
	dir := t.TempDir()
	a := &App{cfg: &config.Config{DownloadDir: dir}, st: &state.State{}}
	err := a.moveDownload(downloadItem{DownloadDir: dir, DataPath: dir}, t.TempDir())
	if err == nil {
		t.Fatal("accepted the entire download folder as a payload")
	}
}

func TestDeleteDownloadDataRemovesDirectSidecars(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "image.iso")
	for _, suffix := range []string{"", ".part", ".part.meta"} {
		if err := os.WriteFile(path+suffix, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := deleteDownloadData(downloadItem{DownloadDir: dir, DataPath: path}); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", ".part", ".part.meta"} {
		if _, err := os.Stat(path + suffix); !os.IsNotExist(err) {
			t.Fatalf("%s remained: %v", path+suffix, err)
		}
	}
}

func TestClipboardSequenceCopiesFullText(t *testing.T) {
	t.Setenv("TMUX", "")
	t.Setenv("STY", "")

	got := clipboard.Sequence("/home/cat/Downloads/image.iso").String()
	want := "\x1b]52;c;L2hvbWUvY2F0L0Rvd25sb2Fkcy9pbWFnZS5pc28=\x07"
	if got != want {
		t.Fatalf("clipboard sequence = %q, want %q", got, want)
	}
}

func TestOverlayBottomRightKeepsLeftContent(t *testing.T) {
	base := strings.Join([]string{"aa", "bb", "cc", "dd", "ee"}, "\n")
	got := strings.Split(overlayBottomRight(base, "XX\nYY", 8), "\n")

	if len(got) != 5 {
		t.Fatalf("line count = %d, want 5", len(got))
	}
	if got[0] != "aa" || got[1] != "bb" || got[2] != "cc" {
		t.Fatalf("untouched lines changed: %q", got)
	}
	if !strings.HasPrefix(got[3], "dd") || !strings.HasSuffix(got[3], "XX") {
		t.Fatalf("toast row 1 = %q, want left content kept and XX right-aligned", got[3])
	}
	if !strings.HasPrefix(got[4], "ee") || !strings.HasSuffix(got[4], "YY") {
		t.Fatalf("toast row 2 = %q, want left content kept and YY right-aligned", got[4])
	}
}

func TestVerificationGuardsDoNotPersistRefusedPauseOrSeed(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DOWNLOAD_DIR", filepath.Join(t.TempDir(), "Downloads"))
	cfg, err := config.LoadFrom(filepath.Join(t.TempDir(), ".tork"))
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	magnet := "magnet:?xt=urn:btih:" + strings.Repeat("c", 40)
	h, err := eng.Add(magnet, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	verifyErr := make(chan error, 1)
	go func() {
		_, err := eng.Verify(ctx, h)
		verifyErr <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if snap, ok := eng.Snapshot(h); ok && snap.State == engine.StateVerifying {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("verification did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}

	st := &state.State{}
	st.Upsert(state.Entry{Magnet: magnet, Seed: state.Bool(false)})
	app := &App{cfg: cfg, eng: eng, st: st}
	stale := downloadItem{Hash: h, Magnet: magnet, State: engine.StateDone, Live: true}
	app.togglePause(stale)
	if st.Entries[0].Paused || !strings.Contains(app.errText, "verification") {
		t.Fatalf("pause guard persisted=%v err=%q", st.Entries[0].Paused, app.errText)
	}
	app.toggleSeed(stale)
	if *st.Entries[0].Seed || !strings.Contains(app.errText, "verification") {
		t.Fatalf("seed guard persisted=%v err=%q", *st.Entries[0].Seed, app.errText)
	}
	cancel()
	<-verifyErr
}

func TestVerifyPersistedDirectUsesActivatedHashAndShowsResult(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DOWNLOAD_DIR", filepath.Join(t.TempDir(), "Downloads"))
	cfg, err := config.LoadFrom(filepath.Join(t.TempDir(), ".tork"))
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	payload := []byte("persisted ISO")
	if err := os.MkdirAll(cfg.DownloadDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.DownloadDir, "image.iso")
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	url := "https://example.invalid/image.iso"
	st := &state.State{}
	st.Upsert(state.Entry{Magnet: url, Name: "image.iso", SHA256: fmt.Sprintf("%x", sha256.Sum256(payload)), Done: true, DownloadDir: cfg.DownloadDir, DataPath: path})
	app := New(cfg, eng, nil, st, nil)
	it := app.itemFromEntry(&st.Entries[0], 0)
	cmd := app.verifyDownload(it)
	if cmd == nil {
		t.Fatal("verify command is nil")
	}
	msg := cmd()
	batch, ok := msg.(tea.BatchMsg)
	if !ok {
		t.Fatalf("verify command message = %T, want tea.BatchMsg", msg)
	}
	var done verifyDoneMsg
	found := false
	for _, child := range batch {
		if msg := child(); msg != nil {
			if verifyMsg, ok := msg.(verifyDoneMsg); ok {
				done, found = verifyMsg, true
			}
		}
	}
	if !found || done.err != nil || done.hash == (metainfo.Hash{}) {
		t.Fatalf("verify result found=%v msg=%+v", found, done)
	}
	app.onVerifyDone(done)
	if app.toast.text != "verified - all data is valid" || app.toast.tone != toastOK {
		t.Fatalf("verify toast=%q tone=%v", app.toast.text, app.toast.tone)
	}
}

func TestApplyVerifyResultClearsCompletionState(t *testing.T) {
	now := time.Now()
	entry := state.Entry{Done: true, Paused: true, BytesCompleted: 42, CompletedAt: &now}
	if !applyVerifyResultToEntry(&entry, engine.VerifyResult{NeedsRepair: true, BadPieces: 1}) {
		t.Fatal("torrent repair did not report a state change")
	}
	if entry.Done || entry.CompletedAt != nil || entry.Paused || entry.BytesCompleted != 42 {
		t.Fatalf("torrent repair entry = %+v", entry)
	}
	entry.Done, entry.BytesCompleted, entry.CompletedAt = true, 42, &now
	if !applyVerifyResultToEntry(&entry, engine.VerifyResult{NeedsRepair: true, ChecksumMismatch: true}) {
		t.Fatal("direct mismatch did not report a state change")
	}
	if entry.Done || entry.CompletedAt != nil || !entry.Paused || entry.BytesCompleted != 0 {
		t.Fatalf("direct mismatch entry = %+v", entry)
	}
}

func TestMovePayloadWithoutSourceRefusesExistingDestination(t *testing.T) {
	old, target := filepath.Join(t.TempDir(), "payload"), filepath.Join(t.TempDir(), "payload")
	if err := os.WriteFile(target, []byte("unrelated file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := movePayload(old, target); err == nil || err == errNoMovePayload {
		t.Fatalf("missing source bypassed collision protection: %v", err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "unrelated file" {
		t.Fatalf("destination was changed: %v", err)
	}
}
