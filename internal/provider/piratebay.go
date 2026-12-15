package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// pirateBayMirrors are apibay-compatible hosts tried via hedged MirrorPool.
// apibay.org is the canonical one; ISPs frequently block it, so the fallbacks matter.
var pirateBayMirrors = []string{
	"https://apibay.org",
	"https://thepiratebay.zone/apibay",
	"https://piratebay.party/apibay",
}

const zeroHash40 = "0000000000000000000000000000000000000000"

var (
	tpbMovieCats = map[int]bool{201: true, 202: true, 207: true, 209: true}
	tpbTVCats    = map[int]bool{205: true, 208: true}
)

type PirateBay struct {
	client    *http.Client
	name      string
	bases     []string
	pool      *MirrorPool
	cats      map[int]bool
	browseURL string
}

// NewPirateBay searches every category; legacy movie/TV sources retain their
// existing IDs and filters so upgrades preserve previously configured choices.
func NewPirateBay(client *http.Client, bases ...string) *PirateBay {
	return newPirateBay(client, "tpb", bases, nil, "/precompiled/data_top100_all.json")
}

func NewPirateBayMovies(client *http.Client, bases ...string) *PirateBay {
	return newPirateBay(client, "tpb-movies", bases, tpbMovieCats, "/precompiled/data_top100_207.json")
}

func NewPirateBayTV(client *http.Client, bases ...string) *PirateBay {
	return newPirateBay(client, "tpb-tv", bases, tpbTVCats, "/precompiled/data_top100_208.json")
}

func newPirateBay(client *http.Client, name string, bases []string, cats map[int]bool, browseURL string) *PirateBay {
	if client == nil {
		client = DefaultClient
	}
	// keep only non-empty configured bases; fall back to the built-in mirrors
	var clean []string
	for _, b := range bases {
		if strings.TrimSpace(b) != "" {
			clean = append(clean, strings.TrimRight(b, "/"))
		}
	}
	if len(clean) == 0 {
		clean = pirateBayMirrors
	}
	return &PirateBay{
		client:    client,
		name:      name,
		bases:     clean,
		pool:      NewMirrorPool(name),
		cats:      cats,
		browseURL: browseURL,
	}
}

func (p *PirateBay) Name() string { return p.name }

type apibayItem struct {
	ID       apiNumber `json:"id"`
	Name     string    `json:"name"`
	InfoHash string    `json:"info_hash"`
	Seeders  apiNumber `json:"seeders"`
	Leechers apiNumber `json:"leechers"`
	Size     apiNumber `json:"size"`
	Added    apiNumber `json:"added"`
	Category apiNumber `json:"category"`
	Status   string    `json:"status"` // vip / trusted / member / ""
	Username string    `json:"username"`
}

func (p *PirateBay) Search(ctx context.Context, query string, out chan<- Result) error {
	q := strings.TrimSpace(query)
	path := p.browseURL
	if q != "" {
		// apibay's q.php wants %20 for spaces (url.QueryEscape uses '+',
		// which some backends treat literally and return nothing).
		path = "/q.php?q=" + queryEscapeSpace(q)
	}

	results, _, err := RaceMirrors(ctx, p.pool, p.bases, func(reqCtx context.Context, base string) ([]Result, error) {
		return p.fetchResults(reqCtx, base+path, q)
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

// fetchResults decodes and converts apibay JSON in a single pass (no double
// resultFromItem calls or metainfo.ParseMagnetUri round-trips).
func (p *PirateBay) fetchResults(ctx context.Context, u, q string) ([]Result, error) {
	resp, err := fetch(ctx, p.client, u)
	if err != nil {
		return nil, err
	}
	defer DrainAndClose(resp.Body)

	var items []apibayItem
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		return nil, fmt.Errorf("%s: decode api: %w", p.name, err)
	}
	if items == nil {
		return nil, ErrResponseFormat
	}
	if len(items) == 0 {
		return nil, nil
	}
	if len(items) == 1 && items[0].ID == "0" && items[0].InfoHash == zeroHash40 {
		return nil, nil
	}

	out := make([]Result, 0, len(items))
	anyValid := false
	eligible := 0
	for _, it := range items {
		if it.ID == "0" && it.InfoHash == zeroHash40 {
			continue
		}
		hash := NormalizeInfoHashHex(strings.TrimSpace(it.InfoHash))
		if hash == "" || it.ID == "0" {
			if q == "" || p.cats == nil || p.cats[atoiDefault(string(it.Category))] {
				eligible++
			}
			continue
		}
		anyValid = true
		catID := atoiDefault(string(it.Category))
		if q != "" && p.cats != nil && !p.cats[catID] {
			continue
		}
		eligible++
		out = append(out, p.buildResult(it, hash, catID))
	}
	if !anyValid || (eligible > 0 && len(out) == 0) {
		return nil, ErrResponseFormat
	}
	return out, nil
}

// queryEscapeSpace percent-encodes a query but emits %20 for spaces.
func queryEscapeSpace(q string) string {
	return strings.ReplaceAll(url.QueryEscape(q), "+", "%20")
}

func (p *PirateBay) buildResult(it apibayItem, hash string, catID int) Result {
	title := strings.TrimSpace(it.Name)
	if title == "" {
		title = hash
	}
	sizeBytes := int64Default(string(it.Size))
	return Result{
		Title:          title,
		Size:           humanSize(sizeBytes),
		SizeBytes:      sizeBytes,
		Magnet:         BuildMagnet(hash, title, DefaultTrackers),
		InfoHashHex:    hash,
		CachedTrackers: DefaultTrackers,
		TrackerCount:   len(DefaultTrackers),
		UploadedAt:     parseUploadTime(string(it.Added)),
		Provider:       p.name,
		Category:       pirateBayCategory(catID),
		Trusted:        isTrustedTPBStatus(it.Status),
	}.WithSwarm(string(it.Seeders), string(it.Leechers))
}

// isTrustedTPBStatus reports whether apibay's uploader status marks a release
// as vetted: VIP and Trusted are the site's own verified-uploader badges.
func isTrustedTPBStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "vip", "trusted":
		return true
	}
	return false
}

func atoiDefault(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

func int64Default(s string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n
}

func pirateBayCategory(id int) string {
	if tpbMovieCats[id] {
		return "Movies"
	}
	if tpbTVCats[id] {
		return "TV"
	}
	switch id / 100 {
	case 1:
		return "Music"
	case 2:
		return "Video"
	case 3:
		return "Applications"
	case 4:
		return "Games"
	case 5:
		return "XXX"
	case 6:
		return "Other"
	}
	return ""
}

// The search API returns numeric strings, while precompiled browse responses
// use JSON numbers. Both represent the same fields.
type apiNumber string

func (n *apiNumber) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		*n = ""
		return nil
	}
	var str string
	if len(data) > 0 && data[0] == '"' {
		if err := json.Unmarshal(data, &str); err != nil {
			return err
		}
		*n = apiNumber(str)
		return nil
	}
	var num json.Number
	if err := json.Unmarshal(data, &num); err != nil {
		return err
	}
	*n = apiNumber(num.String())
	return nil
}
