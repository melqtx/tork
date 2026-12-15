package tui

import (
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/melqtx/tork/internal/aggregator"
	"github.com/melqtx/tork/internal/config"
	"github.com/melqtx/tork/internal/engine"
	"github.com/melqtx/tork/internal/provider"
	"github.com/melqtx/tork/internal/rank"
	"github.com/melqtx/tork/internal/state"
)

type captureQueryProvider struct {
	mu      sync.Mutex
	queries []string
}

func (p *captureQueryProvider) Name() string { return "capture" }
func (p *captureQueryProvider) Search(_ context.Context, query string, _ chan<- provider.Result) error {
	p.mu.Lock()
	p.queries = append(p.queries, query)
	p.mu.Unlock()
	return nil
}

func TestStartSearchExtractsInlineOperatorsAndSeedsFilter(t *testing.T) {
	cp := &captureQueryProvider{}
	cfg := config.Default(t.TempDir())
	agg := aggregator.New([]provider.Provider{cp}, time.Second, 0)
	a := New(cfg, nil, agg, &state.State{}, nil)

	cmd := a.startSearch("dune 2024 res:1080p seeders:>20 -cam")
	if cmd == nil {
		t.Fatal("startSearch returned nil cmd")
	}
	// Drain channels so Search goroutine finishes cleanly before checking captured query.
	for range a.results.resultCh {
	}
	for range a.results.statusCh {
	}
	cp.mu.Lock()
	gotQueries := append([]string(nil), cp.queries...)
	cp.mu.Unlock()
	if len(gotQueries) != 1 || gotQueries[0] != "dune 2024" {
		t.Fatalf("upstream queries = %v, want [\"dune 2024\"]", gotQueries)
	}
	if a.results.query != "dune 2024 res:1080p seeders:>20 -cam" {
		t.Fatalf("display query = %q", a.results.query)
	}
	if !strings.Contains(a.results.filterIn.Value(), "res:1080p") {
		t.Fatalf("filterIn = %q, want seeded structured filter", a.results.filterIn.Value())
	}

	a.results.insertRow(provider.Result{Title: "Dune.2024.1080p.BluRay.x265", Seeders: 80, Magnet: provider.BuildMagnet(rowHash, "good", nil)})
	a.results.insertRow(provider.Result{Title: "Dune.2024.720p.BluRay.x265", Seeders: 80, Magnet: provider.BuildMagnet(otherHash, "wrongres", nil)})
	a.results.insertRow(provider.Result{Title: "Dune.2024.1080p.CAM", Seeders: 80, Magnet: provider.BuildMagnet(strings.Repeat("a", 40), "cam", nil)})
	a.results.refreshFilter()
	if len(a.results.visible) != 1 || !strings.Contains(a.results.rows[a.results.visible[0]].res.Title, "BluRay") {
		t.Fatalf("visible = %d, want only the 1080p BluRay release", len(a.results.visible))
	}
}

func TestTrackerScrapeMsgUpdatesSeedersAndResorts(t *testing.T) {
	cfg := config.Default(t.TempDir())
	a := New(cfg, nil, aggregator.New(nil, time.Second, 0), &state.State{}, nil)
	a.results.searchID = 5
	a.results.query = "Dune 2024"
	a.results.insertRow(provider.Result{Title: "Dune 2024 1080p WEB-DL", Provider: "a", Seeders: 100, Magnet: provider.BuildMagnet(rowHash, "a", nil)})
	a.results.insertRow(provider.Result{Title: "Dune 2024 1080p WEB-DL", Provider: "b", Seeders: 2, Magnet: provider.BuildMagnet(otherHash, "b", nil)})
	a.results.refreshFilter()
	if a.results.rows[0].hash != rowHash {
		t.Fatalf("initial top = %s, want %s", a.results.rows[0].hash, rowHash)
	}

	var h20 [20]byte
	if _, err := hex.Decode(h20[:], []byte(otherHash)); err != nil {
		t.Fatal(err)
	}
	// Stale searchID must be ignored.
	a.Update(trackerScrapeMsg{searchID: 4, results: map[[20]byte]provider.ScrapeResult{h20: {Seeders: 9999}}})
	if a.results.rows[0].hash != rowHash {
		t.Fatal("stale trackerScrapeMsg mutated results")
	}

	a.Update(trackerScrapeMsg{searchID: 5, results: map[[20]byte]provider.ScrapeResult{h20: {Seeders: 5000, Leechers: 400}}})
	if a.results.rows[0].hash != otherHash || a.results.rows[0].res.Seeders != 5000 {
		t.Fatalf("top row after scrape = %s (S=%d), want %s (S=5000)", a.results.rows[0].hash, a.results.rows[0].res.Seeders, otherHash)
	}
}

