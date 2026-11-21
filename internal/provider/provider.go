// Package provider defines the torrent search provider contract and implementations.
package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
)

// ErrBlocked marks a provider rejected by an anti-bot layer (e.g. Cloudflare).
// The aggregator does not retry it.
var ErrBlocked = errors.New("blocked by site protection")

// maxResponseBytes caps any single provider response. Search results are
// always small (a few hundred KB); this guards against OOM from a broken or
// hostile endpoint streaming an unbounded body. Var (not const) so tests can
// lower it.
var maxResponseBytes int64 = 32 << 20 // 32 MiB

type Result struct {
	Title            string
	Size             string // human string as scraped
	SizeBytes        int64
	Seeders          int
	Leechers         int
	SeedersUnknown   bool // missing/invalid source count; distinct from a reported zero
	LeechersUnknown  bool
	Observations     []SwarmObservation
	Magnet           string   // empty when only a detail page is known
	InfoHashHex      string   // 40-char lowercase hex v1 or 64-char hex v2, populated at parse time
	CachedTrackers   []string // optional cached tracker list so Trackers() avoids parsing Magnet
	TrackerCount     int      // fast O(1) count of trackers
	DetailURL        string   // set by providers that resolve magnets lazily
	TorrentURL       string   // .torrent enclosure/download URL (Torznab/Prowlarr/Jackett/Nyaa)
	UploadedAt       time.Time
	VerifiedSeeders  int
	VerifiedLeechers int
	SeedersVerified  bool
	Provider         string
	Trusted          bool // provider flagged this as a trusted/verified release
	CategoryConflict bool
	Category         string   // provider's category label when known (e.g. "Movies", "XXX")
	AlsoOn           []string // other providers that listed this same infohash (see Merge)
}

// SanitizeResult bounds and strips terminal control sequences from text that
// came from a remote index. URLs and magnets stay byte-for-byte intact; only
// fields rendered in the terminal are normalized.
func SanitizeResult(r Result) Result {
	r.Title = SanitizeDisplayText(r.Title, 512)
	r.Size = SanitizeDisplayText(r.Size, 64)
	r.Provider = SanitizeDisplayText(r.Provider, 80)
	r.Category = SanitizeDisplayText(r.Category, 120)
	r.AlsoOn = sanitizeDisplayList(r.AlsoOn, 64, 80)
	observations := r.Observations
	if len(observations) > 64 {
		observations = observations[:64]
	}
	r.Observations = append([]SwarmObservation(nil), observations...)
	for i := range r.Observations {
		r.Observations[i].Provider = SanitizeDisplayText(r.Observations[i].Provider, 80)
	}
	return r
}

// SanitizeDisplayText makes untrusted catalog text inert in a terminal. It
// removes C0/C1 and bidirectional formatting controls, collapses whitespace,
// and applies a rune bound so one remote field cannot dominate rendering.
func SanitizeDisplayText(raw string, limit int) string {
	clean := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || isBidiControl(r) {
			return ' '
		}
		return r
	}, raw)
	clean = strings.Join(strings.Fields(clean), " ")
	runes := []rune(clean)
	if limit > 0 && len(runes) > limit {
		clean = string(runes[:limit])
	}
	return clean
}

func sanitizeDisplayList(values []string, maxItems, maxRunes int) []string {
	if len(values) > maxItems {
		values = values[:maxItems]
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value = SanitizeDisplayText(value, maxRunes); value != "" {
			out = append(out, value)
		}
	}
	return out
}

func isBidiControl(r rune) bool {
	return r == '\u200e' || r == '\u200f' ||
		(r >= '\u202a' && r <= '\u202e') ||
		(r >= '\u2066' && r <= '\u2069')
}

// Key identifies a result for deduplication across retries.
func (r Result) Key() string {
	if r.InfoHashHex != "" {
		return r.Provider + "|" + r.InfoHashHex
	}
	if r.Magnet != "" {
		return r.Provider + "|" + r.Magnet
	}
	if r.DetailURL != "" {
		return r.Provider + "|" + r.DetailURL
	}
	return r.Provider + "|" + r.TorrentURL
}

// Provider streams search results onto out. Implementations must respect ctx,
// must NOT close out (the aggregator owns it), and return the first fatal
// error (nil on success, even with zero results).
type Provider interface {
	Name() string
	Search(ctx context.Context, query string, out chan<- Result) error
}

func DisplayName(p Provider) string {
	name := SanitizeDisplayText(p.Name(), 80)
	if name == "" {
		return "provider"
	}
	return name
}

// MagnetResolver is implemented by providers whose results carry only a
// DetailURL; the magnet is fetched on demand when the user selects the row.
type MagnetResolver interface {
	ResolveMagnet(ctx context.Context, r Result) (string, error)
}

// dnsCache provides a lightweight 5-minute TTL in-process DNS cache for direct
// (non-proxied) provider dials so repeated searches skip redundant resolver
// round-trips.
const dnsCacheTTL = 5 * time.Minute

type dnsCacheEntry struct {
	ips       []string
	expiresAt time.Time
}

type hostDNSCache struct {
	mu      sync.RWMutex
	entries map[string]dnsCacheEntry
	dialer  *net.Dialer
}

func newHostDNSCache(dialer *net.Dialer) *hostDNSCache {
	return &hostDNSCache{
		entries: make(map[string]dnsCacheEntry, 32),
		dialer:  dialer,
	}
}

