// Package engine wraps anacrolix/torrent: adding magnets, progress
// snapshots, seeding/pause toggles, and resume via cached bitset piece completion.
package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anacrolix/dht/v2"
	"github.com/anacrolix/generics"
	analog "github.com/anacrolix/log"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/time/rate"

	"github.com/melqtx/tork/internal/config"
	"github.com/melqtx/tork/internal/intake"
	"github.com/melqtx/tork/internal/metacache"
	"github.com/melqtx/tork/internal/provider"
)

type TorrentState int

const (
	StateFetchingMeta TorrentState = iota
	StatePreviewing
	StateDownloading
	StateSeeding
	StateDone
	StatePaused
	StateMissing
	StateVerifying
)

func (s TorrentState) String() string {
	switch s {
	case StateFetchingMeta:
		return "fetching metadata"
	case StatePreviewing:
		return "previewing"
	case StateDownloading:
		return "downloading"
	case StateSeeding:
		return "seeding"
	case StateDone:
		return "done"
	case StatePaused:
		return "paused"
	case StateMissing:
		return "missing data"
	case StateVerifying:
		return "verifying"
	}
	return "unknown"
}

var (
	ErrVerificationInProgress = errors.New("verification already in progress")
	ErrVerificationIncomplete = errors.New("verification requires a completed download")
	ErrNoChecksum             = errors.New("no checksum available for this download")
)

// VerifyResult describes data-integrity failures separately from operational
// errors. Bad data is a successful verification result: torrents repair it
// automatically, while direct downloads are quarantined for an explicit retry.
type VerifyResult struct {
	CheckedPieces    int
	BadPieces        int
	NeedsRepair      bool
	ChecksumMismatch bool
	QuarantinePath   string
}

// FileInfo describes one file inside a torrent, for the preview screen.
type FileInfo struct {
	Index  int
	Path   string
	Length int64
}

type Snapshot struct {
	Hash           metainfo.Hash
	Name           string
	Magnet         string
	DownloadDir    string
	DataPath       string
	Seed           bool
	BytesCompleted int64
	Length         int64 // 0 until metadata arrives
	SpeedBps       float64
	UploadSpeedBps float64
	ETA            time.Duration // 0 when unknown or done
	PeersActive    int
	PeersTotal     int
	Seeders        int // peers we are connected to that hold the complete torrent
	State          TorrentState
	Note           string // short human status (direct downloads: failure reason)
	Metadata       MetadataStatus
}

type MetadataSource string

const (
	MetadataPeers MetadataSource = "peers"
	MetadataCache MetadataSource = "cache"
	MetadataFile  MetadataSource = "file"
	MetadataURL   MetadataSource = "url"
)

type MetadataStatus struct {
	Source      MetadataSource
	Waiting     time.Duration
	PeersActive int
	PeersTotal  int
	Trackers    int
	DHTEnabled  bool
	ProxyStrict bool
}

func (m MetadataStatus) Summary() string {
	var parts []string
	if m.PeersTotal > 0 {
		parts = append(parts, fmt.Sprintf("%d peers seen", m.PeersTotal))
	}
	if m.Trackers > 0 {
		label := "trackers"
		if m.Trackers == 1 {
			label = "tracker"
		}
		if m.ProxyStrict {
			label = "TCP " + label
		}
		parts = append(parts, fmt.Sprintf("%d %s", m.Trackers, label))
	}
	if m.DHTEnabled {
		parts = append(parts, "DHT")
	} else if m.ProxyStrict {
		parts = append(parts, "DHT off")
	}
	if m.Waiting > 0 {
		parts = append(parts, m.Waiting.Round(time.Second).String())
	}
	return strings.Join(parts, " · ")
}

func (s Snapshot) Progress() float64 {
	if s.Length == 0 {
		return 0
	}
	return float64(s.BytesCompleted) / float64(s.Length)
}

type AddOptions struct {
	DownloadDir string
	Excluded    []int
	Seed        *bool
	Preview     bool
}

type item struct {
	t              *torrent.Torrent // nil while paused
	magnet         string
	name           string // last known name, survives pause
	downloadDir    string // desired destination folder
	storageDir     string // directory currently bound to t's storage
	dataPath       string
	length         int64 // last known length
	done           int64 // last known completed bytes
	paused         bool
	preview        bool // fetched metadata only; awaiting StartDownload
	seeding        bool
	noSeedApplied  bool  // connections already capped for a completed non-seeding item
	storageReady   bool  // cached completion readiness to avoid 2Hz PieceStateRuns scans
	excluded       []int // file indices not to download
	selectedBytes  int64 // sum of non-excluded file lengths (0 until applied)
	metadataSource MetadataSource
	metadataCached bool // true once metainfo is loaded from or persisted to metacache
	metadataStart  time.Time
	trackerCount   int
	samples        ring
	uploadSamples  ring
	verifying      bool
	verifyCancel   context.CancelFunc
}

