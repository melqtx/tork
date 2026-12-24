package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/generics"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"github.com/melqtx/tork/internal/config"
)

func TestCachedPieceCompletionBitsetRangeAndMigration(t *testing.T) {
	dir := t.TempDir()
	// Seed a legacy BoltDB entry before wrapping with CachedPieceCompletion.
	legacy, err := storage.NewBoltPieceCompletion(dir)
	if err != nil {
		t.Fatal(err)
	}
	var ih metainfo.Hash
	_ = ih.FromHexString("0123456789abcdef0123456789abcdef01234567")
	if err := legacy.Set(metainfo.PieceKey{InfoHash: ih, Index: 3}, generics.Some(true)); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Set(metainfo.PieceKey{InfoHash: ih, Index: 4}, generics.Some(false)); err != nil {
		t.Fatal(err)
	}

	pc := NewCachedPieceCompletion(dir, legacy, true)
	if pc.Persistent() {
		t.Fatal("CachedPieceCompletion.Persistent() must return false to prevent per-piece msync storms")
	}

	// Lazy migration from BoltDB.
	cn, err := pc.Get(metainfo.PieceKey{InfoHash: ih, Index: 3})
	if err != nil || !cn.Ok || !cn.Complete {
		t.Fatalf("migrated Get(3) = %+v, %v; want Ok=true, Complete=true", cn, err)
	}
	cn, err = pc.Get(metainfo.PieceKey{InfoHash: ih, Index: 4})
	if err != nil || !cn.Ok || cn.Complete {
		t.Fatalf("migrated Get(4) = %+v, %v; want Ok=true, Complete=false", cn, err)
	}

	// Set new pieces and verify GetRange.
	for _, idx := range []int{0, 1, 2, 10, 15} {
		if err := pc.Set(metainfo.PieceKey{InfoHash: ih, Index: idx}, generics.Some(true)); err != nil {
			t.Fatal(err)
		}
	}
	var rangeGot []storage.Completion
	for c := range pc.GetRange(ih, 0, 16) {
		rangeGot = append(rangeGot, c)
	}
	if len(rangeGot) != 16 {
		t.Fatalf("GetRange len = %d, want 16", len(rangeGot))
	}
	for _, idx := range []int{0, 1, 2, 3, 10, 15} {
		if !rangeGot[idx].Ok || !rangeGot[idx].Complete {
			t.Fatalf("GetRange[%d] = %+v, want complete", idx, rangeGot[idx])
		}
	}
	if rangeGot[5].Ok {
		t.Fatalf("GetRange[5] = %+v, want unknown", rangeGot[5])
	}

	if err := pc.Close(); err != nil {
		t.Fatal(err)
	}

	// Re-open without BoltDB fallback: bitset file must persist everything.
	pc2 := NewCachedPieceCompletion(dir, nil, false)
	defer pc2.Close()
	for _, idx := range []int{0, 1, 2, 3, 10, 15} {
		c, err := pc2.Get(metainfo.PieceKey{InfoHash: ih, Index: idx})
		if err != nil || !c.Ok || !c.Complete {
			t.Fatalf("reloaded Get(%d) = %+v, %v; want complete", idx, c, err)
		}
	}
	c4, err := pc2.Get(metainfo.PieceKey{InfoHash: ih, Index: 4})
	if err != nil || !c4.Ok || c4.Complete {
		t.Fatalf("reloaded Get(4) = %+v, %v; want Ok=true, Complete=false", c4, err)
	}
}

func TestDHTStateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	id1, has1, nodes1 := loadDHTState(dir)
	if !has1 || len(nodes1) != 0 {
		t.Fatalf("initial loadDHTState = has=%v nodes=%v", has1, nodes1)
	}
	// Persist state manually and reload.
	st := persistedDHTState{
		NodeID: fmt.Sprintf("%x", id1),
		Nodes:  []string{"1.2.3.4:6881", "[2001:db8::1]:6881", "bad-addr"},
	}
	if err := os.WriteFile(dhtStatePath(dir), []byte(`{"node_id":"`+st.NodeID+`","nodes":["1.2.3.4:6881","[2001:db8::1]:6881","bad-addr"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	id2, has2, nodes2 := loadDHTState(dir)
	if !has2 || id2 != id1 || len(nodes2) != 3 {
		t.Fatalf("reloaded DHT state = has=%v idMatch=%v nodes=%v", has2, id2 == id1, nodes2)
	}
	v4 := savedDHTAddrs(nodes2, "udp4")
	v6 := savedDHTAddrs(nodes2, "udp6")
	if len(v4) != 1 || len(v6) != 1 {
		t.Fatalf("savedDHTAddrs v4=%d v6=%d, want 1 each", len(v4), len(v6))
	}
}

func TestMetaCacheRacePrefetchAndNotify(t *testing.T) {
	infoBytes, err := bencode.Marshal(metainfo.Info{
		Name: "fast.iso", PieceLength: 16 << 10, Length: 16 << 10, Pieces: make([]byte, 20),
	})
	if err != nil {
		t.Fatal(err)
	}
	mi := metainfo.MetaInfo{InfoBytes: infoBytes}
	var rawBuf bytes.Buffer
	if err := mi.Write(&rawBuf); err != nil {
		t.Fatal(err)
	}
	wantHash := mi.HashInfoBytes()

	// Wrong-hash cache server (must be rejected!).
	wrongInfoBytes, _ := bencode.Marshal(metainfo.Info{
		Name: "wrong.iso", PieceLength: 16 << 10, Length: 16 << 10, Pieces: make([]byte, 20),
	})
	var wrongBuf bytes.Buffer
	wrongMI := metainfo.MetaInfo{InfoBytes: wrongInfoBytes}
	_ = wrongMI.Write(&wrongBuf)

	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(wrongBuf.Bytes())
	}))
	defer badSrv.Close()

	goodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(rawBuf.Bytes())
	}))
	defer goodSrv.Close()

	orig := torrentCacheURLTemplates
	torrentCacheURLTemplates = []string{
		badSrv.URL + "/torrent/%s.torrent",
		goodSrv.URL + "/torrent/%s.torrent",
	}
	defer func() { torrentCacheURLTemplates = orig }()

	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DOWNLOAD_DIR", filepath.Join(t.TempDir(), "Downloads"))
	cfg, err := config.LoadFrom(filepath.Join(t.TempDir(), ".tork"))
	if err != nil {
		t.Fatal(err)
	}
	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	magnet := "magnet:?xt=urn:btih:" + wantHash.HexString()

	// 1. Test AddForPreview racing HTTP caches + MetaReadyNotify.
	h, owned, err := eng.AddForPreview(magnet)
	if err != nil || !owned || h != wantHash {
		t.Fatalf("AddForPreview = %s, %v, %v", h.HexString(), owned, err)
	}
	select {
	case got := <-eng.MetaReadyNotify():
		if got != wantHash {
			t.Fatalf("MetaReadyNotify got %s, want %s", got.HexString(), wantHash.HexString())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for MetaReadyNotify from HTTP torrent cache race")
	}
	files, ready := eng.Files(h)
	if !ready || len(files) != 1 || files[0].Path != "fast.iso" {
		t.Fatalf("Files after cache race = %+v, ready=%v", files, ready)
	}

	// 2. Test PrefetchMetadata on a fresh cache.
	eng.metainfo.Discard(wantHash)
	eng.PrefetchMetadata(context.Background(), magnet)
	if _, ok := eng.metainfo.Load(wantHash); !ok {
		t.Fatal("PrefetchMetadata did not populate metacache")
	}
}

func TestSetPreviewDownloadDirKeepsTorrentHandleWithoutDroppingPeers(t *testing.T) {
	cfg := strictProxyConfig(t, "127.0.0.1:1")
	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	h, _, err := eng.AddForPreview("magnet:?xt=urn:btih:" + strings.Repeat("c", 40))
	if err != nil {
		t.Fatal(err)
	}
	eng.mu.RLock()
	origT := eng.items[h].t
	eng.mu.RUnlock()

	newDir := t.TempDir()
	if err := eng.SetPreviewDownloadDir(h, newDir); err != nil {
		t.Fatal(err)
	}
	eng.mu.RLock()
	afterT := eng.items[h].t
	gotDir := eng.items[h].downloadDir
	eng.mu.RUnlock()
	if afterT != origT {
		t.Fatal("SetPreviewDownloadDir dropped and recreated the torrent handle while previewing")
	}
	if gotDir != newDir {
		t.Fatalf("downloadDir = %q, want %q", gotDir, newDir)
	}
}

func TestDirectWorkStealingTransientRetryAndUnverifiedSkipHash(t *testing.T) {
	// Verify scheduler steals second half of an active lease when pending is empty.
	sched := newDirectRangeScheduler(1000, nil)
	l1, ok := sched.claimLease(100) // [500, 999], pending [0, 499]
	if !ok {
		t.Fatal("failed to claim lease 1")
	}
	if _, ok := sched.claimLease(100); !ok { // [250, 499], pending [0, 249]
		t.Fatal("failed to claim lease 2")
	}
	if _, ok := sched.claimLease(100); !ok { // [125, 249], pending [0, 124]
		t.Fatal("failed to claim lease 3")
	}
	if _, ok := sched.claimLease(100); !ok { // [0, 124], pending empty!
		t.Fatal("failed to claim lease 4")
	}
	// Pending is now empty; claiming lease 5 must steal the upper half of l1 [500, 999].
	l5, ok := sched.claimLease(100)
	if !ok {
		t.Fatal("expected work-stealing from in-flight lease")
	}
	l1.mu.Lock()
	l1End := l1.end
	l1Stolen := l1.stolen
	l1.mu.Unlock()
	l5.mu.Lock()
	l5Start, l5End := l5.start, l5.end
	l5.mu.Unlock()
	if !l1Stolen || l1End != 749 || l5Start != 750 || l5End != 999 {
		t.Fatalf("work stealing = l1End=%d stolen=%v, l5=[%d,%d]; want l1End=749 stolen=true l5=[750,999]", l1End, l1Stolen, l5Start, l5End)
	}

	// Verify per-worker retry recovers from transient 503 errors on range workers
	// and unverified downloads skip hashing while still succeeding.
	payload := make([]byte, 512<<10)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	var rangeReqCount atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		var start, end int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
			w.Write(payload)
			return
		}
		if r.Header.Get("Range") != "bytes=0-0" && rangeReqCount.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[start : end+1])
	}))
	defer ts.Close()

	eng := newDirectTestEngine(t)
	eng.directMinChunkSize = 64 << 10
	eng.directMaxConnections = 4
	h, err := eng.AddDirect(ts.URL+"/unverified.iso", "unverified.iso", "")
	if err != nil {
		t.Fatal(err)
	}
	awaitDirect(t, eng, func(s Snapshot) bool { return s.Hash == h && s.State == StateDone }, 15*time.Second)
	got, err := os.ReadFile(filepath.Join(eng.cfg.DownloadDir, "unverified.iso"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("recovered payload mismatch: err=%v len=%d", err, len(got))
	}
}

func TestRingRateLimitAndEngineCountsAndStorageReuse(t *testing.T) {
	var r ring
	base := time.Now()
	r.pushRateLimited(sample{at: base, bytes: 0})
	// Rapid ad-hoc calls (<400ms) must not pollute the ring.
	for i := 1; i <= 20; i++ {
		r.pushRateLimited(sample{at: base.Add(time.Duration(i*10) * time.Millisecond), bytes: int64(i * 1000)})
	}
	if r.n != 1 {
		t.Fatalf("rapid pushes polluted ring: n=%d, want 1", r.n)
	}
	r.pushRateLimited(sample{at: base.Add(500 * time.Millisecond), bytes: 500_000})
	if r.n != 2 || r.speedBps() < 900_000 || r.speedBps() > 1_100_000 {
		t.Fatalf("ring after 500ms: n=%d speed=%f", r.n, r.speedBps())
	}

	cfg := strictProxyConfig(t, "127.0.0.1:1")
	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	d := t.TempDir()
	s1 := eng.storageForDir(d)
	s2 := eng.storageForDir(filepath.Join(d, "."))
	if s1 != s2 {
		t.Fatal("storageForDir created duplicate storage.ClientImpl for the same directory")
	}

	active, seeding := eng.Counts()
	if active != 0 || seeding != 0 {
		t.Fatalf("empty Counts = (%d, %d), want (0, 0)", active, seeding)
	}
	if _, err := eng.Add("magnet:?xt=urn:btih:"+strings.Repeat("d", 40), nil); err != nil {
		t.Fatal(err)
	}
	active, seeding = eng.Counts()
	if active != 1 || seeding != 0 {
		t.Fatalf("active Counts = (%d, %d), want (1, 0)", active, seeding)
	}
}

func TestForgetPieceCompletion(t *testing.T) {
	dir := t.TempDir()
	key := metainfo.PieceKey{Index: 7}
	pc := NewCachedPieceCompletion(dir, nil, false)
	if err := pc.Set(key, generics.Some(true)); err != nil {
		t.Fatal(err)
	}
	if err := pc.Set(key, generics.Option[bool]{}); err != nil {
		t.Fatal(err)
	}
	if err := pc.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := NewCachedPieceCompletion(dir, nil, false)
	defer reopened.Close()
	if got, err := reopened.Get(key); err != nil || got.Ok || got.Complete {
		t.Fatalf("forgotten piece = %+v, %v", got, err)
	}
}
