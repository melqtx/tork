package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"

	"github.com/melqtx/tork/internal/intake"
)

const metaCacheRaceTimeout = 5 * time.Second

// torrentCacheURLTemplates are public HTTPS .torrent caches raced in parallel
// with BEP-9 + DHT on magnet cache misses. Package-level var so tests can mock
// or override endpoints cleanly.
var torrentCacheURLTemplates = []string{
	"https://itorrents.org/torrent/%s.torrent",
	"https://btcache.me/torrent/%s",
}

// fetchTorrentFromCaches races hedged HTTPS GETs against torrentCacheURLTemplates
// for want, caps each body at 16 MiB, and strictly verifies mi.HashInfoBytes() == want
// and Info dictionary validity before returning the first valid winner.
func fetchTorrentFromCaches(ctx context.Context, client *http.Client, want metainfo.Hash) (*metainfo.MetaInfo, error) {
	templates := torrentCacheURLTemplates
	if len(templates) == 0 || want.IsZero() {
		return nil, errors.New("no torrent caches configured")
	}
	if client == nil {
		client = torrentClient
	}
	raceCtx, cancel := context.WithTimeout(ctx, metaCacheRaceTimeout)
	defer cancel()

	upperHex := strings.ToUpper(want.HexString())
	type fetchResult struct {
		mi  *metainfo.MetaInfo
		err error
	}
	results := make(chan fetchResult, len(templates))
	var wg sync.WaitGroup
	for _, tmpl := range templates {
		targetURL := fmt.Sprintf(tmpl, upperHex)
		wg.Add(1)
		go func(u string) {
			defer wg.Done()
			mi, err := fetchVerifiedTorrentFromURL(raceCtx, client, u, want)
			results <- fetchResult{mi: mi, err: err}
		}(targetURL)
	}
	go func() {
		wg.Wait()
		close(results)
	}()

	var lastErr error
	for res := range results {
		if res.err == nil && res.mi != nil {
			cancel()
			return res.mi, nil
		}
		if res.err != nil {
			lastErr = res.err
		}
	}
	if lastErr == nil {
		lastErr = errors.New("torrent not found in public caches")
	}
	return nil, lastErr
}

func fetchVerifiedTorrentFromURL(ctx context.Context, client *http.Client, rawURL string, want metainfo.Hash) (*metainfo.MetaInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", directUserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: status %d", rawURL, resp.StatusCode)
	}
	if resp.ContentLength > intake.MaxTorrentBytes {
		return nil, fmt.Errorf("%s: torrent exceeds 16 MiB", rawURL)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, intake.MaxTorrentBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > intake.MaxTorrentBytes {
		return nil, fmt.Errorf("%s: torrent exceeds 16 MiB", rawURL)
	}
	mi, err := metainfo.Load(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if len(mi.InfoBytes) == 0 || mi.HashInfoBytes() != want {
		return nil, fmt.Errorf("%s: infohash mismatch", rawURL)
	}
	if _, err := mi.UnmarshalInfo(); err != nil {
		return nil, err
	}
	return mi, nil
}

// raceMetaCache runs verified HTTP .torrent cache lookup in parallel with
// BEP-9 + DHT on a magnet cache miss. If an HTTP cache responds first with a
// hash-verified metainfo, it injects InfoBytes directly into t.
func (e *Engine) raceMetaCache(t *torrent.Torrent, h metainfo.Hash) {
	if e.strictProxy || e.metainfo == nil || !e.metainfo.Enabled() || h.IsZero() {
		return
	}
	e.mwg.Add(1)
	go func() {
		defer e.mwg.Done()
		defer func() { _ = recover() }()

		raceCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stopWatch := make(chan struct{})
		defer close(stopWatch)
		go func() {
			select {
			case <-t.GotInfo():
				cancel()
			case <-t.Closed():
				cancel()
			case <-e.closeCh:
				cancel()
			case <-stopWatch:
			}
		}()

		mi, err := fetchTorrentFromCaches(raceCtx, e.torrentHTTP, h)
		if err != nil || mi == nil {
			return
		}
		if err := t.SetInfoBytes(mi.InfoBytes); err != nil {
			return
		}
		_ = e.metainfo.Store(*mi)
		e.mu.Lock()
		if it, ok := e.items[h]; ok && it.t == t {
			it.metadataCached = true
			if it.metadataSource == MetadataPeers {
				it.metadataSource = MetadataURL
			}
		}
		e.mu.Unlock()
	}()
}

// PrefetchMetadata fetches verified metainfo for magnet from public HTTPS
// torrent caches into metacache without starting a torrent download.
func (e *Engine) PrefetchMetadata(ctx context.Context, magnet string) {
	if e == nil || e.strictProxy || e.metainfo == nil || !e.metainfo.Enabled() {
		return
	}
	spec, err := torrent.TorrentSpecFromMagnetUri(magnet)
	if err != nil || spec.InfoHash.IsZero() {
		return
	}
	h := metainfo.Hash(spec.InfoHash)
	if _, ok := e.metainfo.Load(h); ok {
		return
	}

	e.prefetchMu.Lock()
	if e.prefetchInFlight == nil {
		e.prefetchInFlight = make(map[metainfo.Hash]struct{})
	}
	if _, busy := e.prefetchInFlight[h]; busy {
		e.prefetchMu.Unlock()
		return
	}
	e.prefetchInFlight[h] = struct{}{}
	e.prefetchMu.Unlock()
	defer func() {
		e.prefetchMu.Lock()
		delete(e.prefetchInFlight, h)
		e.prefetchMu.Unlock()
	}()

	if ctx == nil {
		ctx = context.Background()
	}
	mi, err := fetchTorrentFromCaches(ctx, e.torrentHTTP, h)
	if err != nil || mi == nil {
		return
	}
	_ = e.metainfo.Store(*mi)
}