type Engine struct {
	client               *torrent.Client
	cfg                  *config.Config
	directMaxConnections int
	directMinChunkSize   int64
	pc                   storage.PieceCompletion

	storagesMu sync.RWMutex
	storages   map[string]storage.ClientImpl

	mu         sync.RWMutex
	items      map[metainfo.Hash]*item
	direct     map[metainfo.Hash]*directItem // plain-HTTPS downloads (see direct.go)
	dwg        sync.WaitGroup                // running direct-download goroutines
	mwg        sync.WaitGroup                // metadata-ready/cache goroutines
	vwg        sync.WaitGroup                // manual verification calls
	dhtWG      sync.WaitGroup                // periodic DHT table saver
	dhtBooting atomic.Bool                   // prevents piling up offline DHT bootstraps
	pcClose    func()                        // piece-completion closer
	lock       *engineLock                   // advisory lock replacing mandatory BoltDB open
	closeOnce  sync.Once
	closeCh    chan struct{}
	closing    bool

	limitsMu    sync.Mutex
	dlLimiter   *rate.Limiter
	ulLimiter   *rate.Limiter
	dlLimitBps  int64
	ulLimitBps  int64
	storageMode string

	dhtNodeID    [20]byte
	hasDHTNodeID bool

	metaReady        chan metainfo.Hash
	prefetchMu       sync.Mutex
	prefetchInFlight map[metainfo.Hash]struct{}

	torrentHTTP *http.Client
	directHTTP  *http.Client
	strictProxy bool
	metainfo    *metacache.Cache
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func transferRateBurst(limit int64) int {
	const (
		minBurst = 64 << 10
		midBurst = 1 << 20
		maxBurst = 8 << 20
	)
	burst := limit / 5
	if limit >= midBurst {
		if burst < midBurst {
			burst = midBurst
		}
		if burst > maxBurst {
			burst = maxBurst
		}
		return int(burst)
	}
	if burst < minBurst {
		burst = minBurst
	}
	if burst > midBurst {
		burst = midBurst
	}
	return int(burst)
}

func applyEngineDefaults(cc *torrent.ClientConfig, tuning config.TorrentTuningConfig) {
	cc.DialRateLimiter = rate.NewLimiter(120, 150)
	cc.HalfOpenConnsPerTorrent = 80
	cc.TotalHalfOpenConns = 300
	cc.EstablishedConnsPerTorrent = 100
	cc.TorrentPeersHighWater = 1000
	if tuning.PeerLowWater == 0 && tuning.PeerHighWater > 0 && tuning.PeerHighWater < 100 {
		// Preserve library low-water (50) when user explicitly picked a smaller
		// high-water without setting low-water.
	} else {
		cc.TorrentPeersLowWater = 100
	}
	cc.NominalDialTimeout = 4 * time.Second
	cc.MinDialTimeout = 1500 * time.Millisecond
	cc.HandshakesTimeout = 2500 * time.Millisecond
	cc.DropDuplicatePeerIds = true
	cc.DisableWebtorrent = true
	cc.PieceHashersPerTorrent = clampInt(runtime.NumCPU(), 4, 16)
	cc.MaxUnverifiedBytes = 256 << 20
	cc.Slogger = slog.New(slog.DiscardHandler)
}

func applyTorrentTuning(cc *torrent.ClientConfig, tuning config.TorrentTuningConfig) error {
	intValues := []struct {
		name  string
		value int
	}{
		{"half_open_conns_per_torrent", tuning.HalfOpenConnsPerTorrent},
		{"total_half_open_conns", tuning.TotalHalfOpenConns},
		{"piece_hashers_per_torrent", tuning.PieceHashersPerTorrent},
		{"dial_rate_limit", tuning.DialRateLimit},
		{"peer_high_water", tuning.PeerHighWater},
		{"peer_low_water", tuning.PeerLowWater},
	}
	for _, field := range intValues {
		if field.value < 0 {
			return fmt.Errorf("torrent_tuning.%s cannot be negative", field.name)
		}
	}
	int64Values := []struct {
		name  string
		value int64
	}{
		{"max_unverified_bytes", tuning.MaxUnverifiedBytes},
		{"download_rate_limit", tuning.DownloadRateLimit},
		{"upload_rate_limit", tuning.UploadRateLimit},
	}
	for _, field := range int64Values {
		if field.value < 0 {
			return fmt.Errorf("torrent_tuning.%s cannot be negative", field.name)
		}
	}
	if tuning.HalfOpenConnsPerTorrent > 0 {
		cc.HalfOpenConnsPerTorrent = tuning.HalfOpenConnsPerTorrent
	}
	if tuning.TotalHalfOpenConns > 0 {
		cc.TotalHalfOpenConns = tuning.TotalHalfOpenConns
	}
	if tuning.PieceHashersPerTorrent > 0 {
		cc.PieceHashersPerTorrent = tuning.PieceHashersPerTorrent
	}
	if tuning.MaxUnverifiedBytes > 0 {
		cc.MaxUnverifiedBytes = tuning.MaxUnverifiedBytes
	}
	if tuning.DialRateLimit > 0 {
		cc.DialRateLimiter = rate.NewLimiter(rate.Limit(tuning.DialRateLimit), tuning.DialRateLimit)
	}
	if tuning.PeerHighWater > 0 {
		cc.TorrentPeersHighWater = tuning.PeerHighWater
	}
	if tuning.PeerLowWater > 0 {
		cc.TorrentPeersLowWater = tuning.PeerLowWater
	}
	if cc.TorrentPeersLowWater > cc.TorrentPeersHighWater {
		return fmt.Errorf("torrent_tuning peer_low_water (%d) exceeds peer_high_water (%d)", cc.TorrentPeersLowWater, cc.TorrentPeersHighWater)
	}
	if tuning.DownloadRateLimit > 0 {
		cc.DownloadRateLimiter = rate.NewLimiter(rate.Limit(tuning.DownloadRateLimit), transferRateBurst(tuning.DownloadRateLimit))
	}
	if tuning.UploadRateLimit > 0 {
		cc.UploadRateLimiter = rate.NewLimiter(rate.Limit(tuning.UploadRateLimit), transferRateBurst(tuning.UploadRateLimit))
	}
	cc.DisableAggressiveUpload = tuning.DisableAggressiveUpload
	cc.NoUpload = tuning.NoUpload
	return nil
}

func New(cfg *config.Config) (*Engine, error) {
	directMinChunkSize, err := cfg.DirectMinChunkBytes()
	if err != nil {
		return nil, err
	}
	lock, err := acquireEngineLock(cfg.PieceCompletionDir())
	if err != nil {
		return nil, err
	}

	dbPath := filepath.Join(cfg.PieceCompletionDir(), ".torrent.bolt.db")
	_, statErr := os.Stat(dbPath)
	hadLegacyBolt := statErr == nil

	var boltPC storage.PieceCompletion
	if hadLegacyBolt {
		boltPC, err = storage.NewBoltPieceCompletion(cfg.PieceCompletionDir())
		if err != nil {
			if strings.Contains(err.Error(), "timeout") {
				lock.Close()
				return nil, fmt.Errorf("piece database is locked - another tork owns the transfers "+
					"(check `tork status`; use `tork stop` before foreground/autopilot runs, or close the older foreground instance). db: %s", dbPath)
			}
			// Corrupt legacy BoltDB: preserve it aside and continue with fresh bitsets.
			_ = os.Rename(dbPath, dbPath+".corrupt")
			hadLegacyBolt = false
			boltPC = nil
			fmt.Fprintf(os.Stderr, "tork: legacy piece database was corrupt; moved aside to %s.corrupt\n", dbPath)
		}
	}
	pc := NewCachedPieceCompletion(cfg.PieceCompletionDir(), boltPC, hadLegacyBolt)

	defaultDir := cfg.DownloadDir
	if abs, absErr := filepath.Abs(defaultDir); absErr == nil {
		defaultDir = abs
	}
	storageMode := normalizeStorageMode(cfg.StorageMode)
	defaultStorage := newDirStorageMode(defaultDir, pc, storageMode)

	cc := torrent.NewDefaultClientConfig()
	cc.DataDir = defaultDir
	cc.Seed = cfg.SeedAfterComplete
	cc.ListenPort = cfg.ListenPort
	cc.DefaultStorage = defaultStorage
	applyEngineDefaults(cc, cfg.TorrentTuning)
	if cfg.MaxConnections > 0 {
		cc.EstablishedConnsPerTorrent = cfg.MaxConnections
	}
	// Always attach dynamic rate limiters (at rate.Inf when unlimited) so live
	// bandwidth caps can be toggled at runtime without restarting the client.
	dlLimiter := rate.NewLimiter(rate.Inf, 8<<20)
	ulLimiter := rate.NewLimiter(rate.Inf, 8<<20)
	cc.DownloadRateLimiter = dlLimiter
	cc.UploadRateLimiter = ulLimiter
	if err := applyTorrentTuning(cc, cfg.TorrentTuning); err != nil {
		pc.Close()
		lock.Close()
		return nil, err
	}
	// Keep our live limiter handles aligned if applyTorrentTuning set initial caps.
	if cc.DownloadRateLimiter != nil {
		dlLimiter = cc.DownloadRateLimiter
	}
	if cc.UploadRateLimiter != nil {
		ulLimiter = cc.UploadRateLimiter
	}

	proxyRT := cfg.ProxyRuntime()
	strictProxy := proxyRT != nil && proxyRT.Enabled()
	torrentHTTP := torrentClient
	directHTTP := directClient

	var ifaceBind *interfaceBinding
	if !strictProxy && strings.TrimSpace(cfg.TorrentInterface) != "" {
		var bindErr error
		ifaceBind, bindErr = applyInterfaceBinding(cc, cfg.TorrentInterface)
		if bindErr != nil {
			pc.Close()
			lock.Close()
			return nil, bindErr
		}
		if c := ifaceBind.httpClient(30*time.Second, 0); c != nil {
			torrentHTTP = c
		}
		if c := ifaceBind.httpClient(0, 30*time.Second); c != nil {
			directHTTP = c
		}
	}

	var dhtNodeID [20]byte
	var hasDHTNodeID bool
	if strictProxy {
		// SOCKS5 is TCP-only. Do not leave a second, direct transport path
		// around for DHT, uTP, UDP trackers, inbound peers, or WebRTC.
		cc.DisableTCP = true
		cc.DisableUTP = true
		cc.NoDHT = true
		cc.NoDefaultPortForwarding = true
		cc.AcceptPeerConnections = false
		cc.DialForPeerConns = false
		cc.DisableWebtorrent = true
		cc.HTTPDialContext = proxyRT.DialContext
		cc.TrackerDialContext = proxyRT.DialContext
		cc.TrackerListenPacket = func(_, _ string) (net.PacketConn, error) {
			return nil, errors.New("UDP trackers are disabled in strict SOCKS5 mode")
		}
		torrentHTTP = proxyRT.HTTPClient(30*time.Second, 0)
		directHTTP = proxyRT.HTTPClient(0, 30*time.Second)
	} else {
		var savedNodes []string
		dhtNodeID, hasDHTNodeID, savedNodes = loadDHTState(cfg.PieceCompletionDir())
		if hasDHTNodeID {
			idCopy := dhtNodeID
			cc.ConfigureAnacrolixDhtServer = func(sc *dht.ServerConfig) {
				copy(sc.NodeId[:], idCopy[:])
			}
		}
		nodesCopy := savedNodes
		cc.DhtStartingNodes = func(network string) dht.StartingNodesGetter {
			return func() ([]dht.Addr, error) {
				addrs := savedDHTAddrs(nodesCopy, network)
				global, gErr := dht.GlobalBootstrapAddrs(network)
				if gErr == nil {
					addrs = append(addrs, global...)
				}
				if len(addrs) == 0 && gErr != nil {
					return nil, gErr
				}
				return addrs, nil
			}
		}
	}
	// the TUI owns the terminal; drop anacrolix's stderr logging entirely
	silent := analog.NewLogger("tork")
	silent.Handlers = []analog.Handler{analog.DiscardHandler}
	cc.Logger = silent

	client, err := torrent.NewClient(cc)
	if err != nil {
		pc.Close()
		lock.Close()
		return nil, fmt.Errorf("start torrent client: %w", err)
	}
	if strictProxy {
		// DisableTCP prevents a direct listener. AddDialer restores only an
		// outbound TCP route, and Runtime routes every dial through SOCKS5.
		client.AddDialer(proxyRT)
	} else if ifaceBind != nil {
		ifaceBind.bindClient(client)
	}
	eng := &Engine{
		client:               client,
		cfg:                  cfg,
		directMaxConnections: cfg.Direct.MaxConnections,
		directMinChunkSize:   directMinChunkSize,
		pc:                   pc,
		storages:             map[string]storage.ClientImpl{defaultDir: defaultStorage},
		items:                make(map[metainfo.Hash]*item),
		direct:               make(map[metainfo.Hash]*directItem),
		pcClose:              func() { pc.Close() },
		lock:                 lock,
		closeCh:              make(chan struct{}),
		dlLimiter:            dlLimiter,
		ulLimiter:            ulLimiter,
		dlLimitBps:           cfg.TorrentTuning.DownloadRateLimit,
		ulLimitBps:           cfg.TorrentTuning.UploadRateLimit,
		storageMode:          storageMode,
		dhtNodeID:            dhtNodeID,
		hasDHTNodeID:         hasDHTNodeID,
		metaReady:            make(chan metainfo.Hash, 64),
		torrentHTTP:          torrentHTTP,
		directHTTP:           directHTTP,
		strictProxy:          strictProxy,
		metainfo:             metacache.New(cfg),
	}
	if !strictProxy {
		eng.dhtWG.Add(1)
		go eng.dhtSaveLoop()
	}
	return eng, nil
}

func normalizeStorageMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "mmap":
		if runtime.GOOS != "windows" && ^uint(0)>>63 == 1 {
			return "mmap"
		}
		return "file"
	default:
		// File storage avoids pre-allocating excluded files on disk while
		// still hitting 380+ MiB/s (~3 Gbps). Set `storage_mode: mmap` in
		// config.yaml for peak full-torrent seedbox throughput.
		return "file"
	}
}