func TestTickIntervalsForDetachedSeedingAndReadyPreview(t *testing.T) {
	cfg := config.Default(t.TempDir())
	a := New(cfg, nil, aggregator.New(nil, time.Second, 0), &state.State{}, nil)
	a.screen = screenPreview
	a.preview.ready = true
	if a.tickShouldContinue() {
		t.Fatal("ready preview with no active downloads kept ticking")
	}
	a.preview.ready = false
	if !a.tickShouldContinue() || a.tickInterval() != 500*time.Millisecond {
		t.Fatalf("waiting preview should tick at 500ms, got continue=%v interval=%v", a.tickShouldContinue(), a.tickInterval())
	}

	a.screen = screenDownloads
	a.downloads.snaps = []engine.Snapshot{{State: engine.StateSeeding}}
	if got := a.tickInterval(); got != 5*time.Second {
		t.Fatalf("seeding-only tickInterval = %v, want 5s", got)
	}
	a.downloads.snaps = append(a.downloads.snaps, engine.Snapshot{State: engine.StateDownloading})
	if got := a.tickInterval(); got != 500*time.Millisecond {
		t.Fatalf("active download tickInterval = %v, want 500ms", got)
	}

	a.SetAttached(false)
	if got := a.tickInterval(); got != 10*time.Second {
		t.Fatalf("detached tickInterval = %v, want 10s", got)
	}
	a.SetAttached(true)
	if got := a.tickInterval(); got != 500*time.Millisecond {
		t.Fatalf("reattached tickInterval = %v, want 500ms", got)
	}
}

func TestAsyncSaverFlushesOnCheckpointAndShutdown(t *testing.T) {
	cfg := config.Default(t.TempDir())
	eng, err := engine.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	st := &state.State{}
	a := New(cfg, eng, nil, st, nil)
	a.saver = state.NewAsyncSaver(cfg.StatePath(), 50*time.Millisecond)
	defer a.shutdown()

	st.Upsert(state.Entry{Magnet: "magnet:?xt=urn:btih:" + rowHash, Name: "AsyncTest", Paused: true})
	a.saveStateAsync()
	if err := a.CheckpointSession(); err != nil {
		t.Fatal(err)
	}
	loaded, err := state.Load(cfg.StatePath())
	if err != nil || len(loaded.Entries) != 1 || loaded.Entries[0].Name != "AsyncTest" {
		t.Fatalf("CheckpointSession did not flush async state: %+v, err=%v", loaded, err)
	}
}

func TestFileTreeCachedCheckCountsPropagate(t *testing.T) {
	files := []engine.FileInfo{
		{Index: 0, Path: "Movie/video.mkv", Length: 2 << 30},
		{Index: 1, Path: "Movie/subs/en.srt", Length: 60 << 10},
		{Index: 2, Path: "Movie/subs/es.srt", Length: 60 << 10},
		{Index: 3, Path: "Movie/sample.mkv", Length: 20 << 20},
	}
	p := previewModel{
		files:    files,
		excluded: map[int]bool{3: true},
		ready:    true,
	}
	p.tree = buildPreviewTree(files, p.excluded)
	p.rebuildRows()
	p.rebuildStats()

	rootDir := p.tree.children[0] // Movie/
	if !rootDir.countsValid || rootDir.cachedCheckState() != checkAll {
		t.Fatalf("Movie dir state = %v (valid=%v), want checkAll", rootDir.cachedCheckState(), rootDir.countsValid)
	}
	// Toggle one subtitle file off -> Movie/ and subs/ become mixed.
	var enNode *fileNode
	for _, row := range p.rows {
		if row.name == "en.srt" {
			enNode = row
			break
		}
	}
	if enNode == nil {
		t.Fatal("en.srt node not found")
	}
	p.toggleNode(enNode)
	if rootDir.cachedCheckState() != checkMixed {
		t.Fatalf("Movie dir after excluding en.srt = %v, want checkMixed", rootDir.cachedCheckState())
	}
	// Toggle Movie/ dir -> excludes all files under Movie/.
	p.toggleNode(rootDir)
	if rootDir.cachedCheckState() != checkNone {
		t.Fatalf("Movie dir after toggle = %v, want checkNone", rootDir.cachedCheckState())
	}
	// Toggle Movie/ dir again -> includes all files under Movie/.
	p.toggleNode(rootDir)
	if rootDir.cachedCheckState() != checkAll {
		t.Fatalf("Movie dir after second toggle = %v, want checkAll", rootDir.cachedCheckState())
	}
}

