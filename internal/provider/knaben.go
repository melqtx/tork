package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"

	"github.com/PuerkitoBio/goquery"
)

// Knaben searches Knaben's metasearch across many indexers (The Pirate Bay,
// 1337x, Nyaa, YTS, EZTV, …). When targeting the default live host it queries
// Knaben's fast JSON v1 API (POST https://api.knaben.org/v1) first and falls
// back automatically to HTML scraping on error or for custom/test hosts.
const (
	knabenWeb   = "https://knaben.org"
	knabenAPIv1 = "https://api.knaben.org/v1"
)

type Knaben struct {
	client *http.Client
	base   string
	apiURL string // non-empty for default live host; empty for custom/test HTML mirrors
}

func NewKnaben(client *http.Client, base string) *Knaben {
	if client == nil {
		client = DefaultClient
	}
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	// tolerate stale configs: the legacy api.knaben.eu host and knaben.eu mirror
	// are dead - fall back to the live web host in both cases.
	if base == "" || strings.Contains(base, "api.knaben") || strings.Contains(base, "knaben.eu") {
		base = knabenWeb
	}
	apiURL := ""
	if base == knabenWeb {
		apiURL = knabenAPIv1
	}
	return &Knaben{client: client, base: base, apiURL: apiURL}
}

func (k *Knaben) Name() string { return "knaben" }

func (k *Knaben) Search(ctx context.Context, query string, out chan<- Result) error {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil
	}
	if k.apiURL != "" {
		if err := k.searchJSON(ctx, q, out); err == nil {
			return nil
		} else if ctx.Err() != nil {
			return ctx.Err()
		}
		// Automatic fallback to HTML scraping if JSON v1 API fails or is blocked.
	}
	return k.searchHTML(ctx, q, out)
}

type knabenAPIRequest struct {
	Query          string `json:"query"`
	Size           int    `json:"size"`
	OrderBy        string `json:"order_by"`
	OrderDirection string `json:"order_direction"`
}

type knabenAPIResponse struct {
	Hits *[]struct {
		Title     string    `json:"title"`
		Hash      string    `json:"hash"`
		MagnetURL string    `json:"magnetUrl"`
		Link      string    `json:"link"`
		Bytes     int64     `json:"bytes"`
		Seeders   apiNumber `json:"seeders"`
		Peers     apiNumber `json:"peers"`
		Date      string    `json:"date"`
		Category  []string  `json:"category"`
	} `json:"hits"`
}

