package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var eztvTech = regexp.MustCompile(`(?i)(?:^|[ ._-]+)(?:s\d{1,2}(?:e\d{1,3})?|\d{1,2}x\d{1,3}|(?:2160|1080|720|576|480)p|web[ ._-]?(?:dl|rip)|hdtv|blu[ ._-]?ray|x26[45]|hevc)\b.*$`)
var eztvYear = regexp.MustCompile(`\s((?:19|20)\d{2})$`)
var eztvIMDb = regexp.MustCompile(`(?i)^tt(\d{7,10})$`)

const tvmazeCacheTTL = 24 * time.Hour

type tvmazeCacheEntry struct {
	IDs       []string  `json:"ids"`
	ExpiresAt time.Time `json:"expires_at"`
}

type tvmazeStore struct {
	mu       sync.Mutex
	loaded   bool
	entries  map[string]tvmazeCacheEntry
	saveOnce *time.Timer
}

var sharedTVMazeCache = &tvmazeStore{}

func (s *tvmazeStore) diskPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".tork", "tvmaze_cache.json")
}

func (s *tvmazeStore) ensureLoadedLocked() {
	if s.loaded {
		return
	}
	s.loaded = true
	s.entries = make(map[string]tvmazeCacheEntry, 64)
	p := s.diskPath()
	if p == "" {
		return
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return
	}
	var disk map[string]tvmazeCacheEntry
	if err := json.Unmarshal(raw, &disk); err != nil {
		return
	}
	now := time.Now()
	for k, v := range disk {
		if now.Before(v.ExpiresAt) {
			s.entries[k] = v
		}
	}
}

func (s *tvmazeStore) get(key string) ([]string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLoadedLocked()
	ent, ok := s.entries[key]
	if !ok || !time.Now().Before(ent.ExpiresAt) {
		if ok {
			delete(s.entries, key)
		}
		return nil, false
	}
	return append([]string(nil), ent.IDs...), true
}

func (s *tvmazeStore) put(lookupBase, key string, ids []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLoadedLocked()
	if len(s.entries) >= 512 {
		now := time.Now()
		for k, v := range s.entries {
			if !now.Before(v.ExpiresAt) {
				delete(s.entries, k)
			}
		}
	}
	s.entries[key] = tvmazeCacheEntry{
		IDs:       append([]string(nil), ids...),
		ExpiresAt: time.Now().Add(tvmazeCacheTTL),
	}
	if !isLoopbackURL(lookupBase) {
		s.scheduleSaveLocked()
	}
}

func (s *tvmazeStore) scheduleSaveLocked() {
	if s.diskPath() == "" {
		return
	}
	if s.saveOnce != nil {
		s.saveOnce.Reset(2 * time.Second)
		return
	}
	s.saveOnce = time.AfterFunc(2*time.Second, func() { s.flush() })
}

func (s *tvmazeStore) flush() {
	s.mu.Lock()
	p := s.diskPath()
	if p == "" || !s.loaded {
		s.mu.Unlock()
		return
	}
	now := time.Now()
	snap := make(map[string]tvmazeCacheEntry, len(s.entries))
	for k, v := range s.entries {
		if !strings.Contains(k, "127.0.0.1") && !strings.Contains(k, "localhost") && !strings.Contains(k, "[::1]") && now.Before(v.ExpiresAt) {
			snap[k] = v
		}
	}
	s.mu.Unlock()

	raw, err := json.Marshal(snap)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, p)
}

type eztvAPIResponse struct {
	Count    *int `json:"torrents_count"`
	Torrents []struct {
		Hash             string    `json:"hash"`
		Title            string    `json:"title"`
		Filename         string    `json:"filename"`
		Magnet           string    `json:"magnet_url"`
		Size             apiNumber `json:"size_bytes"`
		Seeds            apiNumber `json:"seeds"`
		Peers            apiNumber `json:"peers"`
		DateReleasedUnix apiNumber `json:"date_released_unix"`
	} `json:"torrents"`
}