func newDirStorageMode(dir string, pc storage.PieceCompletion, mode string) storage.ClientImpl {
	if mode == "mmap" {
		if st := storage.NewMMapWithCompletion(dir, pc); st != nil {
			return st
		}
	}
	return storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir:   dir,
		PieceCompletion: pc,
		UsePartFiles:    generics.Some(false),
		Logger:          slog.New(slog.DiscardHandler),
	})
}

// SetLimits updates client-wide download and upload rate limits live (bytes/sec;
// 0 = unlimited) without restarting the torrent client or dropping peers.
func (e *Engine) SetLimits(dlBps, ulBps int64) {
	if dlBps < 0 {
		dlBps = 0
	}
	if ulBps < 0 {
		ulBps = 0
	}
	e.limitsMu.Lock()
	defer e.limitsMu.Unlock()
	e.dlLimitBps = dlBps
	e.ulLimitBps = ulBps
	if e.dlLimiter != nil {
		if dlBps == 0 {
			e.dlLimiter.SetLimit(rate.Inf)
			e.dlLimiter.SetBurst(8 << 20)
		} else {
			e.dlLimiter.SetLimit(rate.Limit(dlBps))
			e.dlLimiter.SetBurst(transferRateBurst(dlBps))
		}
	}
	if e.ulLimiter != nil {
		if ulBps == 0 {
			e.ulLimiter.SetLimit(rate.Inf)
			e.ulLimiter.SetBurst(8 << 20)
		} else {
			e.ulLimiter.SetLimit(rate.Limit(ulBps))
			e.ulLimiter.SetBurst(transferRateBurst(ulBps))
		}
	}
}

// Limits returns the current live client-wide download and upload rate limits
// in bytes/sec (0 = unlimited).
func (e *Engine) Limits() (dlBps, ulBps int64) {
	e.limitsMu.Lock()
	defer e.limitsMu.Unlock()
	return e.dlLimitBps, e.ulLimitBps
}

// ExcludedFiles returns a copy of the excluded file indices for a live torrent.
func (e *Engine) ExcludedFiles(h metainfo.Hash) []int {
	e.mu.RLock()
	defer e.mu.RUnlock()
	it, ok := e.items[h]
	if !ok || len(it.excluded) == 0 {
		return nil
	}
	return append([]int(nil), it.excluded...)
}

// UpdateFileSelection changes which files are downloaded on an already-running
// torrent in place without dropping peers or losing completed pieces.
func (e *Engine) UpdateFileSelection(h metainfo.Hash, excluded []int) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	it, ok := e.items[h]
	if !ok || it.t == nil {
		return errors.New("torrent is not active")
	}
	if it.verifying {
		return ErrVerificationInProgress
	}
	if it.t.Info() == nil {
		return errors.New("torrent metadata is not ready yet")
	}
	it.excluded = append([]int(nil), excluded...)
	it.storageReady = false
	it.noSeedApplied = false
	if !it.paused {
		it.t.SetMaxEstablishedConns(e.maxTorrentConnections())
		e.applyExclusions(it.t, it, it.excluded)
	}
	return nil
}

func (e *Engine) hasActiveTorrents() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, it := range e.items {
		if !it.paused {
			return true
		}
	}
	return false
}

// dhtSaveLoop persists the DHT routing table only when it changes and
// self-heals an empty routing table (e.g. after sleep, Wi-Fi switch, or VPN
// reconnect) by re-bootstrapping DHT servers once active torrents need peers.
func (e *Engine) dhtSaveLoop() {
	defer e.dhtWG.Done()
	saveTicker := time.NewTicker(dhtSaveInterval)
	defer saveTicker.Stop()
	watchdog := time.NewTicker(dhtWatchdogInterval)
	defer watchdog.Stop()

	var lastSaved []byte
	emptyChecks := 0
	for {
		select {
		case <-saveTicker.C:
			lastSaved = saveDHTStateIfChanged(e.cfg.PieceCompletionDir(), e.client, e.dhtNodeID, e.hasDHTNodeID, lastSaved)
		case <-watchdog.C:
			if !e.hasActiveTorrents() {
				emptyChecks = 0
				continue
			}
			if dhtNodeCount(e.client) == 0 {
				emptyChecks++
				if emptyChecks >= 2 {
					rebootstrapDHT(e.client, &e.dhtWG, &e.dhtBooting)
					emptyChecks = 0
				}
			} else {
				emptyChecks = 0
			}
		case <-e.closeCh:
			return
		}
	}
}

func (e *Engine) normalizeOptions(opts AddOptions) AddOptions {
	if opts.DownloadDir == "" {
		opts.DownloadDir = e.cfg.DownloadDir
	}
	if abs, err := filepath.Abs(opts.DownloadDir); err == nil {
		opts.DownloadDir = abs
	}
	if opts.Seed == nil {
		seed := e.cfg.SeedAfterComplete
		opts.Seed = &seed
	}
	opts.Excluded = append([]int(nil), opts.Excluded...)
	return opts
}

func (e *Engine) storageForDir(dir string) storage.ClientImpl {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	} else {
		dir = filepath.Clean(dir)
	}
	e.storagesMu.RLock()
	if st, ok := e.storages[dir]; ok {
		e.storagesMu.RUnlock()
		return st
	}
	e.storagesMu.RUnlock()

	e.storagesMu.Lock()
	defer e.storagesMu.Unlock()
	if e.storages == nil {
		e.storages = make(map[string]storage.ClientImpl)
	}
	if st, ok := e.storages[dir]; ok {
		return st
	}
	st := newDirStorageMode(dir, e.pc, e.storageMode)
	e.storages[dir] = st
	return st
}

