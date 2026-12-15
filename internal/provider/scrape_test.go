package provider

import (
	"context"
	"encoding/binary"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type mockUDPTracker struct {
	pc            net.PacketConn
	stats         map[[20]byte]ScrapeResult
	scrapeBatches atomic.Int32
	sendError     atomic.Bool
	dropAll       atomic.Bool
	wrongTxFirst  atomic.Bool
	done          chan struct{}
	wg            sync.WaitGroup
}

func startMockUDPTracker(t *testing.T, stats map[[20]byte]ScrapeResult) *mockUDPTracker {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := &mockUDPTracker{
		pc:    pc,
		stats: stats,
		done:  make(chan struct{}),
	}
	m.wg.Add(1)
	go m.serve()
	t.Cleanup(func() {
		close(m.done)
		_ = pc.Close()
		m.wg.Wait()
	})
	return m
}

func (m *mockUDPTracker) URL() string {
	return "udp://" + m.pc.LocalAddr().String() + "/announce"
}

func (m *mockUDPTracker) serve() {
	defer m.wg.Done()
	buf := make([]byte, 4096)
	const fixedConnID uint64 = 0x1122334455667788
	var sentWrong atomic.Bool

	for {
		n, addr, err := m.pc.ReadFrom(buf)
		if err != nil {
			return
		}
		if m.dropAll.Load() || n < 16 {
			continue
		}
		action := binary.BigEndian.Uint32(buf[8:12])
		txID := binary.BigEndian.Uint32(buf[12:16])

		if m.wrongTxFirst.Load() && sentWrong.CompareAndSwap(false, true) {
			// Send a bogus packet with wrong transaction ID first.
			var bogus [16]byte
			binary.BigEndian.PutUint32(bogus[0:4], action)
			binary.BigEndian.PutUint32(bogus[4:8], txID^0xdeadbeef)
			_, _ = m.pc.WriteTo(bogus[:], addr)
		}

		if m.sendError.Load() {
			resp := make([]byte, 8+len("rate limited"))
			binary.BigEndian.PutUint32(resp[0:4], bep15ActionError)
			binary.BigEndian.PutUint32(resp[4:8], txID)
			copy(resp[8:], "rate limited")
			_, _ = m.pc.WriteTo(resp, addr)
			continue
		}

		switch action {
		case bep15ActionConnect:
			proto := binary.BigEndian.Uint64(buf[0:8])
			if proto != bep15ProtocolID {
				continue
			}
			var resp [16]byte
			binary.BigEndian.PutUint32(resp[0:4], bep15ActionConnect)
			binary.BigEndian.PutUint32(resp[4:8], txID)
			binary.BigEndian.PutUint64(resp[8:16], fixedConnID)
			_, _ = m.pc.WriteTo(resp[:], addr)

		case bep15ActionScrape:
			connID := binary.BigEndian.Uint64(buf[0:8])
			if connID != fixedConnID {
				continue
			}
			m.scrapeBatches.Add(1)
			count := (n - 16) / 20
			resp := make([]byte, 8+12*count)
			binary.BigEndian.PutUint32(resp[0:4], bep15ActionScrape)
			binary.BigEndian.PutUint32(resp[4:8], txID)
			for i := 0; i < count; i++ {
				var h [20]byte
				copy(h[:], buf[16+i*20:16+(i+1)*20])
				sr := m.stats[h]
				off := 8 + i*12
				binary.BigEndian.PutUint32(resp[off:off+4], uint32(sr.Seeders))
				binary.BigEndian.PutUint32(resp[off+4:off+8], uint32(sr.Completed))
				binary.BigEndian.PutUint32(resp[off+8:off+12], uint32(sr.Leechers))
			}
			_, _ = m.pc.WriteTo(resp, addr)
		}
	}
}

func TestScrapeTrackersBatchesUpTo74AndMergesBestCounts(t *testing.T) {
	// Generate 100 unique hashes (>74 -> forces 2 batches: 74 + 26).
	hashes := make([][20]byte, 100)
	stats1 := make(map[[20]byte]ScrapeResult, 100)
	stats2 := make(map[[20]byte]ScrapeResult, 100)
	for i := range hashes {
		hashes[i][0] = byte(i + 1)
		hashes[i][19] = 0xab
		stats1[hashes[i]] = ScrapeResult{Seeders: 10 + i, Leechers: 3, Completed: 50 + i}
		stats2[hashes[i]] = ScrapeResult{Seeders: 5, Leechers: 1, Completed: 20}
	}
	// Tracker 2 has higher seeders for hash[0].
	stats2[hashes[0]] = ScrapeResult{Seeders: 999, Leechers: 44, Completed: 2000}

	tr1 := startMockUDPTracker(t, stats1)
	tr1.wrongTxFirst.Store(true) // verify mismatched txID packets are skipped
	tr2 := startMockUDPTracker(t, stats2)

	got := ScrapeTrackers(context.Background(), hashes, []string{
		"https://ignored.example/announce", // non-UDP ignored
		tr1.URL(),
		tr2.URL(),
	})
	if len(got) != 100 {
		t.Fatalf("got %d scraped hashes, want 100", len(got))
	}
	if tr1.scrapeBatches.Load() != 2 {
		t.Fatalf("expected 2 UDP scrape batches (74 + 26), got %d", tr1.scrapeBatches.Load())
	}
	if got[hashes[0]].Seeders != 999 || got[hashes[0]].Leechers != 44 || got[hashes[0]].Completed != 2000 {
		t.Errorf("hash[0] = %+v, want best count from tr2 (999/44/2000)", got[hashes[0]])
	}
	if got[hashes[99]].Seeders != 109 || got[hashes[99]].Leechers != 3 {
		t.Errorf("hash[99] = %+v, want 109/3", got[hashes[99]])
	}
}

func TestScrapeTrackersToleratesDeadAndErrorTrackers(t *testing.T) {
	var h [20]byte
	h[0] = 0x42
	good := startMockUDPTracker(t, map[[20]byte]ScrapeResult{
		h: {Seeders: 77, Leechers: 12, Completed: 300},
	})
	errTracker := startMockUDPTracker(t, nil)
	errTracker.sendError.Store(true)
	deadTracker := startMockUDPTracker(t, nil)
	deadTracker.dropAll.Store(true)

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	got := ScrapeTrackers(ctx, [][20]byte{h}, []string{deadTracker.URL(), errTracker.URL(), good.URL()})
	if got[h].Seeders != 77 || got[h].Leechers != 12 {
		t.Fatalf("expected healthy tracker result despite dead/error peers, got %+v", got[h])
	}
}
