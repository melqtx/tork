// Package automation implements watch-folder auto-queueing and RSS
// auto-downloader rules with zero idle overhead when unconfigured.
package automation

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/melqtx/tork/internal/config"
	"github.com/melqtx/tork/internal/provider"
)

// QueueFunc adds a discovered target (local .torrent path, magnet URI, or
// .torrent URL) with an optional category label.
type QueueFunc func(ctx context.Context, target, title, category string) error

// Runner owns the optional watch-folder and RSS auto-downloader loops.
type Runner struct {
	cfg      *config.Config
	client   *http.Client
	queue    QueueFunc
	seenPath string

	mu   sync.Mutex
	seen map[string]time.Time
}

// Start launches configured watch-folder and RSS goroutines. If neither
// watch_dir nor rss_rules is configured, it starts zero goroutines and returns
// a no-op stop function.
func Start(ctx context.Context, cfg *config.Config, queue QueueFunc) func() {
	if cfg == nil || queue == nil {
		return func() {}
	}
	watchDir := strings.TrimSpace(cfg.WatchDir)
	hasRSS := false
	for _, r := range cfg.RSSRules {
		if r.Enabled == nil || *r.Enabled {
			if strings.TrimSpace(r.URL) != "" {
				hasRSS = true
				break
			}
		}
	}
	if watchDir == "" && !hasRSS {
		return func() {}
	}

	rCtx, cancel := context.WithCancel(ctx)
	httpCl := cfg.ProxyHTTPClient()
	if httpCl == nil {
		httpCl = &http.Client{Timeout: 20 * time.Second}
	}
	r := &Runner{
		cfg:      cfg,
		client:   httpCl,
		queue:    queue,
		seenPath: filepath.Join(cfg.Dir(), "rss-seen.json"),
		seen:     make(map[string]time.Time),
	}
	r.loadSeen()

	var wg sync.WaitGroup
	if watchDir != "" {
		dir := expandHome(watchDir)
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.watchLoop(rCtx, dir)
		}()
	}
	if hasRSS {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.rssLoop(rCtx)
		}()
	}

	return func() {
		cancel()
		wg.Wait()
	}
}

func (r *Runner) watchLoop(ctx context.Context, dir string) {
	_ = r.ScanWatchDir(ctx, dir)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			_ = r.ScanWatchDir(ctx, dir)
		case <-ctx.Done():
			return
		}
	}
}

// ScanWatchDir processes any .torrent or .magnet files in dir, queueing each
// once and renaming successfully queued files to <file>.added.
func (r *Runner) ScanWatchDir(ctx context.Context, dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	queued := 0
	for _, ent := range entries {
		if ent.IsDir() || ent.Type()&os.ModeSymlink != 0 {
			continue
		}
		name := ent.Name()
		lower := strings.ToLower(name)
		full := filepath.Join(dir, name)
		if r.isSeen("watch:" + full) {
			continue
		}
		switch {
		case strings.HasSuffix(lower, ".torrent"):
			if err := r.queue(ctx, full, strings.TrimSuffix(name, filepath.Ext(name)), ""); err == nil {
				if os.Rename(full, full+".added") != nil {
					r.markSeen("watch:" + full)
				}
				queued++
			}
		case strings.HasSuffix(lower, ".magnet"):
			f, openErr := os.Open(full)
			if openErr != nil {
				continue
			}
			raw, readErr := io.ReadAll(io.LimitReader(f, 64<<10))
			_ = f.Close()
			if readErr != nil {
				continue
			}
			magnet := strings.TrimSpace(string(raw))
			if magnet == "" {
				continue
			}
			if err := r.queue(ctx, magnet, strings.TrimSuffix(name, filepath.Ext(name)), ""); err == nil {
				if os.Rename(full, full+".added") != nil {
					r.markSeen("watch:" + full)
				}
				queued++
			}
		}
	}
	return queued
}

type rssFeed struct {
	Channel struct {
		Items []rssItem `xml:"item"`
	} `xml:"channel"`
	Entries []atomEntry `xml:"entry"`
}