// MetaReadyNotify returns a channel that receives a torrent's infohash as soon
// as its metadata becomes available, allowing previews to refresh immediately
// without waiting for polling ticks.
func (e *Engine) MetaReadyNotify() <-chan metainfo.Hash {
	return e.metaReady
}

func (e *Engine) notifyMetaReady(h metainfo.Hash) {
	if e.metaReady == nil {
		return
	}
	select {
	case e.metaReady <- h:
	default:
	}
}

// Add starts downloading a magnet, skipping the given file indices (nil =
// everything). It never blocks on metadata: the torrent is registered
// immediately and downloading begins once info arrives. Adding an existing
// torrent is a no-op returning its hash.
func (e *Engine) Add(magnet string, excluded []int) (metainfo.Hash, error) {
	return e.AddWithOptions(magnet, AddOptions{Excluded: excluded})
}

func (e *Engine) AddWithOptions(magnet string, opts AddOptions) (metainfo.Hash, error) {
	h, _, err := e.addMagnetWithOptions(magnet, opts)
	return h, err
}

func (e *Engine) addMagnetWithOptions(magnet string, opts AddOptions) (metainfo.Hash, bool, error) {
	opts = e.normalizeOptions(opts)
	spec, err := torrent.TorrentSpecFromMagnetUri(magnet)
	if err != nil {
		return metainfo.Hash{}, false, err
	}
	e.mu.RLock()
	if existing, ok := e.items[metainfo.Hash(spec.InfoHash)]; ok {
		opts.DownloadDir = existing.downloadDir
		seed := existing.seeding
		opts.Seed = &seed
	}
	e.mu.RUnlock()
	if opts.Preview && !spec.InfoHash.IsZero() {
		h := metainfo.Hash(spec.InfoHash)
		e.mu.RLock()
		if _, ok := e.items[h]; ok {
			e.mu.RUnlock()
			return h, false, nil
		}
		e.mu.RUnlock()
	}
	magnetSpec := spec
	metadataSource := MetadataPeers
	cacheHit := false
	if !spec.InfoHash.IsZero() {
		if cached, ok := e.metainfo.Load(metainfo.Hash(spec.InfoHash)); ok {
			if cachedSpec, cacheErr := torrent.TorrentSpecFromMetaInfoErr(cached); cacheErr == nil {
				mergeSpecHints(cachedSpec, spec)
				spec = cachedSpec
				metadataSource = MetadataCache
				cacheHit = true
			} else {
				e.metainfo.Discard(metainfo.Hash(spec.InfoHash))
			}
		}
	}
	e.prepareSpec(spec, opts.DownloadDir)

	t, _, err := e.client.AddTorrentSpec(spec)
	if err != nil && cacheHit {
		e.metainfo.Discard(metainfo.Hash(magnetSpec.InfoHash))
		spec = magnetSpec
		metadataSource = MetadataPeers
		cacheHit = false
		e.prepareSpec(spec, opts.DownloadDir)
		t, _, err = e.client.AddTorrentSpec(spec)
	}
	if err != nil {
		return metainfo.Hash{}, false, err
	}
	h := t.InfoHash()

	e.mu.Lock()
	if existing, ok := e.items[h]; ok {
		if existing.paused { // re-adding a paused torrent resumes it
			existing.t = t
			existing.paused = false
			existing.preview = opts.Preview
			existing.downloadDir = opts.DownloadDir
			existing.storageDir = opts.DownloadDir
			existing.seeding = *opts.Seed
			existing.noSeedApplied = false
			existing.storageReady = false
			existing.metadataSource = metadataSource
			existing.metadataCached = cacheHit
			existing.metadataStart = time.Now()
			existing.trackerCount = trackerCount(spec.Trackers)
			e.startWhenReady(t, h)
			if !cacheHit && len(magnetSpec.PeerAddrs) == 0 {
				e.raceMetaCache(t, h)
			}
		}
		e.mu.Unlock()
		return h, false, nil
	}
	e.items[h] = &item{
		t:              t,
		magnet:         magnet,
		downloadDir:    opts.DownloadDir,
		storageDir:     opts.DownloadDir,
		seeding:        *opts.Seed,
		excluded:       opts.Excluded,
		preview:        opts.Preview,
		metadataSource: metadataSource,
		metadataCached: cacheHit,
		metadataStart:  time.Now(),
		trackerCount:   trackerCount(spec.Trackers),
	}
	e.mu.Unlock()

	e.startWhenReady(t, h)
	if !cacheHit && len(magnetSpec.PeerAddrs) == 0 {
		e.raceMetaCache(t, h)
	}
	return h, true, nil
}

// torrentClient fetches .torrent files; a plain timeout is enough since these
// are small and served by official mirrors.
var torrentClient = &http.Client{Timeout: 30 * time.Second}

// AddTorrentURL fetches an official .torrent file over HTTP and starts
// downloading it, exactly like Add does for a magnet. It derives a magnet URI
// from the metainfo and returns it (alongside the image name), so state.json,
// resume, and seeding all work unchanged - everything downstream keys off the
// magnet string.
func (e *Engine) AddTorrentURL(ctx context.Context, url string) (h metainfo.Hash, name, magnet string, err error) {
	return e.AddTorrentURLWithOptions(ctx, url, AddOptions{})
}

func (e *Engine) AddTorrentURLWithOptions(ctx context.Context, url string, opts AddOptions) (h metainfo.Hash, name, magnet string, err error) {
	opts = e.normalizeOptions(opts)
	mi, err := e.fetchMetaInfo(ctx, url)
	if err != nil {
		return metainfo.Hash{}, "", "", fmt.Errorf("fetch torrent: %w", err)
	}
	info, err := mi.UnmarshalInfo()
	if err != nil {
		return metainfo.Hash{}, "", "", fmt.Errorf("read torrent: %w", err)
	}
	_ = e.metainfo.Store(*mi)

	spec := torrent.TorrentSpecFromMetaInfo(mi)
	e.mu.RLock()
	if existing, ok := e.items[mi.HashInfoBytes()]; ok {
		opts.DownloadDir = existing.downloadDir
		seed := existing.seeding
		opts.Seed = &seed
	}
	e.mu.RUnlock()
	e.prepareSpec(spec, opts.DownloadDir)
	t, _, err := e.client.AddTorrentSpec(spec)
	if err != nil {
		return metainfo.Hash{}, "", "", err
	}
	h = t.InfoHash()
	name = info.Name
	magnet = mi.Magnet(&h, &info).String()

	e.mu.Lock()
	if existing, ok := e.items[h]; ok {
		if existing.paused { // re-adding a paused torrent resumes it
			existing.t = t
			existing.paused = false
			existing.preview = opts.Preview
			existing.downloadDir = opts.DownloadDir
			existing.storageDir = opts.DownloadDir
			existing.seeding = *opts.Seed
			existing.noSeedApplied = false
			existing.storageReady = false
			existing.metadataSource = MetadataURL
			existing.metadataCached = true
			existing.metadataStart = time.Now()
			existing.trackerCount = trackerCount(spec.Trackers)
			e.startWhenReady(t, h)
		}
		magnet = existing.magnet
		e.mu.Unlock()
		return h, name, magnet, nil
	}
	e.items[h] = &item{
		t:              t,
		magnet:         magnet,
		name:           name,
		downloadDir:    opts.DownloadDir,
		storageDir:     opts.DownloadDir,
		seeding:        *opts.Seed,
		excluded:       opts.Excluded,
		preview:        opts.Preview,
		metadataSource: MetadataURL,
		metadataCached: true,
		metadataStart:  time.Now(),
		trackerCount:   trackerCount(spec.Trackers),
	}
	e.mu.Unlock()

	e.startWhenReady(t, h)
	return h, name, magnet, nil
}

