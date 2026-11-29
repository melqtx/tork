package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"

	xhtml "golang.org/x/net/html"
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

	rows, err := parseKnabenHTML(resp.Body, k.Name())
	if err != nil {
		return err
	}
	for _, r := range rows {
		if err := emit(ctx, out, r); err != nil {
			return err
		}
	}
	return nil
}

// parseKnabenHTML streams Knaben search HTML without constructing a DOM tree.
func parseKnabenHTML(r io.Reader, provName string) ([]Result, error) {
	z := xhtml.NewTokenizer(r)

	inTitle := false
	var titleBuf strings.Builder
	titleDone := false

	// Track tables (handles arbitrary non-search tables before the results table).
	tableDepth := 0
	inThead := false
	inTh := false
	var thBuf strings.Builder
	var hasHdrTitle, hasHdrSize, hasHdrSeeds, hasHdrLeeches bool
	hasTbody := false
	inTbody := false
	matchedTable := false
	tbodyTrCount := 0

	// Row state for <tr data-id="..."> inside matched table's tbody.
	inDataRow := false
	tdIndex := -1
	inTd := false
	var cells [6]strings.Builder
	var magnetHref, magnetTitle string
	inBrowseAnchor := false
	var browseCategory string
	var browseBuf strings.Builder

	var results []Result

	flushRow := func() {
		if !inDataRow {
			return
		}
		inDataRow = false
		if magnetHref == "" {
			return
		}
		hash := ExtractInfoHashHex(magnetHref)
		if hash == "" {
			return
		}
		title := strings.TrimSpace(magnetTitle)
		if title == "" {
			title = strings.TrimSpace(cells[1].String())
		}
		title = html.UnescapeString(title)
		if title == "" {
			return
		}
		size := strings.TrimSpace(cells[2].String())
		uploadedAt := parseUploadTime(cells[3].String())
		trackers := ExtractMagnetTrackers(magnetHref)
		results = append(results, Result{
			Title:          title,
			Size:           size,
			SizeBytes:      parseHumanSize(size),
			Magnet:         magnetHref,
			InfoHashHex:    hash,
			CachedTrackers: trackers,
			TrackerCount:   len(trackers),
			UploadedAt:     uploadedAt,
			Provider:       provName,
			Category:       strings.TrimSpace(browseCategory),
		}.WithSwarm(cells[4].String(), cells[5].String()))
	}

	resetRow := func() {
		for i := range cells {
			cells[i].Reset()
		}
		tdIndex = -1
		inTd = false
		magnetHref = ""
		magnetTitle = ""
		inBrowseAnchor = false
		browseCategory = ""
		browseBuf.Reset()
	}

	for {
		tt := z.Next()
		switch tt {
		case xhtml.ErrorToken:
			if z.Err() == io.EOF {
				flushRow()
				if !matchedTable {
					return nil, ErrResponseFormat
				}
				if len(results) == 0 && tbodyTrCount > 0 {
					return nil, ErrResponseFormat
				}
				return results, nil
			}
			return nil, fmt.Errorf("knaben: parse html: %w", z.Err())

		case xhtml.StartTagToken, xhtml.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			switch {
			case !titleDone && bytes.Equal(name, []byte("title")):
				inTitle = true

			case bytes.Equal(name, []byte("table")):
				tableDepth++
				if tableDepth == 1 && !matchedTable {
					hasHdrTitle, hasHdrSize, hasHdrSeeds, hasHdrLeeches = false, false, false, false
					hasTbody = false
					inThead = false
					inTbody = false
				}

			case tableDepth == 1 && !matchedTable && bytes.Equal(name, []byte("thead")):
				inThead = true

			case inThead && bytes.Equal(name, []byte("th")):
				inTh = true
				thBuf.Reset()

			case tableDepth == 1 && bytes.Equal(name, []byte("tbody")):
				if !matchedTable {
					hasTbody = true
					if hasHdrTitle && hasHdrSize && hasHdrSeeds && hasHdrLeeches {
						matchedTable = true
						inTbody = true
					}
				} else if inTbody {
					// already inside matched tbody
				}

			case inTbody && bytes.Equal(name, []byte("tr")):
				flushRow()
				tbodyTrCount++
				hasDataID := false
				if hasAttr {
					for {
						k, _, more := z.TagAttr()
						if bytes.Equal(k, []byte("data-id")) {
							hasDataID = true
						}
						if !more {
							break
						}
					}
				}
				if hasDataID {
					resetRow()
					inDataRow = true
				}

			case inDataRow && bytes.Equal(name, []byte("td")):
				tdIndex++
				inTd = true

			case inDataRow && inTd && len(name) == 1 && name[0] == 'a' && hasAttr:
				var href, title string
				for {
					k, v, more := z.TagAttr()
					if bytes.Equal(k, []byte("href")) {
						href = string(v)
					} else if bytes.Equal(k, []byte("title")) {
						title = string(v)
					}
					if !more {
						break
					}
				}
				if magnetHref == "" && hasMagnetPrefix(href) {
					magnetHref = href
					magnetTitle = title
				}
				if tdIndex == 0 && browseCategory == "" && strings.HasPrefix(href, "/browse/") {
					inBrowseAnchor = true
					browseBuf.Reset()
				}
			}

		case xhtml.TextToken:
			txt := z.Text()
			if inTitle && titleBuf.Len() < 128 {
				titleBuf.Write(txt)
			}
			if inTh {
				thBuf.Write(txt)
			}
			if inDataRow && inTd {
				if tdIndex >= 0 && tdIndex < len(cells) {
					cells[tdIndex].Write(txt)
				}
				if inBrowseAnchor {
					browseBuf.Write(txt)
				}
			}

		case xhtml.EndTagToken:
			name, _ := z.TagName()
			switch {
			case inTitle && bytes.Equal(name, []byte("title")):
				inTitle = false
				titleDone = true
				if isCloudflareTitle(titleBuf.String()) {
					return nil, ErrBlocked
				}

			case inTh && bytes.Equal(name, []byte("th")):
				inTh = false
				switch strings.ToLower(strings.TrimSpace(thBuf.String())) {
				case "title":
					hasHdrTitle = true
				case "size":
					hasHdrSize = true
				case "seeders":
					hasHdrSeeds = true
				case "leechers":
					hasHdrLeeches = true
				}

			case inThead && bytes.Equal(name, []byte("thead")):
				inThead = false
				if hasTbody && hasHdrTitle && hasHdrSize && hasHdrSeeds && hasHdrLeeches {
					matchedTable = true
				}

			case inBrowseAnchor && len(name) == 1 && name[0] == 'a':
				inBrowseAnchor = false
				if browseCategory == "" {
					browseCategory = strings.TrimSpace(browseBuf.String())
				}

			case inDataRow && bytes.Equal(name, []byte("td")):
				inTd = false

			case inDataRow && bytes.Equal(name, []byte("tr")):
				flushRow()

			case inTbody && bytes.Equal(name, []byte("tbody")):
				flushRow()
				inTbody = false

			case tableDepth > 0 && bytes.Equal(name, []byte("table")):
				if tableDepth == 1 {
					flushRow()
					inThead = false
					inTbody = false
				}
				tableDepth--
			}
		}
	}
}
