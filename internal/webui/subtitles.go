package webui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/melqtx/tork/internal/stream"
)

// SubtitleTrack represents one selectable subtitle option in the cinema player.
type SubtitleTrack struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Lang    string `json:"lang"`
	LangTag string `json:"lang_tag"`
	Detail  string `json:"detail,omitempty"`
	Source  string `json:"source"` // "torrent" | "opensubtitles"
	URL     string `json:"url"`
}

// SubtitleResponse is returned by GET /api/subtitles.
type SubtitleResponse struct {
	IMDBID string          `json:"imdb_id,omitempty"`
	Tracks []SubtitleTrack `json:"tracks"`
}

type subtitleCache struct {
	mu            sync.RWMutex
	lists         map[string]subListEntry
	vtts          map[string]subVTTEntry
	client        *http.Client
	endpoint      string // overrideable in tests; defaults to opensubtitles-v3.strem.io
	allowLoopback bool   // test-only; never enabled in production
}

type subListEntry struct {
	tracks    []openSubItem
	expiresAt time.Time
}

type subVTTEntry struct {
	vtt       string
	expiresAt time.Time
}

type openSubItem struct {
	ID               string `json:"id"`
	URL              string `json:"url"`
	Lang             string `json:"lang"`
	SubtitleFileName string `json:"subtitleFileName"`
	MovieReleaseName string `json:"movieReleaseName"`
}

type openSubResp struct {
	Subtitles []openSubItem `json:"subtitles"`
}

func newSubtitleCache(baseClient *http.Client) *subtitleCache {
	c := &subtitleCache{
		lists:    make(map[string]subListEntry),
		vtts:     make(map[string]subVTTEntry),
		endpoint: "https://opensubtitles-v3.strem.io",
	}
	var tr http.RoundTripper
	if baseClient != nil {
		tr = baseClient.Transport
	}
	c.client = &http.Client{
		Timeout:   6 * time.Second,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if !c.isAllowedSubURL(req.URL.String()) {
				return errors.New("subtitle redirect host not allowed")
			}
			return nil
		},
	}
	return c
}

var (
	reSeasonEp  = regexp.MustCompile(`(?i)\bS(\d{1,2})[\s._-]*E(\d{1,2})\b`)
	reAltEp     = regexp.MustCompile(`(?i)\b(\d{1,2})x(\d{2})\b`)
	reTokenWord = regexp.MustCompile(`[a-z0-9]+`)
)

// parseEpisode extracts 1-indexed season and episode numbers from a release name.
func parseEpisode(raw string) (season, episode int, ok bool) {
	if m := reSeasonEp.FindStringSubmatch(raw); len(m) == 3 {
		s, err1 := strconv.Atoi(m[1])
		e, err2 := strconv.Atoi(m[2])
		if err1 == nil && err2 == nil && s > 0 && e > 0 {
			return s, e, true
		}
	}
	if m := reAltEp.FindStringSubmatch(raw); len(m) == 3 {
		s, err1 := strconv.Atoi(m[1])
		e, err2 := strconv.Atoi(m[2])
		if err1 == nil && err2 == nil && s > 0 && e > 0 {
			return s, e, true
		}
	}
	return 0, 0, false
}