// AddTorrentURLForPreview fetches a .torrent file and registers it in preview
// mode. It returns owned=false when the torrent was already tracked, so callers
// know cancel must not remove it.
func (e *Engine) AddTorrentURLForPreview(ctx context.Context, url string) (h metainfo.Hash, name, magnet string, owned bool, err error) {
	mi, err := e.fetchMetaInfo(ctx, url)
	if err != nil {
		return metainfo.Hash{}, "", "", false, fmt.Errorf("fetch torrent: %w", err)
	}
	return e.addMetaInfoForPreview(mi, AddOptions{Preview: true}, MetadataURL)
}

// AddTorrentFileForPreview reads a bounded local metainfo file and opens it in
// the same preview flow as a remote .torrent URL.
func (e *Engine) AddTorrentFileForPreview(path string) (h metainfo.Hash, name, magnet string, owned bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return metainfo.Hash{}, "", "", false, fmt.Errorf("open torrent: %w", err)
	}
	defer f.Close()
	fileInfo, err := f.Stat()
	if err != nil {
		return metainfo.Hash{}, "", "", false, err
	}
	if !fileInfo.Mode().IsRegular() || fileInfo.Size() <= 0 || fileInfo.Size() > intake.MaxTorrentBytes {
		return metainfo.Hash{}, "", "", false, fmt.Errorf("torrent file must be a regular file no larger than 16 MiB")
	}
	mi, err := metainfo.Load(io.LimitReader(f, intake.MaxTorrentBytes+1))
	if err != nil {
		return metainfo.Hash{}, "", "", false, fmt.Errorf("read torrent: %w", err)
	}
	return e.addMetaInfoForPreview(mi, AddOptions{Preview: true}, MetadataFile)
}

func (e *Engine) addMetaInfoForPreview(mi *metainfo.MetaInfo, opts AddOptions, source MetadataSource) (h metainfo.Hash, name, magnet string, owned bool, err error) {
	opts.Preview = true
	opts = e.normalizeOptions(opts)
	info, err := mi.UnmarshalInfo()
	if err != nil {
		return metainfo.Hash{}, "", "", false, fmt.Errorf("read torrent: %w", err)
	}
	h = mi.HashInfoBytes()
	name = info.Name
	magnet = mi.Magnet(&h, &info).String()
	_ = e.metainfo.Store(*mi)

	e.mu.RLock()
	if existing, ok := e.items[h]; ok {
		if existing.magnet != "" {
			magnet = existing.magnet
		}
		e.mu.RUnlock()
		return h, name, magnet, false, nil
	}
	e.mu.RUnlock()

	spec := torrent.TorrentSpecFromMetaInfo(mi)
	e.prepareSpec(spec, opts.DownloadDir)
	t, _, err := e.client.AddTorrentSpec(spec)
	if err != nil {
		return metainfo.Hash{}, "", "", false, err
	}
	h = t.InfoHash()

	e.mu.Lock()
	e.items[h] = &item{
		t:              t,
		magnet:         magnet,
		name:           name,
		downloadDir:    opts.DownloadDir,
		storageDir:     opts.DownloadDir,
		seeding:        *opts.Seed,
		excluded:       opts.Excluded,
		preview:        true,
		metadataSource: source,
		metadataCached: true,
		metadataStart:  time.Now(),
		trackerCount:   trackerCount(spec.Trackers),
	}
	e.mu.Unlock()

	e.startWhenReady(t, h)
	return h, name, magnet, true, nil
}

func (e *Engine) fetchMetaInfo(ctx context.Context, url string) (*metainfo.MetaInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := e.torrentHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: unexpected status %d", url, resp.StatusCode)
	}
	if resp.ContentLength > intake.MaxTorrentBytes {
		return nil, fmt.Errorf("torrent file is too large (maximum 16 MiB)")
	}
	// Chunked responses report no Content-Length, so the size check must also
	// run on the bytes actually received.
	data, err := io.ReadAll(io.LimitReader(resp.Body, intake.MaxTorrentBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > intake.MaxTorrentBytes {
		return nil, fmt.Errorf("torrent file is too large (maximum 16 MiB)")
	}
	return metainfo.Load(bytes.NewReader(data))
}

// prepareSpec applies reused storage, injects fallback trackers for sparse
// non-private magnets, and strips transports strict SOCKS5 mode cannot carry.
func (e *Engine) prepareSpec(spec *torrent.TorrentSpec, downloadDir string) {
	spec.Storage = e.storageForDir(downloadDir)
	if !spec.InfoHash.IsZero() && len(spec.InfoBytes) == 0 && len(spec.PeerAddrs) == 0 && trackerCount(spec.Trackers) < 5 {
		spec.Trackers = mergeTrackerTiers(spec.Trackers, [][]string{provider.DefaultTrackers})
	}
	if !e.strictProxy {
		return
	}
	spec.Trackers = proxySafeTrackerTiers(spec.Trackers)
	spec.Webseeds = proxySafeHTTPURLs(spec.Webseeds)
	spec.Sources = proxySafeHTTPURLs(spec.Sources)
	spec.DhtNodes = nil
}

func proxySafeTrackerTiers(tiers [][]string) (out [][]string) {
	for _, tier := range tiers {
		var safe []string
		for _, raw := range tier {
			u, err := url.Parse(raw)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
				continue
			}
			safe = append(safe, raw)
		}
		if len(safe) > 0 {
			out = append(out, safe)
		}
	}
	return out
}

func proxySafeHTTPURLs(urls []string) (out []string) {
	for _, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			continue
		}
		out = append(out, raw)
	}
	return out
}

// AddForPreview fetches metadata only: the torrent is registered but no data is
// downloaded until StartDownload is called. If already tracked, it is a no-op
// returning owned=false so callers do not remove it on preview cancel.
func (e *Engine) AddForPreview(magnet string) (metainfo.Hash, bool, error) {
	return e.AddForPreviewWithOptions(magnet, AddOptions{})
}

func (e *Engine) AddForPreviewWithOptions(magnet string, opts AddOptions) (metainfo.Hash, bool, error) {
	opts.Preview = true
	return e.addMagnetWithOptions(magnet, opts)
}

func (e *Engine) startWhenReady(t *torrent.Torrent, h metainfo.Hash) {
	e.mwg.Add(1)
	go func() {
		defer e.mwg.Done()
		defer func() { _ = recover() }() // a torrent callback must never crash the app
		select {
		case <-t.GotInfo():
		case <-t.Closed():
			return
		}
		mi := t.Metainfo()

		e.mu.RLock()
		it, ok := e.items[h]
		shouldStore := ok && it.t == t && !it.metadataCached && it.metadataSource != MetadataCache
		e.mu.RUnlock()
		if !ok {
			return
		}
		if shouldStore {
			_ = e.metainfo.Store(mi)
		}

		e.mu.Lock()
		it, ok = e.items[h]
		if !ok || it.t != t {
			e.mu.Unlock()
			return // dropped or rebound
		}
		if shouldStore {
			it.metadataCached = true
		}
		// Metadata can carry a fuller announce-list than the magnet did; keep
		// the discovery feedback line honest.
		if n := trackerCount(mi.UpvertedAnnounceList()); n > it.trackerCount {
			it.trackerCount = n
		}
		it.name = displayName(it)
		it.dataPath = torrentDataPath(it)
		isPreview := it.preview
		needsRebind := !isPreview && it.downloadDir != it.storageDir
		if !isPreview && !needsRebind {
			e.applyExclusions(t, it, it.excluded)
		}
		e.mu.Unlock()

		e.notifyMetaReady(h)

		if needsRebind {
			e.rebindAndStart(h, it)
		}
	}()
}