// EZTV's API accepts IMDb IDs, not text search. Resolve the requested show
// first (cached in-memory + optional disk TTL cache), then fan out IMDb IDs
// concurrently and filter their releases. Page 2 is only fetched when page 1
// yields fewer than 10 matches.
func (e *EZTV) searchAPI(ctx context.Context, query string, out chan<- Result) error {
	query = strings.TrimSpace(query)
	filter := query
	name := strings.TrimSpace(eztvTech.ReplaceAllString(query, ""))
	name = strings.Join(strings.Fields(strings.NewReplacer(".", " ", "_", " ", "-", " ").Replace(name)), " ")
	year := ""
	if match := eztvYear.FindStringSubmatch(name); match != nil {
		year = match[1]
		name = strings.TrimSpace(eztvYear.ReplaceAllString(name, ""))
		filter = strings.TrimSpace(strings.Replace(filter, year, "", 1))
	}
	var ids []string
	if match := eztvIMDb.FindStringSubmatch(query); match != nil {
		ids = []string{match[1]}
		filter = ""
	} else if name != "" {
		var err error
		ids, err = e.lookupShows(ctx, name, year)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			// No TVmaze show matched: avoid redundant empty-hit probe to EZTV.
			return nil
		}
	}
	if len(ids) == 0 {
		ids = []string{""}
	}

	var (
		seenMu sync.Mutex
		seen   = make(map[string]struct{}, 64)
	)
	fetchID := func(fetchCtx context.Context, id string) error {
		matched := 0
		for page := 1; page <= 2; page++ {
			rows, total, err := e.apiPage(fetchCtx, id, page, 100)
			if err != nil {
				return err
			}
			for _, r := range rows {
				if !eztvMatchesQuery(r.Title, filter) {
					continue
				}
				h := r.InfoHash()
				seenMu.Lock()
				_, dup := seen[h]
				if !dup {
					seen[h] = struct{}{}
				}
				seenMu.Unlock()
				if dup {
					continue
				}
				if err := emit(fetchCtx, out, r); err != nil {
					return err
				}
				matched++
			}
			// Only fetch page 2 when page 1 had fewer than 10 matches and more pages exist.
			if id == "" || page*100 >= total || matched >= 10 {
				break
			}
		}
		return nil
	}

	if len(ids) == 1 {
		return fetchID(ctx, ids[0])
	}

	// Fan out all resolved IMDb IDs concurrently.
	errs := make([]error, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func(idx int, imdbID string) {
			defer wg.Done()
			errs[idx] = fetchID(ctx, imdbID)
		}(i, id)
	}
	wg.Wait()

	var firstErr error
	allFailed := true
	for _, err := range errs {
		if err == nil {
			allFailed = false
		} else if firstErr == nil {
			firstErr = err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if allFailed {
		return firstErr
	}
	return nil
}

func eztvMatchesQuery(title, query string) bool {
	normalize := strings.NewReplacer(".", " ", "_", " ", "-", " ")
	return matchesQuery(normalize.Replace(title), normalize.Replace(query))
}

func (e *EZTV) lookupShows(ctx context.Context, name, year string) ([]string, error) {
	cacheKey := e.lookupBase + "|" + strings.ToLower(name) + "|" + year
	if ids, ok := sharedTVMazeCache.get(cacheKey); ok {
		return ids, nil
	}

	resp, err := fetch(ctx, e.client, e.lookupBase+"/search/shows?q="+url.QueryEscape(name))
	if err != nil {
		return nil, err
	}
	defer DrainAndClose(resp.Body)

	var shows []struct {
		Show struct {
			Name      string `json:"name"`
			Premiered string `json:"premiered"`
			Externals struct {
				IMDb string `json:"imdb"`
			} `json:"externals"`
		} `json:"show"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&shows); err != nil {
		return nil, fmt.Errorf("eztv: show lookup: %w", ErrResponseFormat)
	}
	if shows == nil {
		return nil, ErrResponseFormat
	}
	var ids []string
	seen := map[string]bool{}
	for _, candidate := range shows {
		s := candidate.Show
		if !matchesQuery(s.Name, name) || year != "" && !strings.HasPrefix(s.Premiered, year+"-") {
			continue
		}
		match := eztvIMDb.FindStringSubmatch(s.Externals.IMDb)
		if match == nil || seen[match[1]] {
			continue
		}
		seen[match[1]] = true
		ids = append(ids, match[1])
		if len(ids) == 3 {
			break
		}
	}
	sharedTVMazeCache.put(e.lookupBase, cacheKey, ids)
	return ids, nil
}

func (e *EZTV) apiPage(ctx context.Context, id string, page, limit int) ([]Result, int, error) {
	q := url.Values{"limit": {fmt.Sprint(limit)}, "page": {fmt.Sprint(page)}}
	if id != "" {
		q.Set("imdb_id", id)
	}
	resp, err := fetch(ctx, e.client, e.apiBase+"/api/get-torrents?"+q.Encode())
	if err != nil {
		return nil, 0, err
	}
	defer DrainAndClose(resp.Body)

	var body eztvAPIResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, 0, ErrResponseFormat
	}
	if body.Count == nil || *body.Count < 0 {
		return nil, 0, ErrResponseFormat
	}
	if *body.Count > 0 && len(body.Torrents) == 0 {
		return nil, 0, ErrResponseFormat
	}
	rows := make([]Result, 0, len(body.Torrents))
	for _, t := range body.Torrents {
		title := strings.TrimSpace(t.Title)
		if title == "" {
			title = strings.TrimSpace(t.Filename)
		}
		if title == "" {
			continue
		}
		magnet := strings.TrimSpace(t.Magnet)
		hash := ExtractInfoHashHex(magnet)
		var trackers []string
		if hash == "" {
			hash = NormalizeInfoHashHex(strings.TrimSpace(t.Hash))
			if hash == "" {
				continue
			}
			magnet = BuildMagnet(hash, title, DefaultTrackers)
			trackers = DefaultTrackers
		} else {
			trackers = ExtractMagnetTrackers(magnet)
		}
		size := int64Default(string(t.Size))
		rows = append(rows, Result{
			Title:          title,
			Magnet:         magnet,
			InfoHashHex:    hash,
			CachedTrackers: trackers,
			TrackerCount:   len(trackers),
			Size:           humanSize(size),
			SizeBytes:      size,
			UploadedAt:     parseUploadTime(string(t.DateReleasedUnix)),
			Provider:       e.Name(),
			Category:       "TV",
		}.WithSwarm(string(t.Seeds), string(t.Peers)))
	}
	if len(body.Torrents) > 0 && len(rows) == 0 {
		return nil, 0, ErrResponseFormat
	}
	return rows, *body.Count, nil
}
