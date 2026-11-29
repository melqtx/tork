package provider

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"golang.org/x/net/html"
)

type EZTV struct {
	client              *http.Client
	base                string
	apiBase, lookupBase string
}

func NewEZTV(client *http.Client, base string) *EZTV {
	if client == nil {
		client = DefaultClient
	}
	if base == "" {
		base = "https://eztvx.to"
	}
	e := &EZTV{client: client, base: strings.TrimRight(base, "/")}
	// Old default domains now block HTML search. Use the site's documented
	// public API for those defaults; retain explicit custom HTML mirrors.
	for _, host := range []string{"eztvx.to", "eztv.re", "eztv.ag", "eztv.it", "eztv.ch", "eztv.li"} {
		if e.base == "https://"+host {
			e.apiBase = "https://eztvx.to"
			e.lookupBase = "https://api.tvmaze.com"
			break
		}
	}
	return e
}

func (e *EZTV) Name() string { return "eztv" }

func (e *EZTV) Search(ctx context.Context, query string, out chan<- Result) error {
	if e.apiBase != "" {
		return e.searchAPI(ctx, query, out)
	}
	slug := strings.ReplaceAll(strings.TrimSpace(query), " ", "-")
	u := fmt.Sprintf("%s/search/%s", e.base, slug)
	resp, err := fetch(ctx, e.client, u)
	if err != nil {
		return err
	}
	defer DrainAndClose(resp.Body)

	rows, err := parseEZTVHTML(resp.Body, query, e.Name())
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

// parseEZTVHTML streams EZTV HTML search pages without building a DOM tree.
func parseEZTVHTML(r io.Reader, query, provName string) ([]Result, error) {
	z := html.NewTokenizer(r)

	inTitle := false
	var titleBuf strings.Builder
	titleDone := false

	hasTable := false
	inTable := false
	tableNest := 0

	inRow := false
	tdIndex := -1
	inTd := false
	inEpInfo := false

	var (
		rowTitle  strings.Builder
		rowMagnet string
		cell3     strings.Builder
		cell5     strings.Builder
	)

	var results []Result

	flushRow := func() {
		if !inRow {
			return
		}
		inRow = false
		title := strings.TrimSpace(rowTitle.String())
		if title == "" || !hasMagnetPrefix(rowMagnet) {
			return
		}
		// EZTV serves its "latest torrents" table for unknown queries; only
		// emit rows that actually match the query.
		if !matchesQuery(title, query) {
			return
		}
		size := strings.TrimSpace(cell3.String())
		hash := ExtractInfoHashHex(rowMagnet)
		trackers := ExtractMagnetTrackers(rowMagnet)
		results = append(results, Result{
			Title:          title,
			Size:           size,
			SizeBytes:      parseHumanSize(size),
			Magnet:         rowMagnet,
			InfoHashHex:    hash,
			CachedTrackers: trackers,
			TrackerCount:   len(trackers),
			Provider:       provName,
			Category:       "TV",
		}.WithSwarm(cell5.String(), ""))
	}

	resetRow := func() {
		tdIndex = -1
		inTd = false
		inEpInfo = false
		rowTitle.Reset()
		rowMagnet = ""
		cell3.Reset()
		cell5.Reset()
	}

	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			if z.Err() == io.EOF {
				flushRow()
				if !hasTable {
					return nil, ErrResponseFormat
				}
				return results, nil
			}
			return nil, fmt.Errorf("eztv: parse html: %w", z.Err())

		case html.StartTagToken, html.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			switch {
			case !titleDone && bytes.Equal(name, []byte("title")):
				inTitle = true

			case bytes.Equal(name, []byte("table")):
				if inTable {
					tableNest++
				} else if hasAttr {
					for {
						k, v, more := z.TagAttr()
						if bytes.Equal(k, []byte("class")) && hasTokenClass(v, "forum_header_border") {
							hasTable = true
							inTable = true
							tableNest = 1
						}
						if !more {
							break
						}
					}
				}

			case inTable && tableNest == 1 && bytes.Equal(name, []byte("tr")):
				flushRow()
				matched := false
				if hasAttr {
					for {
						k, v, more := z.TagAttr()
						if (bytes.Equal(k, []byte("class")) && hasTokenClass(v, "forum_header_border")) ||
							(bytes.Equal(k, []byte("name")) && bytes.Equal(v, []byte("hover"))) {
							matched = true
						}
						if !more {
							break
						}
					}
				}
				if matched {
					resetRow()
					inRow = true
				}

			case inRow && bytes.Equal(name, []byte("td")):
				tdIndex++
				inTd = true

			case inRow && inTd && len(name) == 1 && name[0] == 'a' && hasAttr:
				var href string
				var isEp, isMag bool
				for {
					k, v, more := z.TagAttr()
					if bytes.Equal(k, []byte("href")) {
						href = string(v)
					} else if bytes.Equal(k, []byte("class")) {
						if hasTokenClass(v, "epinfo") {
							isEp = true
						}
						if hasTokenClass(v, "magnet") {
							isMag = true
						}
					}
					if !more {
						break
					}
				}
				if isEp && rowTitle.Len() == 0 {
					inEpInfo = true
				}
				if isMag && rowMagnet == "" {
					rowMagnet = href
				}
			}

		case html.TextToken:
			txt := z.Text()
			if inTitle && titleBuf.Len() < 128 {
				titleBuf.Write(txt)
			}
			if inRow {
				if inEpInfo {
					rowTitle.Write(txt)
				}
				if inTd {
					switch tdIndex {
					case 3:
						cell3.Write(txt)
					case 5:
						cell5.Write(txt)
					}
				}
			}

		case html.EndTagToken:
			name, _ := z.TagName()
			switch {
			case inTitle && bytes.Equal(name, []byte("title")):
				inTitle = false
				titleDone = true
				if isCloudflareTitle(titleBuf.String()) {
					return nil, ErrBlocked
				}

			case inEpInfo && len(name) == 1 && name[0] == 'a':
				inEpInfo = false

			case inRow && bytes.Equal(name, []byte("td")):
				inTd = false

			case inRow && bytes.Equal(name, []byte("tr")):
				flushRow()

			case inTable && bytes.Equal(name, []byte("table")):
				tableNest--
				if tableNest == 0 {
					flushRow()
					inTable = false
				}
			}
		}
	}
}