func (c *hostDNSCache) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || net.ParseIP(host) != nil || strings.EqualFold(host, "localhost") {
		return c.dialer.DialContext(ctx, network, addr)
	}

	now := time.Now()
	c.mu.RLock()
	entry, ok := c.entries[host]
	c.mu.RUnlock()

	if ok && now.Before(entry.expiresAt) && len(entry.ips) > 0 {
		for _, ip := range entry.ips {
			conn, dialErr := c.dialer.DialContext(ctx, network, net.JoinHostPort(ip, port))
			if dialErr == nil {
				return conn, nil
			}
			if ctx.Err() != nil {
				return nil, dialErr
			}
		}
		// Cached IP failed: invalidate and fall back to fresh resolution.
		c.mu.Lock()
		delete(c.entries, host)
		c.mu.Unlock()
	}

	lookupCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	addrs, lookupErr := net.DefaultResolver.LookupIPAddr(lookupCtx, host)
	cancel()
	if lookupErr != nil || len(addrs) == 0 {
		return c.dialer.DialContext(ctx, network, addr)
	}

	ips := make([]string, 0, len(addrs))
	for _, a := range addrs {
		ips = append(ips, a.IP.String())
	}
	c.mu.Lock()
	if len(c.entries) >= 256 {
		for k, v := range c.entries {
			if !now.Before(v.expiresAt) {
				delete(c.entries, k)
			}
		}
	}
	c.entries[host] = dnsCacheEntry{ips: ips, expiresAt: now.Add(dnsCacheTTL)}
	c.mu.Unlock()

	var lastErr error
	for _, ip := range ips {
		conn, dialErr := c.dialer.DialContext(ctx, network, net.JoinHostPort(ip, port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
		if ctx.Err() != nil {
			return nil, dialErr
		}
	}
	return nil, lastErr
}

var defaultDNSCache = newHostDNSCache(&net.Dialer{
	Timeout:   2500 * time.Millisecond,
	KeepAlive: 30 * time.Second,
})

// DefaultTransport is tuned for fast parallel provider scraping with HTTP/2,
// connection reuse, tight dial/TLS/header timeouts, and cached DNS lookups.
var DefaultTransport = &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	DialContext:           defaultDNSCache.dialContext,
	ForceAttemptHTTP2:     true,
	MaxIdleConns:          128,
	MaxIdleConnsPerHost:   16,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   3 * time.Second,
	ResponseHeaderTimeout: 5 * time.Second,
	ExpectContinueTimeout: 1 * time.Second,
}

// DefaultClient is shared by all providers: a tuned shared transport, bounded
// timeout, and redirect cap so a redirect loop can't hang or spin forever.
var DefaultClient = &http.Client{
	Transport: DefaultTransport,
	Timeout:   25 * time.Second,
	CheckRedirect: func(_ *http.Request, via []*http.Request) error {
		if len(via) >= 6 {
			return errors.New("stopped after 6 redirects")
		}
		return nil
	},
}

// DrainAndClose reads up to 8 KiB of remaining response bytes before closing rc
// so HTTP/1.1 keep-alive and HTTP/2 connections can be returned to the pool
// instead of torn down.
func DrainAndClose(rc io.ReadCloser) {
	if rc == nil {
		return
	}
	_, _ = io.CopyN(io.Discard, rc, 8<<10)
	_ = rc.Close()
}

// PrewarmConnections warms DNS, TCP, and TLS/HTTP2 sessions for the unique
// origins in urls in parallel. Errors are ignored; callers typically run this
// in a background goroutine on startup.
func PrewarmConnections(ctx context.Context, urls []string, client *http.Client) {
	if client == nil {
		client = DefaultClient
	}
	origins := make([]string, 0, len(urls))
	seen := make(map[string]struct{}, len(urls))
	for _, raw := range urls {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			continue
		}
		origin := u.Scheme + "://" + u.Host
		if _, ok := seen[origin]; ok {
			continue
		}
		seen[origin] = struct{}{}
		origins = append(origins, origin)
	}
	if len(origins) == 0 {
		return
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 6)
	for _, origin := range origins {
		wg.Add(1)
		go func(target string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(reqCtx, http.MethodHead, target, nil)
			if err != nil {
				return
			}
			req.Header.Set("User-Agent", userAgent)
			resp, err := client.Do(req)
			if err != nil {
				return
			}
			DrainAndClose(resp.Body)
		}(origin)
	}
	wg.Wait()
}

// limitedBody wraps a response body so reads stop at maxResponseBytes while
// still closing the underlying connection.
type limitedBody struct {
	io.Reader
	io.Closer
}

func capBody(resp *http.Response) {
	resp.Body = limitedBody{io.LimitReader(resp.Body, maxResponseBytes), resp.Body}
}

const userAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"

// fetch GETs url with browser-like headers and checks the status code.
// Callers must close (preferably via DrainAndClose) the response body on success.
func fetch(ctx context.Context, client *http.Client, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusServiceUnavailable {
		DrainAndClose(resp.Body)
		return nil, fmt.Errorf("%s: %w", url, ErrBlocked)
	}
	if resp.StatusCode != http.StatusOK {
		DrainAndClose(resp.Body)
		return nil, fmt.Errorf("%s: unexpected status %d", url, resp.StatusCode)
	}
	capBody(resp)
	return resp, nil
}

// emit sends r without deadlocking against a cancelled consumer.
func emit(ctx context.Context, out chan<- Result, r Result) error {
	r = r.WithObservation(time.Now())
	select {
	case out <- r:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// matchesQuery reports whether title contains every whitespace-separated
// token of query, case-insensitively. Used by providers (EZTV) that return
// unrelated listings for unknown queries.
func matchesQuery(title, query string) bool {
	lt := strings.ToLower(title)
	for _, tok := range strings.Fields(strings.ToLower(query)) {
		if !strings.Contains(lt, tok) {
			return false
		}
	}
	return true
}