type rssItem struct {
	Title     string `xml:"title"`
	GUID      string `xml:"guid"`
	Link      string `xml:"link"`
	Enclosure struct {
		URL string `xml:"url,attr"`
	} `xml:"enclosure"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
	Type string `xml:"type,attr"`
}

type atomEntry struct {
	Title string     `xml:"title"`
	ID    string     `xml:"id"`
	Links []atomLink `xml:"link"`
}

func pickAtomLink(links []atomLink) string {
	var fallback string
	for _, l := range links {
		href := strings.TrimSpace(l.Href)
		if href == "" {
			continue
		}
		low := strings.ToLower(href)
		if strings.HasPrefix(low, "magnet:?") {
			return href
		}
		if strings.EqualFold(l.Rel, "enclosure") || strings.Contains(strings.ToLower(l.Type), "bittorrent") {
			return href
		}
		if fallback == "" && (strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://")) {
			fallback = href
		}
	}
	return fallback
}

func (r *Runner) rssLoop(ctx context.Context) {
	lastRun := make([]time.Time, len(r.cfg.RSSRules))
	runDue := func(now time.Time) {
		for i, rule := range r.cfg.RSSRules {
			if rule.Enabled != nil && !*rule.Enabled {
				continue
			}
			if strings.TrimSpace(rule.URL) == "" {
				continue
			}
			interval := time.Duration(rule.IntervalMinutes) * time.Minute
			if interval < time.Minute {
				interval = 30 * time.Minute
			}
			if !lastRun[i].IsZero() && now.Sub(lastRun[i]) < interval {
				continue
			}
			lastRun[i] = now
			_, _ = r.RunRSSRule(ctx, rule)
		}
	}

	runDue(time.Now())
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case now := <-ticker.C:
			runDue(now)
		case <-ctx.Done():
			return
		}
	}
}

// RunRSSRule fetches one RSS/Atom feed, matches titles against rule.Include
// and rule.Exclude, skips previously seen items, and queues new matches.
func (r *Runner) RunRSSRule(ctx context.Context, rule config.RSSRuleConfig) (int, error) {
	var incRe, excRe *regexp.Regexp
	var err error
	if s := strings.TrimSpace(rule.Include); s != "" {
		incRe, err = regexp.Compile("(?i)" + s)
		if err != nil {
			return 0, err
		}
	}
	if s := strings.TrimSpace(rule.Exclude); s != "" {
		excRe, err = regexp.Compile("(?i)" + s)
		if err != nil {
			return 0, err
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSpace(rule.URL), nil)
	if err != nil {
		return 0, err
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return 0, err
	}
	var feed rssFeed
	if err := xml.Unmarshal(body, &feed); err != nil {
		return 0, err
	}

	type cand struct {
		id     string
		title  string
		target string
	}
	var cands []cand
	for _, it := range feed.Channel.Items {
		target := pickFeedTarget(it.Enclosure.URL, it.Link)
		id := feedItemKey(target, it.GUID, it.Title)
		if target != "" {
			cands = append(cands, cand{id: id, title: strings.TrimSpace(it.Title), target: target})
		}
	}
	for _, e := range feed.Entries {
		target := pickFeedTarget(pickAtomLink(e.Links), "")
		id := feedItemKey(target, e.ID, e.Title)
		if target != "" {
			cands = append(cands, cand{id: id, title: strings.TrimSpace(e.Title), target: target})
		}
	}

	queued := 0
	dirty := false
	for _, c := range cands {
		if incRe != nil && !incRe.MatchString(c.title) {
			continue
		}
		if excRe != nil && excRe.MatchString(c.title) {
			continue
		}
		if r.isSeen(c.id) {
			continue
		}
		if err := r.queue(ctx, c.target, c.title, rule.Category); err == nil {
			r.markSeen(c.id)
			dirty = true
			queued++
		}
	}
	if dirty {
		r.saveSeen()
	}
	return queued, nil
}

func pickFeedTarget(a, b string) string {
	for _, raw := range []string{a, b} {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		low := strings.ToLower(s)
		if strings.HasPrefix(low, "magnet:?") || strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
			return s
		}
	}
	return ""
}

func feedItemKey(target, guid, title string) string {
	if h := provider.ExtractInfoHashHex(target); h != "" {
		return "ih:" + h
	}
	if g := strings.TrimSpace(guid); g != "" {
		return "guid:" + g
	}
	return "title:" + strings.ToLower(strings.TrimSpace(title))
}

func (r *Runner) isSeen(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.seen[key]
	return ok
}

const maxSeenEntries = 2048

func (r *Runner) markSeen(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen[key] = time.Now().UTC()
	if len(r.seen) > maxSeenEntries {
		cutoff := time.Now().UTC().Add(-90 * 24 * time.Hour)
		for k, ts := range r.seen {
			if ts.Before(cutoff) {
				delete(r.seen, k)
			}
		}
		// If still above cap, drop oldest entries until under cap.
		for len(r.seen) > maxSeenEntries {
			var oldestKey string
			var oldestTime time.Time
			for k, ts := range r.seen {
				if oldestKey == "" || ts.Before(oldestTime) {
					oldestKey, oldestTime = k, ts
				}
			}
			if oldestKey == "" {
				break
			}
			delete(r.seen, oldestKey)
		}
	}
}

func (r *Runner) loadSeen() {
	if r.seenPath == "" {
		return
	}
	data, err := os.ReadFile(r.seenPath)
	if err != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_ = json.Unmarshal(data, &r.seen)
}

func (r *Runner) saveSeen() {
	if r.seenPath == "" {
		return
	}
	r.mu.Lock()
	data, err := json.Marshal(r.seen)
	r.mu.Unlock()
	if err != nil {
		return
	}
	dir := filepath.Dir(r.seenPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".rss-seen-*")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpPath)
		}
	}()
	_ = tmp.Chmod(0o600)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return
	}
	if err := tmp.Close(); err != nil {
		return
	}
	if os.Rename(tmpPath, r.seenPath) == nil {
		ok = true
	}
}

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}