// rebindAndStart moves a torrent whose downloadDir was changed during preview
// onto the target directory's storage right as downloading begins, preserving
// its metainfo and already-discovered swarm peers.
func (e *Engine) rebindAndStart(h metainfo.Hash, it *item) {
	e.mu.Lock()
	current, ok := e.items[h]
	if !ok || current != it || it.t == nil || it.t.Info() == nil || it.paused || it.preview || e.closing {
		e.mu.Unlock()
		return
	}
	if it.downloadDir == it.storageDir {
		e.applyExclusions(it.t, it, it.excluded)
		e.mu.Unlock()
		return
	}
	oldT := it.t
	targetDir := it.downloadDir
	magnet := it.magnet
	mi := oldT.Metainfo()
	if !oldT.Info().HasV2() {
		mi.PieceLayers = nil
	}
	knownPeers := oldT.KnownSwarm()
	e.mu.Unlock()

	oldT.Drop()

	spec := torrent.TorrentSpecFromMetaInfo(&mi)
	if magSpec, err := torrent.TorrentSpecFromMagnetUri(magnet); err == nil {
		mergeSpecHints(spec, magSpec)
	}
	e.prepareSpec(spec, targetDir)
	newT, _, err := e.client.AddTorrentSpec(spec)
	if err != nil {
		return
	}
	if len(knownPeers) > 0 {
		newT.AddPeers(knownPeers)
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if current, exists := e.items[h]; !exists || current != it || it.paused {
		e.mu.Unlock()
		newT.Drop()
		e.mu.Lock()
		return
	}
	it.t = newT
	it.storageDir = targetDir
	it.noSeedApplied = false
	it.storageReady = false
	it.name = displayName(it)
	it.dataPath = torrentDataPath(it)
	e.applyExclusions(newT, it, it.excluded)
}

func mergeSpecHints(dst, src *torrent.TorrentSpec) {
	dst.Trackers = mergeTrackerTiers(dst.Trackers, src.Trackers)
	dst.Webseeds = appendUnique(dst.Webseeds, src.Webseeds...)
	dst.DhtNodes = appendUnique(dst.DhtNodes, src.DhtNodes...)
	dst.PeerAddrs = appendUnique(dst.PeerAddrs, src.PeerAddrs...)
	dst.Sources = appendUnique(dst.Sources, src.Sources...)
	if dst.DisplayName == "" {
		dst.DisplayName = src.DisplayName
	}
}

func mergeTrackerTiers(a, b [][]string) [][]string {
	seen := map[string]bool{}
	out := make([][]string, 0, len(a)+len(b))
	for _, tiers := range [][][]string{a, b} {
		for _, tier := range tiers {
			var merged []string
			for _, raw := range tier {
				if raw != "" && !seen[raw] {
					seen[raw] = true
					merged = append(merged, raw)
				}
			}
			if len(merged) > 0 {
				out = append(out, merged)
			}
		}
	}
	return out
}

func appendUnique(dst []string, values ...string) []string {
	seen := make(map[string]bool, len(dst)+len(values))
	for _, value := range dst {
		seen[value] = true
	}
	for _, value := range values {
		if value != "" && !seen[value] {
			seen[value] = true
			dst = append(dst, value)
		}
	}
	return dst
}

func trackerCount(tiers [][]string) int {
	total := 0
	for _, tier := range tiers {
		total += len(tier)
	}
	return total
}

// applyExclusions sets piece priorities using coalesced contiguous runs of
// DownloadPieces/CancelPieces; an empty list downloads everything. Caller holds e.mu.
func (e *Engine) applyExclusions(t *torrent.Torrent, it *item, excluded []int) {
	if len(excluded) == 0 {
		t.DownloadAll()
		it.selectedBytes = torrentLength(t)
		return
	}
	ex := make(map[int]bool, len(excluded))
	for _, i := range excluded {
		ex[i] = true
	}
	numPieces := t.NumPieces()
	want := make([]bool, numPieces)
	var selected int64
	for i, f := range t.Files() {
		if ex[i] {
			continue
		}
		selected += f.Length()
		begin, end := f.BeginPieceIndex(), f.EndPieceIndex()
		for p := begin; p < end && p < numPieces; p++ {
			want[p] = true
		}
	}
	for i := 0; i < numPieces; {
		w := want[i]
		j := i + 1
		for j < numPieces && want[j] == w {
			j++
		}
		if w {
			t.DownloadPieces(i, j)
		} else {
			t.CancelPieces(i, j)
		}
		i = j
	}
	it.selectedBytes = selected
}

// Files lists a torrent's files, or (nil, false) if metadata isn't ready yet.
func (e *Engine) Files(h metainfo.Hash) ([]FileInfo, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	it, ok := e.items[h]
	if !ok || it.t == nil || it.t.Info() == nil {
		return nil, false
	}
	files := it.t.Files()
	out := make([]FileInfo, len(files))
	for i, f := range files {
		out[i] = FileInfo{Index: i, Path: f.Path(), Length: f.Length()}
	}
	return out, true
}

// StartDownload flips a previewing torrent to downloading, excluding the
// given file indices. If the preview folder was changed via SetPreviewDownloadDir,
// storage is rebound once here before downloading begins.
func (e *Engine) StartDownload(h metainfo.Hash, excluded []int) {
	e.mu.Lock()
	it, ok := e.items[h]
	if !ok || it.t == nil {
		e.mu.Unlock()
		return
	}
	it.preview = false
	it.excluded = excluded
	it.name = displayName(it)
	it.dataPath = torrentDataPath(it)
	hasInfo := it.t.Info() != nil
	needsRebind := hasInfo && it.downloadDir != it.storageDir
	if hasInfo && !needsRebind {
		e.applyExclusions(it.t, it, excluded)
	}
	e.mu.Unlock()

	if needsRebind {
		e.rebindAndStart(h, it)
	}
}

// Pause drops the torrent from the client but keeps its entry; piece
// completion makes resuming cheap. A direct download keeps its .part file.
func (e *Engine) Pause(h metainfo.Hash) error {
	e.mu.Lock()
	if d, ok := e.direct[h]; ok {
		if d.state == StateVerifying {
			e.mu.Unlock()
			return ErrVerificationInProgress
		}
		pauseDirectLocked(d)
		done := d.runDone
		e.mu.Unlock()
		if done != nil {
			<-done
		}
		return nil
	}
	it, ok := e.items[h]
	if !ok || it.paused || it.t == nil {
		e.mu.Unlock()
		return nil
	}
	if it.verifying {
		e.mu.Unlock()
		return ErrVerificationInProgress
	}
	it.name = displayName(it)
	it.dataPath = torrentDataPath(it)
	it.length = torrentLength(it.t)
	it.done = it.t.BytesCompleted()
	t := it.t
	it.t = nil
	it.paused = true
	it.storageReady = false
	it.samples = ring{}
	it.uploadSamples = ring{}
	e.mu.Unlock()

	t.Drop()
	return nil
}

// Resume re-adds a paused torrent, or restarts a paused direct download from
// its .part file.
func (e *Engine) Resume(h metainfo.Hash) error {
	e.mu.Lock()
	if d, ok := e.direct[h]; ok {
		if d.state == StateVerifying {
			e.mu.Unlock()
			return ErrVerificationInProgress
		}
		done := d.runDone
		e.mu.Unlock()
		if done != nil {
			<-done
		}
		e.mu.Lock()
		if current, exists := e.direct[h]; exists && current == d && d.state == StatePaused {
			e.startDirectLocked(d)
		}
		e.mu.Unlock()
		return nil
	}
	it, ok := e.items[h]
	if !ok || !it.paused {
		e.mu.Unlock()
		return nil
	}
	if it.verifying {
		e.mu.Unlock()
		return ErrVerificationInProgress
	}
	magnet := it.magnet
	excluded := it.excluded
	downloadDir := it.downloadDir
	seed := it.seeding
	e.mu.Unlock()
	_, err := e.AddWithOptions(magnet, AddOptions{DownloadDir: downloadDir, Excluded: excluded, Seed: &seed})
	return err
}

// SetSeeding toggles uploading for a torrent by capping its connections.
// Direct downloads have nothing to seed; the toggle is inert for them.
func (e *Engine) SetSeeding(h metainfo.Hash, on bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	it, ok := e.items[h]
	if !ok {
		return nil
	}
	if it.verifying {
		return ErrVerificationInProgress
	}
	it.seeding = on
	if it.t == nil {
		return nil
	}
	if on {
		it.t.SetMaxEstablishedConns(e.maxTorrentConnections())
		it.noSeedApplied = false
	} else {
		it.t.SetMaxEstablishedConns(0)
		it.noSeedApplied = true
	}
	return nil
}

// Remove drops the torrent and forgets it; optionally deletes downloaded data.
func (e *Engine) Remove(h metainfo.Hash, deleteData bool) error {
	e.mu.Lock()
	if d, ok := e.direct[h]; ok {
		if d.state == StateVerifying {
			e.mu.Unlock()
			return ErrVerificationInProgress
		}
		e.mu.Unlock()
		return e.removeDirect(h, d, deleteData)
	}
	it, ok := e.items[h]
	if !ok {
		e.mu.Unlock()
		return nil
	}
	if it.verifying {
		e.mu.Unlock()
		return ErrVerificationInProgress
	}
	var dataPath string
	if deleteData {
		dataPath = it.dataPath
		if dataPath == "" {
			dataPath = torrentDataPath(it)
		}
		if dataPath == "" || !safePathWithin(it.downloadDir, dataPath) {
			e.mu.Unlock()
			return fmt.Errorf("delete data refused: unknown or unsafe path")
		}
	}
	t := it.t
	delete(e.items, h)
	e.mu.Unlock()

	if t != nil {
		t.Drop()
	}
	if deleteData {
		if cpc, ok := e.pc.(*CachedPieceCompletion); ok {
			cpc.Delete(h)
		}
	}
	if dataPath != "" {
		return os.RemoveAll(dataPath)
	}
	return nil
}

// Verify re-hashes a completed download using a single piece-state subscription
// and a concurrent sliding window of pieces. Torrent hash failures are marked
// incomplete by anacrolix and are made downloadable again before this method
// returns. Direct checksum mismatches are quarantined and left paused for an
// explicit retry. Bad data is reported in VerifyResult rather than as an error.
func (e *Engine) Verify(ctx context.Context, h metainfo.Hash) (result VerifyResult, err error) {
	if ctx == nil {
		ctx = context.Background()
	}

	e.mu.Lock()
	if e.closing {
		e.mu.Unlock()
		return result, errors.New("engine is closing")
	}
	if _, ok := e.direct[h]; ok {
		e.mu.Unlock()
		return e.verifyDirectDownload(ctx, h)
	}
	it, ok := e.items[h]
	if !ok {
		e.mu.Unlock()
		return result, errors.New("unknown download")
	}
	if it.verifying {
		e.mu.Unlock()
		return result, ErrVerificationInProgress
	}
	if it.paused || it.t == nil {
		e.mu.Unlock()
		return result, ErrVerificationIncomplete
	}
	t := it.t
	verifyCtx, cancel := context.WithCancel(ctx)
	var badPieceIndexes []int
	it.verifying = true
	it.verifyCancel = cancel
	e.vwg.Add(1)
	e.mu.Unlock()

	defer func() {
		cancel()
		e.mu.Lock()
		if current, exists := e.items[h]; exists && current == it {
			it.verifying = false
			it.verifyCancel = nil
			if result.NeedsRepair && it.t == t {
				t.SetMaxEstablishedConns(e.maxTorrentConnections())
				if spec, err := torrent.TorrentSpecFromMagnetUri(it.magnet); err == nil {
					peers := make([]torrent.PeerInfo, 0, len(spec.PeerAddrs))
					for _, addr := range spec.PeerAddrs {
						peers = append(peers, torrent.PeerInfo{Addr: torrent.StringAddr(addr), Source: torrent.PeerSourceDirect, Trusted: true})
					}
					t.AddPeers(peers)
				}
				for _, index := range badPieceIndexes {
					t.Piece(index).SetPriority(torrent.PiecePriorityNow)
				}
				it.noSeedApplied = false
				it.storageReady = false
			}
		}
		e.mu.Unlock()
		e.vwg.Done()
	}()

	select {
	case <-verifyCtx.Done():
		return result, verifyCtx.Err()
	case <-t.Closed():
		return result, errors.New("torrent closed during verification")
	case <-t.GotInfo():
	}
	if t.Info() == nil {
		return result, errors.New("torrent metadata unavailable")
	}

	e.mu.RLock()
	if current, exists := e.items[h]; !exists || current != it || it.t != t {
		e.mu.RUnlock()
		return result, errors.New("download changed during verification")
	}
	length := effectiveLength(it)
	done := t.BytesCompleted()
	excluded := append([]int(nil), it.excluded...)
	e.mu.RUnlock()
	if length <= 0 || done < length {
		return result, ErrVerificationIncomplete
	}

	desired := make([]bool, int(t.NumPieces()))
	excludedSet := make(map[int]bool, len(excluded))
	for _, index := range excluded {
		excludedSet[index] = true
	}
	for fileIndex, file := range t.Files() {
		if excludedSet[fileIndex] {
			continue
		}
		for pieceIndex := file.BeginPieceIndex(); pieceIndex < file.EndPieceIndex(); pieceIndex++ {
			desired[pieceIndex] = true
		}
	}
	var pieces []int
	for i := 0; i < int(t.NumPieces()); i++ {
		if !desired[i] {
			continue
		}
		state := t.PieceState(i)
		if !state.Complete || state.Hashing || state.QueuedForHash || state.Marking {
			return result, ErrVerificationIncomplete
		}
		pieces = append(pieces, i)
	}
	if len(pieces) == 0 {
		return result, ErrVerificationIncomplete
	}

	checked, bad, err := verifyTorrentPieces(verifyCtx, t, pieces)
	result.CheckedPieces = checked
	result.BadPieces = len(bad)
	if len(bad) > 0 {
		result.NeedsRepair = true
		badPieceIndexes = bad
	}
	if err != nil {
		return result, err
	}

	e.mu.RLock()
	if current, exists := e.items[h]; exists && current == it && it.t == t {
		length = effectiveLength(it)
		done = t.BytesCompleted()
	}
	e.mu.RUnlock()
	if length > 0 && done < length {
		result.NeedsRepair = true
	}
	return result, nil
}

// verifyTorrentPieces verifies pieces using a single SubscribePieceStateChanges
// subscription (avoiding per-piece subscription churn while preventing anacrolix's
// upstream MarkComplete/MarkNotComplete part-file promotion race when multiple
// pieces of the same file are verified concurrently).
func verifyTorrentPieces(ctx context.Context, t *torrent.Torrent, pieces []int) (checked int, bad []int, err error) {
	sub := t.SubscribePieceStateChanges()
	defer sub.Close()

	for _, idx := range pieces {
		if err := t.Piece(idx).VerifyDataContext(ctx); err != nil {
			return checked, bad, fmt.Errorf("verify piece %d: %w", idx, err)
		}
		st := t.PieceState(idx)
		for st.Hashing || st.QueuedForHash || st.Marking {
			select {
			case <-ctx.Done():
				return checked, bad, ctx.Err()
			case <-t.Closed():
				return checked, bad, errors.New("torrent closed")
			case change, ok := <-sub.Values:
				if !ok {
					return checked, bad, errors.New("piece-state subscription closed")
				}
				if change.Index == idx {
					st = change.PieceState
				}
			}
		}
		checked++
		if !st.Complete {
			bad = append(bad, idx)
		}
	}
	return checked, bad, nil
}

func (e *Engine) maxTorrentConnections() int {
	if e.cfg.MaxConnections > 0 {
		return e.cfg.MaxConnections
	}
	return 50
}

// safeDataPath resolves a torrent's data path under dir, refusing anything that
// escapes it. A torrent's name is untrusted metadata: without this a crafted
// name like "../../x" would let delete-data RemoveAll a path outside the
// download directory (and "." would target the whole directory).
func safeDataPath(dir, name string) (string, bool) {
	if dir == "" || strings.TrimSpace(name) == "" {
		return "", false
	}
	base, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
	joined := filepath.Join(base, name)
	rel, err := filepath.Rel(base, joined)
	if err != nil || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return joined, true
}

func safePathWithin(dir, path string) bool {
	if dir == "" || path == "" {
		return false
	}
	base, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	target, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(base, target)
	return err == nil && rel != "." && rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel)
}

