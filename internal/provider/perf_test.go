package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestExtractInfoHashHexZeroAllocsAndV2(t *testing.T) {
	lowerMagnet := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Ubuntu&tr=udp%3A%2F%2Ftracker.opentrackr.org%3A1337%2Fannounce"
	allocs := testing.AllocsPerRun(100, func() {
		if h := ExtractInfoHashHex(lowerMagnet); h != "0123456789abcdef0123456789abcdef01234567" {
			t.Fatalf("got %q", h)
		}
	})
	if allocs != 0 {
		t.Errorf("ExtractInfoHashHex allocated %.1f times for lowercase hex, want 0", allocs)
	}

	// CountMagnetTrackers should also be zero-alloc.
	allocs = testing.AllocsPerRun(100, func() {
		if n := CountMagnetTrackers(lowerMagnet); n != 1 {
			t.Fatalf("got %d trackers, want 1", n)
		}
	})
	if allocs != 0 {
		t.Errorf("CountMagnetTrackers allocated %.1f times, want 0", allocs)
	}

	// BitTorrent v2 64-char hex infohash.
	v2Hash := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	v2Magnet := "magnet:?xt=urn:btmh:1220" + strings.ToUpper(v2Hash) + "&dn=v2"
	if got := ExtractInfoHashHex(v2Magnet); got != v2Hash {
		t.Fatalf("v2 hash = %q, want %q", got, v2Hash)
	}
	if !IsValidInfoHashHex(v2Hash) {
		t.Fatal("IsValidInfoHashHex rejected valid v2 hash")
	}
	if IsValidInfoHashHex(strings.Repeat("0", 40)) {
		t.Fatal("IsValidInfoHashHex accepted all-zero hash")
	}
}

func TestMergeSwarmMedianConsensusAndVerifiedSeeders(t *testing.T) {
	at := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	hash := "0123456789abcdef0123456789abcdef01234567"
	mag := BuildMagnet(hash, "Release", nil)

	// 3 real indexers + 1 spoofed 9,999 mirror: median ignores the 9,999 outlier!
	r1 := Result{Provider: "tpb", Title: "Release 1080p", Magnet: mag, InfoHashHex: hash}.WithSwarm("45", "5").WithObservation(at)
	r2 := Result{Provider: "knaben", Title: "Release 1080p", Magnet: mag, InfoHashHex: hash}.WithSwarm("50", "8").WithObservation(at)
	r3 := Result{Provider: "yts", Title: "Release 1080p", Magnet: mag, InfoHashHex: hash}.WithSwarm("60", "10").WithObservation(at)
	spoof := Result{Provider: "spoof-mirror", Title: "Release 1080p", Magnet: mag, InfoHashHex: hash}.WithSwarm("9999", "1").WithObservation(at)

	merged := MergeAll([]Result{r1, r2, r3, spoof})
	if len(merged) != 1 {
		t.Fatalf("len = %d, want 1", len(merged))
	}
	if merged[0].Seeders >= 9999 || merged[0].Seeders < 45 || merged[0].Seeders > 60 {
		t.Fatalf("median consensus failed against spoofed outlier: got Seeders=%d", merged[0].Seeders)
	}

	// 3 observations where one is a spoofed 9,999 outlier also uses median.
	merged3 := MergeAll([]Result{r1, r2, spoof})
	if len(merged3) != 1 || merged3[0].Seeders != 50 {
		t.Fatalf("3-observation outlier median failed: got %+v, want Seeders=50", merged3)
	}

	// Live BEP 15 verified counts override scraped counts.
	verified := r1
	verified.SeedersVerified = true
	verified.VerifiedSeeders = 73
	verified.VerifiedLeechers = 9
	m2 := Merge(merged[0], verified)
	if !m2.SeedersVerified || m2.Seeders != 73 || m2.Leechers != 9 || m2.VerifiedSeeders != 73 {
		t.Fatalf("verified seeders did not override scraped consensus: %+v", m2)
	}
}

func TestYTSCleanQueryStripsTechTagsAndColons(t *testing.T) {
	cases := map[string]string{
		"Dune: Part Two 2160p REMUX HDR x265": "Dune Part Two",
		"Inception 1080p BluRay x264":         "Inception",
		"Spider-Man: No Way Home 720p WEB-DL": "Spider-Man No Way Home",
		"The Matrix HEVC":                     "The Matrix",
		"1080p":                               "1080p",
	}
	for in, want := range cases {
		if got := cleanYTSQuery(in); got != want {
			t.Errorf("cleanYTSQuery(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMirrorPoolHedgedRacingCancelsSlowPrimary(t *testing.T) {
	var slowCanceled atomic.Bool
	pool := NewMirrorPool("test-hedge")
	pool.persist = false
	pool.hedgeMin = 50 * time.Millisecond

	start := time.Now()
	val, winner, err := RaceMirrors(context.Background(), pool, []string{"http://slow.local", "http://fast.local"}, func(ctx context.Context, base string) (string, error) {
		if base == "http://slow.local" {
			select {
			case <-ctx.Done():
				slowCanceled.Store(true)
				return "", ctx.Err()
			case <-time.After(5 * time.Second):
				return "slow", nil
			}
		}
		return "fast-result", nil
	})
	elapsed := time.Since(start)
	if err != nil || val != "fast-result" || winner != "http://fast.local" {
		t.Fatalf("hedged race = (%q, %q, %v), want fast-result from fast.local", val, winner, err)
	}
	if elapsed > 500*time.Millisecond {
		t.Errorf("hedged race took %v, expected ~50ms", elapsed)
	}
	// Give canceled goroutine a brief moment to observe ctx.Done.
	deadline := time.Now().Add(200 * time.Millisecond)
	for !slowCanceled.Load() && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if !slowCanceled.Load() {
		t.Error("losing slow mirror goroutine was not cancelled")
	}
	if ord := pool.Ordered([]string{"http://slow.local", "http://fast.local"}); ord[0] != "http://fast.local" {
		t.Errorf("winner not promoted to front of MirrorPool: %v", ord)
	}
}

func TestResolveMagnetLRUCacheAvoidsRefetch(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Write([]byte(`<html><title>Detail</title><body><a href="magnet:?xt=urn:btih:deadbeefdeadbeefdeadbeefdeadbeefdeadbeef&amp;dn=Test">Magnet</a></body></html>`))
	}))
	defer srv.Close()

	p := NewX1337(srv.Client(), []string{srv.URL})
	res := Result{DetailURL: srv.URL + "/torrent/999/test/"}

	m1, err := p.ResolveMagnet(context.Background(), res)
	if err != nil || !strings.Contains(m1, "deadbeef") {
		t.Fatalf("first resolve failed: %q %v", m1, err)
	}
	m2, err := p.ResolveMagnet(context.Background(), res)
	if err != nil || m2 != m1 {
		t.Fatalf("second resolve failed: %q %v", m2, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 HTTP fetch with LRU cache hit on second call, got %d", calls.Load())
	}
}

func TestPrewarmConnectionsWarmsUniqueOrigins(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			t.Errorf("method = %s, want HEAD", r.Method)
		}
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	PrewarmConnections(context.Background(), []string{
		srv.URL + "/a",
		srv.URL + "/b",
		"not-a-url",
	}, srv.Client())
	if hits.Load() != 1 {
		t.Fatalf("expected 1 HEAD warmup for deduplicated origin, got %d", hits.Load())
	}
}