var langMeta = map[string][2]string{
	"eng": {"English", "EN"},
	"en":  {"English", "EN"},
	"spa": {"Spanish", "ES"},
	"es":  {"Spanish", "ES"},
	"fre": {"French", "FR"},
	"fra": {"French", "FR"},
	"fr":  {"French", "FR"},
	"ger": {"German", "DE"},
	"deu": {"German", "DE"},
	"de":  {"German", "DE"},
	"hin": {"Hindi", "HI"},
	"hi":  {"Hindi", "HI"},
	"jpn": {"Japanese", "JA"},
	"ja":  {"Japanese", "JA"},
	"kor": {"Korean", "KO"},
	"ko":  {"Korean", "KO"},
	"por": {"Portuguese", "PT"},
	"pob": {"Portuguese (BR)", "PT"},
	"pt":  {"Portuguese", "PT"},
	"ita": {"Italian", "IT"},
	"it":  {"Italian", "IT"},
	"ara": {"Arabic", "AR"},
	"ar":  {"Arabic", "AR"},
	"rus": {"Russian", "RU"},
	"ru":  {"Russian", "RU"},
	"chi": {"Chinese", "ZH"},
	"zho": {"Chinese", "ZH"},
	"zh":  {"Chinese", "ZH"},
	"tur": {"Turkish", "TR"},
	"dut": {"Dutch", "NL"},
	"nld": {"Dutch", "NL"},
	"pol": {"Polish", "PL"},
	"swe": {"Swedish", "SV"},
	"ind": {"Indonesian", "ID"},
	"vie": {"Vietnamese", "VI"},
	"tha": {"Thai", "TH"},
	"ukr": {"Ukrainian", "UK"},
	"heb": {"Hebrew", "HE"},
	"gre": {"Greek", "EL"},
	"ell": {"Greek", "EL"},
	"rum": {"Romanian", "RO"},
	"ron": {"Romanian", "RO"},
	"cze": {"Czech", "CS"},
	"ces": {"Czech", "CS"},
	"hun": {"Hungarian", "HU"},
	"dan": {"Danish", "DA"},
	"nor": {"Norwegian", "NO"},
	"fin": {"Finnish", "FI"},
	"per": {"Persian", "FA"},
	"fas": {"Persian", "FA"},
	"ben": {"Bengali", "BN"},
	"tam": {"Tamil", "TA"},
	"tel": {"Telugu", "TE"},
	"urd": {"Urdu", "UR"},
}

func langDisplay(code string) (name, tag string) {
	c := strings.ToLower(strings.TrimSpace(code))
	if m, ok := langMeta[c]; ok {
		return m[0], m[1]
	}
	if len(c) >= 2 {
		return strings.ToUpper(c[:1]) + c[1:], strings.ToUpper(c[:2])
	}
	return "Subtitle", "CC"
}

func tokenizeRelease(s string) map[string]struct{} {
	out := make(map[string]struct{})
	for _, tok := range reTokenWord.FindAllString(strings.ToLower(s), -1) {
		if len(tok) >= 2 {
			out[tok] = struct{}{}
		}
	}
	return out
}

func overlapScore(tokens map[string]struct{}, candidate string) int {
	if len(tokens) == 0 || candidate == "" {
		return 0
	}
	score := 0
	for _, tok := range reTokenWord.FindAllString(strings.ToLower(candidate), -1) {
		if _, ok := tokens[tok]; ok {
			score++
		}
	}
	return score
}

func (c *subtitleCache) SearchOnline(ctx context.Context, art Artwork, rawName string) []SubtitleTrack {
	if art.IMDBID == "" {
		return nil
	}
	kind := art.Type
	if kind == "" {
		kind = "movie"
	}
	videoID := art.IMDBID
	if s, e, ok := parseEpisode(rawName); ok {
		kind = "series"
		videoID = fmt.Sprintf("%s:%d:%d", art.IMDBID, s, e)
	}

	items := c.fetchOpenSubList(ctx, kind, videoID)
	if len(items) == 0 {
		return nil
	}

	releaseTokens := tokenizeRelease(rawName)
	type scoredItem struct {
		item  openSubItem
		isEng bool
		score int
	}
	scored := make([]scoredItem, 0, len(items))
	for _, it := range items {
		if it.URL == "" || !c.isAllowedSubURL(it.URL) {
			continue
		}
		lang := strings.ToLower(strings.TrimSpace(it.Lang))
		isEng := lang == "eng" || lang == "en"
		sc := overlapScore(releaseTokens, it.MovieReleaseName+" "+it.SubtitleFileName)
		scored = append(scored, scoredItem{item: it, isEng: isEng, score: sc})
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].isEng != scored[j].isEng {
			return scored[i].isEng
		}
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].item.Lang < scored[j].item.Lang
	})

	langCount := make(map[string]int)
	seenURL := make(map[string]struct{})
	out := make([]SubtitleTrack, 0, 24)
	for _, s := range scored {
		if _, dup := seenURL[s.item.URL]; dup {
			continue
		}
		name, tag := langDisplay(s.item.Lang)
		limit := 2
		if s.isEng {
			limit = 6
		}
		if langCount[tag] >= limit {
			continue
		}
		langCount[tag]++
		seenURL[s.item.URL] = struct{}{}

		detail := strings.TrimSpace(s.item.MovieReleaseName)
		if detail == "" {
			detail = strings.TrimSpace(s.item.SubtitleFileName)
		}
		if runes := []rune(detail); len(runes) > 46 {
			detail = string(runes[:45]) + "…"
		}
		out = append(out, SubtitleTrack{
			ID:      "os-" + s.item.ID,
			Label:   name,
			Lang:    strings.ToLower(tag),
			LangTag: tag,
			Detail:  detail,
			Source:  "opensubtitles",
			URL:     "/api/subtitles/fetch?url=" + url.QueryEscape(s.item.URL),
		})
		if len(out) >= 28 {
			break
		}
	}
	return out
}