// Magnet returns the resume key for a tracked download: the magnet URI for a
// torrent, or the https URL for a direct download.
func (e *Engine) Magnet(h metainfo.Hash) string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if it, ok := e.items[h]; ok {
		return it.magnet
	}
	if d, ok := e.direct[h]; ok {
		return d.url
	}
	return ""
}

// Counts returns lightweight active (downloading/fetching/verifying) and
// seeding transfer counts without calling Torrent.Stats() or PieceStateRuns().
func (e *Engine) Counts() (active, seeding int) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, it := range e.items {
		if it.paused || it.t == nil || it.preview {
			continue
		}
		if it.verifying {
			active++
			continue
		}
		if it.t.Info() == nil {
			active++
			continue
		}
		complete := (len(it.excluded) == 0 && it.t.Complete().Bool()) || it.storageReady
		if complete {
			if it.seeding {
				seeding++
			}
		} else {
			active++
		}
	}
	for _, d := range e.direct {
		if d.state == StateDownloading || d.state == StateVerifying {
			active++
		}
	}
	return active, seeding
}

// Snapshots samples progress for every tracked torrent. Call it on a tick;
// each call feeds the speed estimator.
func (e *Engine) Snapshots() []Snapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	out := make([]Snapshot, 0, len(e.items)+len(e.direct))
	for h, it := range e.items {
		out = append(out, e.snapshot(h, it, now))
	}
	for h, d := range e.direct {
		out = append(out, e.directSnapshot(h, d, now))
	}
	return out
}

