package webui

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Artwork holds cached cinema metadata for a movie or show title.
type Artwork struct {
	Title      string `json:"title,omitempty"`
	Year       string `json:"year,omitempty"`
	Poster     string `json:"poster,omitempty"`
	Background string `json:"background,omitempty"`
	Type       string `json:"type,omitempty"`
	IMDBID     string `json:"imdb_id,omitempty"`
}

type artworkCache struct {
	mu      sync.RWMutex
	entries map[string]artworkEntry
	client  *http.Client
}

type artworkEntry struct {
	art       Artwork
	expiresAt time.Time
}

func newArtworkCache(baseClient *http.Client) *artworkCache {
	var tr http.RoundTripper
	if baseClient != nil {
		tr = baseClient.Transport
	}
	return &artworkCache{
		entries: make(map[string]artworkEntry),
		client:  &http.Client{Timeout: 3500 * time.Millisecond, Transport: tr},
	}
}

var (
	reYearTag      = regexp.MustCompile(`\b(19\d{2}|20\d{2})\b`)
	reSeriesHint   = regexp.MustCompile(`(?i)(\bS\d{1,2}[\s._-]*E\d{1,2}\b|\b\d{1,2}x\d{2}\b|\bSeason\s*\d+\b|\bS\d{2}\b)`)
	reBracketBlock = regexp.MustCompile(`[\[\(\{][^\]\)\}]*[\]\)\}]`)
	reUnclosedBrk  = regexp.MustCompile(`[\[\(\{].*$`)
	reReleaseCut   = regexp.MustCompile(`(?i)\b(2160p|1080p|720p|480p|4k|uhd|s\d{1,2}e\d{1,2}|s\d{1,2}|season\s*\d+|web[-.\s]?(dl|rip)|bluray|bdrip|brrip|hdtv|hdrip|hdcam|camrip|ts|hdts|telesync|remux|x264|x265|h\.?264|h\.?265|hevc|av1|10bit|hdr|dv|aac|ddp|ac3|dts|yify|yts|rarbg|proper|repack|extended|uncut|unrated|directors\.?cut)\b.*$`)
)

// CleanMediaTitle strips torrent release noise, brackets, codecs, and trailing
// fragments to extract a clean display title and optional 4-digit release year.
func CleanMediaTitle(raw string) (title, year string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", ""
	}
	// Drop file extension if present.
	for _, ext := range []string{".mkv", ".mp4", ".avi", ".mov", ".m4v", ".webm", ".iso"} {
		if strings.HasSuffix(strings.ToLower(s), ext) {
			s = s[:len(s)-len(ext)]
			break
		}
	}
	if m := reYearTag.FindString(s); m != "" {
		year = m
	}
	s = strings.NewReplacer(".", " ", "_", " ").Replace(s)
	s = reBracketBlock.ReplaceAllString(s, " ")
	s = reUnclosedBrk.ReplaceAllString(s, " ")
	s = reReleaseCut.ReplaceAllString(s, " ")
	if year != "" {
		// Remove standalone release year from the end/middle once captured.
		if idx := strings.Index(s, year); idx > 2 {
			s = s[:idx]
		}
	}
	s = strings.TrimRight(strings.TrimSpace(s), "-–—:|([")
	s = strings.Join(strings.Fields(s), " ")
	return s, year
}

func (c *artworkCache) Lookup(ctx context.Context, rawTitle string) Artwork {
	clean, year := CleanMediaTitle(rawTitle)
	if len(clean) < 2 {
		return Artwork{}
	}
	low := strings.ToLower(clean)
	// Skip obvious non-film/non-TV technical items (Linux ISOs, drivers, etc.)
	for _, skip := range []string{"ubuntu", "debian", "fedora", "archlinux", "arch linux", "manjaro", "kali", "nixos", "alpine", "linux mint", "windows 1"} {
		if strings.Contains(low, skip) {
			return Artwork{Title: clean, Year: year}
		}
	}

	preferSeries := reSeriesHint.MatchString(rawTitle)
	key := low + "|" + year
	if preferSeries {
		key += "|series"
	}
	c.mu.RLock()
	if ent, ok := c.entries[key]; ok && time.Now().Before(ent.expiresAt) {
		c.mu.RUnlock()
		return ent.art
	}
	c.mu.RUnlock()

	art := c.fetchCinemeta(ctx, clean, year, preferSeries)
	ttl := 6 * time.Hour
	if art.Poster == "" && art.Background == "" && art.IMDBID == "" {
		// Short negative TTL so transient timeouts recover quickly.
		ttl = 3 * time.Minute
	}
	if art.Title == "" {
		art.Title = clean
		art.Year = year
	}

	c.mu.Lock()
	if len(c.entries) > 256 {
		clear(c.entries)
	}
	c.entries[key] = artworkEntry{art: art, expiresAt: time.Now().Add(ttl)}
	c.mu.Unlock()
	return art
}

type cinemetaResp struct {
	Metas []struct {
		ID          string `json:"id"`
		IMDBID      string `json:"imdb_id"`
		Name        string `json:"name"`
		ReleaseInfo string `json:"releaseInfo"`
		Poster      string `json:"poster"`
		Background  string `json:"background"`
		Type        string `json:"type"`
	} `json:"metas"`
}

func safeHTTPSURL(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "https://") {
		return s
	}
	return ""
}

func (c *artworkCache) fetchCinemeta(ctx context.Context, clean, year string, preferSeries bool) Artwork {
	q := url.PathEscape(clean)
	order := []string{"movie", "series"}
	if preferSeries {
		order = []string{"series", "movie"}
	}
	for _, kind := range order {
		endpoint := "https://v3-cinemeta.strem.io/catalog/" + kind + "/top/search=" + q + ".json"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			continue
		}
		resp, err := c.client.Do(req)
		if err != nil {
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
		resp.Body.Close()
		if readErr != nil || resp.StatusCode != http.StatusOK {
			continue
		}
		var parsed cinemetaResp
		if json.Unmarshal(body, &parsed) != nil || len(parsed.Metas) == 0 {
			continue
		}
		best := parsed.Metas[0]
		if year != "" {
			for _, m := range parsed.Metas {
				if strings.HasPrefix(m.ReleaseInfo, year) {
					best = m
					break
				}
			}
		}
		poster := safeHTTPSURL(best.Poster)
		bg := safeHTTPSURL(best.Background)
		if bg == "" {
			bg = poster
		}
		if poster != "" || bg != "" {
			yr := year
			if yr == "" && len(best.ReleaseInfo) >= 4 {
				yr = best.ReleaseInfo[:4]
			}
			imdbID := best.IMDBID
			if imdbID == "" && strings.HasPrefix(best.ID, "tt") {
				imdbID = best.ID
			}
			return Artwork{
				Title:      best.Name,
				Year:       yr,
				Poster:     poster,
				Background: bg,
				Type:       kind,
				IMDBID:     imdbID,
			}
		}
	}
	return Artwork{}
}
