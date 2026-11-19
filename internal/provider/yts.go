package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// ytsMirrors are YTS domains tried via hedged MirrorPool. yts.mx is often
// DNS-blocked by ISPs, so the alternates matter for reliability.
var ytsMirrors = []string{
	"https://yts.mx",
	"https://yts.rs",
	"https://yts.lt",
	"https://yts.am",
}

// ytsTechTags are release/encoding tokens stripped from YTS query_term because
// YTS matches movie titles only and returns 0 hits when tech tags are included.
var ytsTechTags = map[string]struct{}{
	"2160p": {}, "1080p": {}, "720p": {}, "480p": {},
	"4k": {}, "uhd": {},
	"x265": {}, "x264": {}, "h265": {}, "h264": {}, "hevc": {}, "avc": {},
	"bluray": {}, "blu-ray": {}, "brrip": {}, "bdrip": {}, "remux": {},
	"web-dl": {}, "webdl": {}, "webrip": {},
	"hdr": {}, "hdr10": {}, "hdr10+": {}, "dv": {},
	"atmos": {}, "dts": {}, "aac": {}, "10bit": {},
}

// cleanYTSQuery strips colons and common video/codec release tags so queries
// like "Dune: Part Two 2160p REMUX x265 HDR" match YTS movie titles.
func cleanYTSQuery(raw string) string {
	noColons := strings.ReplaceAll(raw, ":", " ")
	fields := strings.Fields(noColons)
	if len(fields) == 0 {
		return ""
	}
	kept := make([]string, 0, len(fields))
	for _, f := range fields {
		norm := strings.ToLower(strings.Trim(f, "[]()._-"))
		if _, drop := ytsTechTags[norm]; drop {
			continue
		}
		kept = append(kept, f)
	}
	if len(kept) == 0 {
		return strings.Join(fields, " ")
	}
	return strings.Join(kept, " ")
}

type YTS struct {
	client *http.Client
	bases  []string
	pool   *MirrorPool
}

func NewYTS(client *http.Client, base string) *YTS {
	if client == nil {
		client = DefaultClient
	}
	trimmed := strings.TrimRight(strings.TrimSpace(base), "/")
	isDefault := trimmed == ""
	for _, m := range ytsMirrors {
		if trimmed == m {
			isDefault = true
			break
		}
	}
	bases := []string{}
	seen := map[string]bool{}
	candidates := []string{trimmed}
	if isDefault {
		candidates = append(candidates, ytsMirrors...)
	}
	for _, b := range candidates {
		if b != "" && !seen[b] {
			seen[b] = true
			bases = append(bases, b)
		}
	}
	return &YTS{client: client, bases: bases, pool: NewMirrorPool("yts")}
}

func (y *YTS) Name() string { return "yts" }

type ytsResponse struct {
	Status string `json:"status"`
	Data   *struct {
		MovieCount *int `json:"movie_count"`
		Movies     []struct {
			TitleLong string `json:"title_long"`
			Torrents  []struct {
				Hash             string    `json:"hash"`
				Quality          string    `json:"quality"`
				Size             string    `json:"size"`
				SizeBytes        int64     `json:"size_bytes"`
				Seeds            apiNumber `json:"seeds"`
				Peers            apiNumber `json:"peers"`
				DateUploadedUnix apiNumber `json:"date_uploaded_unix"`
			} `json:"torrents"`
		} `json:"movies"`
	} `json:"data"`
}

func (y *YTS) Search(ctx context.Context, query string, out chan<- Result) error {
	cleaned := cleanYTSQuery(query)
	escaped := url.QueryEscape(cleaned)

	results, _, err := RaceMirrors(ctx, y.pool, y.bases, func(reqCtx context.Context, base string) ([]Result, error) {
		u := fmt.Sprintf("%s/api/v2/list_movies.json?query_term=%s&limit=50", base, escaped)
		resp, err := fetch(reqCtx, y.client, u)
		if err != nil {
			return nil, err
		}
		defer DrainAndClose(resp.Body)
		return y.parseResponse(resp)
	})
	if err != nil {
		return err
	}
	for _, r := range results {
		if err := emit(ctx, out, r); err != nil {
			return err
		}
	}
	return nil
}

func (y *YTS) parseResponse(resp *http.Response) ([]Result, error) {
	var body ytsResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("yts: decode: %w", err)
	}
	if body.Status != "ok" || body.Data == nil || body.Data.MovieCount == nil || *body.Data.MovieCount < 0 {
		return nil, ErrResponseFormat
	}
	if *body.Data.MovieCount > 0 && len(body.Data.Movies) == 0 {
		return nil, ErrResponseFormat
	}
	results := make([]Result, 0, len(body.Data.Movies)*2)
	for _, m := range body.Data.Movies {
		if strings.TrimSpace(m.TitleLong) == "" {
			continue
		}
		for _, t := range m.Torrents {
			hash := NormalizeInfoHashHex(strings.TrimSpace(t.Hash))
			if hash == "" {
				continue
			}
			title := m.TitleLong + " [" + t.Quality + "]"
			results = append(results, Result{
				Title:          title,
				Size:           t.Size,
				SizeBytes:      t.SizeBytes,
				Magnet:         BuildMagnet(hash, title, DefaultTrackers),
				InfoHashHex:    hash,
				CachedTrackers: DefaultTrackers,
				TrackerCount:   len(DefaultTrackers),
				UploadedAt:     parseUploadTime(string(t.DateUploadedUnix)),
				Provider:       y.Name(),
				Category:       "Movies",
				Trusted:        true, // YTS serves only its own verified encodes
			}.WithSwarm(string(t.Seeds), string(t.Peers)))
		}
	}
	if *body.Data.MovieCount > 0 && len(results) == 0 {
		return nil, ErrResponseFormat
	}
	return results, nil
}