func (e *Engine) Snapshot(h metainfo.Hash) (Snapshot, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	if it, ok := e.items[h]; ok {
		return e.snapshot(h, it, now), true
	}
	if d, ok := e.direct[h]; ok {
		return e.directSnapshot(h, d, now), true
	}
	return Snapshot{}, false
}

func (e *Engine) MetadataDiscovery(h metainfo.Hash) (MetadataStatus, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	it, ok := e.items[h]
	if !ok || it.t == nil {
		return MetadataStatus{}, false
	}
	stats := it.t.Stats()
	status := MetadataStatus{
		Source: it.metadataSource, PeersActive: stats.ActivePeers, PeersTotal: stats.TotalPeers,
		Trackers: it.trackerCount, DHTEnabled: !e.strictProxy, ProxyStrict: e.strictProxy,
	}
	if it.t.Info() == nil && !it.metadataStart.IsZero() {
		status.Waiting = time.Since(it.metadataStart)
	}
	return status, true
}

func (e *Engine) snapshot(h metainfo.Hash, it *item, now time.Time) Snapshot {
	name := displayName(it)
	if name != "?" {
		it.name = name
		if it.dataPath == "" {
			it.dataPath = torrentDataPath(it)
		}
	}
	s := Snapshot{
		Hash: h, Magnet: it.magnet, Name: name, DownloadDir: it.downloadDir,
		DataPath: it.dataPath, Seed: it.seeding,
		Metadata: MetadataStatus{
			Source: it.metadataSource, Trackers: it.trackerCount,
			DHTEnabled: !e.strictProxy, ProxyStrict: e.strictProxy,
		},
	}

	if it.paused || it.t == nil {
		s.State = StatePaused
		s.BytesCompleted = it.done
		s.Length = it.length
		return s
	}

	t := it.t
	s.BytesCompleted = effectiveBytesCompleted(it, t)
	s.Length = effectiveLength(it)
	stats := t.Stats()
	s.PeersActive = stats.ActivePeers
	s.PeersTotal = stats.TotalPeers
	s.Seeders = stats.ConnectedSeeders
	s.Metadata.PeersActive = stats.ActivePeers
	s.Metadata.PeersTotal = stats.TotalPeers
	if t.Info() == nil && !it.metadataStart.IsZero() {
		s.Metadata.Waiting = now.Sub(it.metadataStart)
	}

	it.samples.pushRateLimited(sample{at: now, bytes: stats.BytesReadUsefulData.Int64()})
	it.uploadSamples.pushRateLimited(sample{at: now, bytes: stats.BytesWrittenData.Int64()})
	s.SpeedBps = it.samples.speedBps()
	s.UploadSpeedBps = it.uploadSamples.speedBps()
	if it.verifying {
		s.State = StateVerifying
		s.Note = "checking completed pieces"
		return s
	}

	switch {
	case t.Info() == nil:
		s.State = StateFetchingMeta
		s.Note = s.Metadata.Summary()
	case it.preview:
		s.State = StatePreviewing
	case s.Length > 0 && s.BytesCompleted >= s.Length && itemStorageReady(it, t):
		if it.seeding {
			s.State = StateSeeding
		} else {
			s.State = StateDone
			// A non-seeding item must actually stop uploading once complete.
			// The client-wide Seed default keeps a finished torrent seeding, so
			// drop its connections here the first time we observe completion.
			// Idempotent via noSeedApplied; SetSeeding manages the flag when the
			// user toggles seeding back on.
			if !it.noSeedApplied && it.t != nil {
				it.t.SetMaxEstablishedConns(0)
				it.noSeedApplied = true
			}
		}
	default:
		it.storageReady = false
		s.State = StateDownloading
		if s.SpeedBps > 0 {
			remaining := float64(s.Length - s.BytesCompleted)
			s.ETA = time.Duration(remaining / s.SpeedBps * float64(time.Second))
		}
	}
	return s
}

// itemStorageReady avoids calling t.PieceStateRuns() at 2Hz forever. For full
// downloads it uses the O(1) atomic t.Complete().Bool(); once marking settles
// on the completion transition it caches storageReady=true until reset.
func itemStorageReady(it *item, t *torrent.Torrent) bool {
	if len(it.excluded) == 0 && !t.Complete().Bool() {
		it.storageReady = false
		return false
	}
	if it.storageReady {
		return true
	}
	if !torrentStorageReady(t) {
		return false
	}
	it.storageReady = true
	return true
}

func torrentStorageReady(t *torrent.Torrent) bool {
	for _, run := range t.PieceStateRuns() {
		if run.Marking || run.Hashing || run.QueuedForHash {
			return false
		}
	}
	return true
}

// ListenPort is the port the torrent client actually bound, which differs from
// cfg.ListenPort whenever that is 0 (pick any free port).
func (e *Engine) ListenPort() int { return e.client.LocalPort() }

// Close shuts the client down gracefully, persisting DHT nodes, flushing piece
// completion bitsets, and stopping direct downloads (their .part files resume
// on next start).
func (e *Engine) Close() {
	e.closeOnce.Do(func() {
		e.mu.Lock()
		e.closing = true
		for _, d := range e.direct {
			if d.cancel != nil {
				d.cancel()
				d.cancel = nil
			}
			if d.verifyCancel != nil {
				d.verifyCancel()
			}
		}
		for _, it := range e.items {
			if it.verifyCancel != nil {
				it.verifyCancel()
			}
		}
		e.mu.Unlock()

		if e.closeCh != nil {
			close(e.closeCh)
		}
		e.dwg.Wait()
		e.vwg.Wait()
		e.dhtWG.Wait()

		if !e.strictProxy {
			saveDHTState(e.cfg.PieceCompletionDir(), e.client, e.dhtNodeID, e.hasDHTNodeID)
		}

		e.client.Close()
		<-e.client.Closed()
		e.mwg.Wait()
		e.pcClose()
		if e.lock != nil {
			e.lock.Close()
		}
	})
}

func effectiveBytesCompleted(it *item, t *torrent.Torrent) int64 {
	if t == nil || t.Info() == nil {
		return 0
	}
	if len(it.excluded) == 0 {
		return t.BytesCompleted()
	}
	excl := make(map[int]struct{}, len(it.excluded))
	for _, idx := range it.excluded {
		excl[idx] = struct{}{}
	}
	var sum int64
	for i, f := range t.Files() {
		if _, skip := excl[i]; skip {
			continue
		}
		sum += f.BytesCompleted()
	}
	return sum
}

func displayName(it *item) string {
	if it.t != nil {
		if n := it.t.Name(); n != "" {
			return n
		}
	}
	if it.name != "" {
		return it.name
	}
	return "?"
}

func torrentDataPath(it *item) string {
	name := displayName(it)
	if name == "" || name == "?" {
		return ""
	}
	if p, ok := safeDataPath(it.downloadDir, name); ok {
		return p
	}
	return ""
}

func torrentLength(t *torrent.Torrent) int64 {
	if t.Info() == nil {
		return 0
	}
	return t.Length()
}

// effectiveLength is the selected-bytes total for a partial download, or the
// full torrent length when nothing is excluded yet.
func effectiveLength(it *item) int64 {
	if it.selectedBytes > 0 {
		return it.selectedBytes
	}
	return torrentLength(it.t)
}