func TestRenderTitleBatchesFuzzyMatches(t *testing.T) {
	r := newResultsModel(rank.DefaultWeights())
	r.insertRow(provider.Result{Title: "Dune.Part.Two.2024.1080p.WEB-DL", Magnet: provider.BuildMagnet(rowHash, "d", nil)})
	r.filterIn.SetValue("dune web")
	r.refreshFilter()
	rendered := r.renderTitle(0, 40)
	plain := ansi.Strip(rendered)
	if len(plain) != 40 || !strings.HasPrefix(plain, "Dune.Part.Two.2024.1080p.WEB-DL") {
		t.Fatalf("rendered plain = %q (len=%d)", plain, len(plain))
	}
}

func TestSessionStatusUsesEngineCounts(t *testing.T) {
	cfg := config.Default(t.TempDir())
	eng, err := engine.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	a := New(cfg, eng, nil, &state.State{}, nil)
	if got := a.SessionStatus(); got != "0 active · 0 seeding" {
		t.Fatalf("SessionStatus = %q, want 0 active · 0 seeding", got)
	}
	if _, err := eng.Add("magnet:?xt=urn:btih:"+rowHash, nil); err != nil {
		t.Fatal(err)
	}
	if got := a.SessionStatus(); got != "1 active · 0 seeding" {
		t.Fatalf("SessionStatus after add = %q, want 1 active · 0 seeding", got)
	}
}

func TestOffloadedDeleteDataRemovesFileAsynchronously(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default(t.TempDir())
	cfg.DownloadDir = dir
	payload := filepath.Join(dir, "sample.iso")
	if err := os.WriteFile(payload, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	st := &state.State{}
	st.Upsert(state.Entry{Magnet: "magnet:?xt=urn:btih:" + rowHash, Name: "sample.iso", Done: true, DownloadDir: dir, DataPath: payload})
	a := New(cfg, nil, nil, st, nil)
	a.downloads.confirmRemove = &removeConfirm{item: a.downloadItems()[0], deleteData: true}
	_, cmd := a.updateRemoveConfirm(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	if len(st.Entries) != 0 {
		t.Fatal("state entry was not removed synchronously")
	}
	if cmd == nil {
		t.Fatal("expected async delete command")
	}
	msg := cmd()
	switch m := msg.(type) {
	case tea.BatchMsg:
		for _, sub := range m {
			if sub != nil {
				if done, ok := sub().(deleteDataDoneMsg); ok && done.err != nil {
					t.Fatal(done.err)
				}
			}
		}
	case deleteDataDoneMsg:
		if m.err != nil {
			t.Fatal(m.err)
		}
	}
	if _, err := os.Stat(payload); !os.IsNotExist(err) {
		t.Fatalf("payload still exists after async delete: %v", err)
	}
}

func TestPreviewMetaReadyMsgWakesPreviewImmediately(t *testing.T) {
	cfg := config.Default(t.TempDir())
	eng, err := engine.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	a := New(cfg, eng, nil, &state.State{}, nil)
	var h metainfo.Hash
	h[0] = 0x42
	a.screen = screenPreview
	a.preview = newPreviewModel(h, "magnet:?xt=urn:btih:"+h.HexString(), "test", screenSearch, true)
	ctx, cancel := context.WithCancel(context.Background())
	a.preview.metaCtx = ctx
	a.preview.metaCancel = cancel
	defer a.preview.stopMetaWatch()

	// Unrelated hash should re-arm the wait without panicking.
	var other metainfo.Hash
	other[0] = 0x99
	_, cmd := a.Update(metaReadyMsg{hash: other})
	if cmd == nil {
		t.Fatal("metaReadyMsg for unrelated hash did not re-arm waitForMetaReady")
	}
}
