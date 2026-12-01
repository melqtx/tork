package engine

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"github.com/melqtx/tork/internal/config"
)

func TestFreshEngineSkipsBoltDB(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.LoadFrom(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DownloadDir = filepath.Join(dir, "dl")
	if err := os.MkdirAll(cfg.DownloadDir, 0o755); err != nil {
		t.Fatal(err)
	}

	eng, err := New(cfg)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer eng.Close()

	boltPath := filepath.Join(cfg.PieceCompletionDir(), ".torrent.bolt.db")
	if _, err := os.Stat(boltPath); !os.IsNotExist(err) {
		t.Fatalf("fresh engine created legacy .torrent.bolt.db; want BoltDB-free startup")
	}

	// Second concurrent engine on same dir must still fail cleanly with lock error.
	if _, lockErr := New(cfg); lockErr == nil || !strings.Contains(lockErr.Error(), "piece database is locked") {
		t.Fatalf("expected concurrent lock error, got %v", lockErr)
	}
}

func TestLiveLimitsAndInvalidInterfaceFailClosed(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.LoadFrom(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DownloadDir = filepath.Join(dir, "dl")
	if err := os.MkdirAll(cfg.DownloadDir, 0o755); err != nil {
		t.Fatal(err)
	}

	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	eng.SetLimits(10<<20, 2<<20)
	dl, ul := eng.Limits()
	if dl != 10<<20 || ul != 2<<20 {
		t.Fatalf("Limits() = (%d, %d), want (%d, %d)", dl, ul, 10<<20, 2<<20)
	}
	eng.SetLimits(0, 0)
	dl, ul = eng.Limits()
	if dl != 0 || ul != 0 {
		t.Fatalf("cleared Limits() = (%d, %d), want (0, 0)", dl, ul)
	}
	eng.Close()

	// Non-existent VPN interface must fail closed rather than leaking traffic.
	cfg.TorrentInterface = "tork_nonexistent_vpn_if0"
	if _, err := New(cfg); err == nil {
		t.Fatal("expected invalid torrent_interface to fail closed, got nil error")
	}
}

func TestLoopbackSwarmThroughput(t *testing.T) {
	seedDir := t.TempDir()
	leechDir := t.TempDir()

	// Create an 8 MiB deterministic payload and seed it over localhost.
	const payloadBytes = 8 << 20
	payload := bytes.Repeat([]byte("tork-speed-benchmark-0123456789!"), payloadBytes/32)
	seedFile := filepath.Join(seedDir, "payload.bin")
	if err := os.WriteFile(seedFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	info := metainfo.Info{PieceLength: 256 << 10}
	if err := info.BuildFromFilePath(seedFile); err != nil {
		t.Fatal(err)
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	mi := &metainfo.MetaInfo{InfoBytes: infoBytes}
	ih := mi.HashInfoBytes()

	seedCC := torrent.NewDefaultClientConfig()
	seedCC.DataDir = seedDir
	seedCC.Seed = true
	seedCC.NoDHT = true
	seedCC.DisableTrackers = true
	seedCC.DisablePEX = true
	seedCC.NoDefaultPortForwarding = true
	seedCC.ListenPort = 0
	seedCC.DefaultStorage = storage.NewFile(seedDir)

	seeder, err := torrent.NewClient(seedCC)
	if err != nil {
		t.Fatal(err)
	}
	defer seeder.Close()

	seedTor, err := seeder.AddTorrent(mi)
	if err != nil {
		t.Fatal(err)
	}
	<-seedTor.GotInfo()

	for _, mode := range []string{"file", "mmap"} {
		if mode == "mmap" && runtime.GOOS == "windows" {
			continue
		}
		t.Run(mode, func(t *testing.T) {
			cfgDir := t.TempDir()
			cfg, err := config.LoadFrom(cfgDir)
			if err != nil {
				t.Fatal(err)
			}
			cfg.DownloadDir = filepath.Join(leechDir, mode)
			cfg.StorageMode = mode
			if err := os.MkdirAll(cfg.DownloadDir, 0o755); err != nil {
				t.Fatal(err)
			}
			eng, err := New(cfg)
			if err != nil {
				t.Fatalf("engine.New(%s): %v", mode, err)
			}
			defer eng.Close()

			miPath := filepath.Join(cfgDir, "payload.torrent")
			f, err := os.Create(miPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := mi.Write(f); err != nil {
				f.Close()
				t.Fatal(err)
			}
			f.Close()

			h, _, _, _, err := eng.AddTorrentFileForPreview(miPath)
			if err != nil || h != ih {
				t.Fatalf("AddTorrentFileForPreview: h=%v err=%v", h, err)
			}
			lt, ok := eng.Torrent(h)
			if !ok {
				t.Fatal("missing live torrent")
			}
			lt.AddPeers([]torrent.PeerInfo{{
				Addr: tcpAddrPort(seeder.LocalPort()),
			}})

			start := time.Now()
			eng.StartDownload(h, nil)

			deadline := time.Now().Add(15 * time.Second)
			for lt.BytesCompleted() < payloadBytes {
				if time.Now().After(deadline) {
					t.Fatalf("timed out downloading %s: %d/%d", mode, lt.BytesCompleted(), payloadBytes)
				}
				time.Sleep(10 * time.Millisecond)
			}
			elapsed := time.Since(start)
			mbps := float64(payloadBytes) / (1 << 20) / elapsed.Seconds()
			t.Logf("loopback swarm [%s]: 8 MiB in %v (%.1f MiB/s)", mode, elapsed.Round(time.Millisecond), mbps)
		})
	}
}

type loopbackPeerAddr int

func tcpAddrPort(port int) loopbackPeerAddr { return loopbackPeerAddr(port) }

func (p loopbackPeerAddr) String() string {
	return "127.0.0.1:" + string(itoa(int(p)))
}

func itoa(n int) []byte {
	if n == 0 {
		return []byte{'0'}
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return buf[i:]
}