func (c *subtitleCache) fetchOpenSubList(ctx context.Context, kind, videoID string) []openSubItem {
	key := kind + "/" + videoID
	c.mu.RLock()
	if ent, ok := c.lists[key]; ok && time.Now().Before(ent.expiresAt) {
		c.mu.RUnlock()
		return ent.tracks
	}
	c.mu.RUnlock()

	reqURL := strings.TrimRight(c.endpoint, "/") + "/subtitles/" + url.PathEscape(kind) + "/" + url.PathEscape(videoID) + ".json"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil
	}
	var parsed openSubResp
	if json.Unmarshal(body, &parsed) != nil {
		return nil
	}

	c.mu.Lock()
	if len(c.lists) > 128 {
		clear(c.lists)
	}
	c.lists[key] = subListEntry{
		tracks:    parsed.Subtitles,
		expiresAt: time.Now().Add(30 * time.Minute),
	}
	c.mu.Unlock()
	return parsed.Subtitles
}

func (c *subtitleCache) isAllowedSubURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if u.Scheme == "http" {
		return c.allowLoopback && (host == "127.0.0.1" || host == "localhost")
	}
	if u.Scheme != "https" {
		return false
	}
	return host == "strem.io" ||
		strings.HasSuffix(host, ".strem.io") ||
		host == "opensubtitles.org" ||
		strings.HasSuffix(host, ".opensubtitles.org")
}

func isAllowedSubURL(raw string) bool {
	return (&subtitleCache{}).isAllowedSubURL(raw)
}

// FetchVTT downloads a remote .srt/.vtt subtitle from an allowlisted subtitle
// provider, converts it to browser-native WebVTT, and caches the result.
func (c *subtitleCache) FetchVTT(ctx context.Context, rawURL string) (string, error) {
	if !c.isAllowedSubURL(rawURL) {
		return "", errors.New("subtitle host not allowed")
	}
	c.mu.RLock()
	if ent, ok := c.vtts[rawURL]; ok && time.Now().Before(ent.expiresAt) {
		c.mu.RUnlock()
		return ent.vtt, nil
	}
	c.mu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("subtitle server returned %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", err
	}
	text := strings.TrimPrefix(string(raw), "\uFEFF")
	var vtt string
	if strings.HasPrefix(strings.TrimSpace(text), "WEBVTT") {
		vtt = text
	} else {
		vtt = stream.SRTToWebVTT(text)
	}

	c.mu.Lock()
	if len(c.vtts) > 64 {
		clear(c.vtts)
	}
	c.vtts[rawURL] = subVTTEntry{vtt: vtt, expiresAt: time.Now().Add(2 * time.Hour)}
	c.mu.Unlock()
	return vtt, nil
}