func (k *Knaben) searchJSON(ctx context.Context, q string, out chan<- Result) error {
	payload, err := json.Marshal(knabenAPIRequest{
		Query:          q,
		Size:           100,
		OrderBy:        "seeders",
		OrderDirection: "desc",
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, k.apiURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	resp, err := k.client.Do(req)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusServiceUnavailable {
		DrainAndClose(resp.Body)
		return fmt.Errorf("%s: %w", k.apiURL, ErrBlocked)
	}
	if resp.StatusCode != http.StatusOK {
		DrainAndClose(resp.Body)
		return fmt.Errorf("%s: unexpected status %d", k.apiURL, resp.StatusCode)
	}
	capBody(resp)
	defer DrainAndClose(resp.Body)

	var body knabenAPIResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return fmt.Errorf("knaben: decode api: %w", err)
	}
	if body.Hits == nil {
		return ErrResponseFormat
	}

	results := make([]Result, 0, len(*body.Hits))
	for _, hit := range *body.Hits {
		title := strings.TrimSpace(html.UnescapeString(hit.Title))
		if title == "" {
			continue
		}
		magnet := strings.TrimSpace(hit.MagnetURL)
		hash := ExtractInfoHashHex(magnet)
		var trackers []string
		if hash == "" {
			hash = NormalizeInfoHashHex(strings.TrimSpace(hit.Hash))
			if hash == "" {
				continue
			}
			magnet = BuildMagnet(hash, title, DefaultTrackers)
			trackers = DefaultTrackers
		} else {
			trackers = ExtractMagnetTrackers(magnet)
		}
		sizeBytes := max(0, hit.Bytes)
		size := ""
		if sizeBytes > 0 {
			size = humanSize(sizeBytes)
		}
		category := ""
		for _, c := range hit.Category {
			c = strings.TrimSpace(c)
			if c == "" {
				continue
			}
			if adultCategories[strings.ToLower(c)] {
				category = "XXX"
				break
			}
			if category == "" {
				category = c
			}
		}
		var torrentURL string
		if link := strings.TrimSpace(hit.Link); strings.HasPrefix(link, "http://") || strings.HasPrefix(link, "https://") {
			if strings.HasSuffix(strings.ToLower(link), ".torrent") {
				torrentURL = link
			}
		}
		results = append(results, Result{
			Title:          title,
			Size:           size,
			SizeBytes:      sizeBytes,
			Magnet:         magnet,
			InfoHashHex:    hash,
			CachedTrackers: trackers,
			TrackerCount:   len(trackers),
			TorrentURL:     torrentURL,
			UploadedAt:     parseUploadTime(hit.Date),
			Provider:       k.Name(),
			Category:       category,
		}.WithSwarm(string(hit.Seeders), string(hit.Peers)))
	}
	if len(*body.Hits) > 0 && len(results) == 0 {
		return ErrResponseFormat
	}
	for _, r := range results {
		if err := emit(ctx, out, r); err != nil {
			return err
		}
	}
	return nil
}

func (k *Knaben) searchHTML(ctx context.Context, q string, out chan<- Result) error {
	// /search/<query>/<category:0=all>/<page>/<order>
	u := k.base + "/search/" + url.PathEscape(q) + "/0/1/seeders"

	resp, err := fetch(ctx, k.client, u)
	if err != nil {
		return err
	}
	defer DrainAndClose(resp.Body)

	doc, err := goquery.NewDocumentFromReader(resp.Body)
	if err != nil {
		return fmt.Errorf("knaben: parse html: %w", err)
	}

	if isCloudflareChallenge(doc) {
		return ErrBlocked
	}
	// Empty searches retain this table and its headers. A login/error page
	// without the search document is not a successful zero-result response.
	table := doc.FindMatcher(selTable).FilterFunction(func(_ int, table *goquery.Selection) bool {
		headers := map[string]bool{}
		table.FindMatcher(selTheadTh).Each(func(_ int, th *goquery.Selection) {
			headers[strings.ToLower(strings.TrimSpace(th.Text()))] = true
		})
		return headers["title"] && headers["size"] && headers["seeders"] && headers["leechers"] && table.FindMatcher(selTbody).Length() > 0
	}).First()
	if table.Length() == 0 {
		return ErrResponseFormat
	}

	var emitErr error
	emitted := 0
	table.FindMatcher(selKnabenRow).EachWithBreak(func(_ int, row *goquery.Selection) bool {
		anchor := row.FindMatcher(selMagnetAnchor).First()
		magnet, ok := anchor.Attr("href")
		if !ok {
			return true
		}
		hash := ExtractInfoHashHex(magnet)
		if hash == "" {
			return true
		}
		tds := row.FindMatcher(selTd)
		title := strings.TrimSpace(anchor.AttrOr("title", ""))
		if title == "" {
			title = strings.TrimSpace(tds.Eq(1).Text())
		}
		title = html.UnescapeString(title) // decode &euml; &quot; etc.
		if title == "" {
			return true
		}
		size := strings.TrimSpace(tds.Eq(2).Text())
		uploadedAt := parseUploadTime(tds.Eq(3).Text())
		// the first cell links the source category (/browse/<id>/1); its first
		// anchor is the top-level label ("Movies", "XXX", "Video", …).
		category := strings.TrimSpace(tds.First().FindMatcher(selBrowseAnchor).First().Text())
		trackers := ExtractMagnetTrackers(magnet)
		r := Result{
			Title:          title,
			Size:           size,
			SizeBytes:      parseHumanSize(size),
			Magnet:         magnet,
			InfoHashHex:    hash,
			CachedTrackers: trackers,
			TrackerCount:   len(trackers),
			UploadedAt:     uploadedAt,
			Provider:       k.Name(),
			Category:       category,
		}.WithSwarm(tds.Eq(4).Text(), tds.Eq(5).Text())
		if err := emit(ctx, out, r); err != nil {
			emitErr = err
			return false
		}
		emitted++
		return true
	})
	if emitErr == nil && emitted == 0 && table.FindMatcher(selTbodyTr).Length() > 0 {
		return ErrResponseFormat
	}
	return emitErr
}
