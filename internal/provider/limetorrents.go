package provider

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/net/html"
)

// LimeTorrents searches the results table, excluding sponsored download links.
// Only a selected result's detail page is fetched to obtain its magnet.
type LimeTorrents struct {
	client *http.Client
	bases  []string
	pool   *MirrorPool
}

func NewLimeTorrents(client *http.Client, bases ...string) *LimeTorrents {
	if client == nil {
		client = DefaultClient
	}
	if len(bases) == 0 {
		bases = []string{"https://www.limetorrents.fun"}
	}
	clean := make([]string, 0, len(bases))
	for _, b := range bases {
		if b = strings.TrimRight(strings.TrimSpace(b), "/"); b != "" {
			clean = append(clean, b)
		}
	}
	if len(clean) == 0 {
		clean = []string{"https://www.limetorrents.fun"}
	}
	return &LimeTorrents{client: client, bases: clean, pool: NewMirrorPool("limetorrents")}
}
func (*LimeTorrents) Name() string { return "limetorrents" }

func (p *LimeTorrents) Search(ctx context.Context, query string, out chan<- Result) error {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil
	}
	path := "/search/all/" + url.PathEscape(q) + "/seeds/1/"
	won, _, err := RaceMirrors(ctx, p.pool, p.bases, func(reqCtx context.Context, base string) ([]Result, error) {
		base = strings.TrimRight(base, "/")
		resp, err := fetch(reqCtx, p.client, base+path)
		if err != nil {
			return nil, err
		}
		rows, parseErr := parseLimeTorrentsHTML(resp.Body, base, p.Name())
		DrainAndClose(resp.Body)
		if parseErr != nil {
			return nil, parseErr
		}
		return rows, nil
	})
	if err != nil {
		return err
	}
	for _, r := range won {
		if err := emit(ctx, out, r); err != nil {
			return err
		}
	}
	return nil
}

// parseLimeTorrentsHTML streams LimeTorrents search HTML without building a DOM tree.
func parseLimeTorrentsHTML(r io.Reader, base, provName string) ([]Result, error) {
	origin, _ := url.Parse(base)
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
	ttNameDepth := 0
	inRowLink := false
	inSeed := false
	inLeech := false

	var (
		rowHref  string
		rowTitle strings.Builder
		cell1    strings.Builder
		cell2    strings.Builder
		rowSeed  strings.Builder
		rowLeech strings.Builder
	)

	var results []Result

	flushRow := func() {
		if !inRow {
			return
		}
		inRow = false
		title := strings.TrimSpace(rowTitle.String())
		if title == "" || rowHref == "" || origin == nil {
			return
		}
		relative, err := url.Parse(rowHref)
		if err != nil {
			return
		}
		detail := origin.ResolveReference(relative)
		if detail.Scheme != origin.Scheme || detail.Host != origin.Host || !strings.HasSuffix(detail.Path, ".html") {
			return
		}
		size := strings.TrimSpace(cell2.String())
		category := ""
		added := strings.TrimSpace(cell1.String())
		if i := strings.LastIndex(added, " in "); i >= 0 {
			category = strings.TrimSpace(strings.TrimSuffix(added[i+4:], "."))
		}
		results = append(results, Result{
			Title:     title,
			DetailURL: detail.String(),
			Provider:  provName,
			Category:  category,
			Size:      size,
			SizeBytes: parseHumanSize(size),
		}.WithSwarm(rowSeed.String(), rowLeech.String()))
	}

	resetRow := func() {
		tdIndex = -1
		inTd = false
		ttNameDepth = 0
		inRowLink = false
		inSeed = false
		inLeech = false
		rowHref = ""
		rowTitle.Reset()
		cell1.Reset()
		cell2.Reset()
		rowSeed.Reset()
		rowLeech.Reset()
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
			return nil, ErrResponseFormat

		case html.StartTagToken, html.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			isSelfClosing := tt == html.SelfClosingTagToken || isHTMLVoidTag(name)

			if inRow && ttNameDepth > 0 && !isSelfClosing {
				ttNameDepth++
			}

			switch {
			case !titleDone && bytes.Equal(name, []byte("title")):
				inTitle = true

			case bytes.Equal(name, []byte("table")):
				if inTable {
					tableNest++
				} else if hasAttr {
					for {
						k, v, more := z.TagAttr()
						if bytes.Equal(k, []byte("class")) && hasTokenClass(v, "table2") {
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
				resetRow()
				inRow = true

			case inRow && bytes.Equal(name, []byte("td")):
				tdIndex++
				inTd = true
				inSeed = false
				inLeech = false
				if hasAttr {
					for {
						k, v, more := z.TagAttr()
						if bytes.Equal(k, []byte("class")) {
							if hasTokenClass(v, "tdseed") {
								inSeed = true
							}
							if hasTokenClass(v, "tdleech") {
								inLeech = true
							}
						}
						if !more {
							break
						}
					}
				}

			case inRow && bytes.Equal(name, []byte("div")) && hasAttr:
				if ttNameDepth == 0 {
					for {
						k, v, more := z.TagAttr()
						if bytes.Equal(k, []byte("class")) && hasTokenClass(v, "tt-name") && !isSelfClosing {
							ttNameDepth = 1
						}
						if !more {
							break
						}
					}
				}

			case inRow && ttNameDepth == 2 && len(name) == 1 && name[0] == 'a' && hasAttr && rowHref == "":
				// Direct child <a> of <div class="tt-name"> (ttNameDepth was incremented from 1 to 2 above).
				for {
					k, v, more := z.TagAttr()
					if bytes.Equal(k, []byte("href")) {
						href := string(v)
						if strings.Contains(href, "-torrent-") {
							rowHref = href
							inRowLink = true
						}
					}
					if !more {
						break
					}
				}
			}

		case html.TextToken:
			txt := z.Text()
			if inTitle && titleBuf.Len() < 128 {
				titleBuf.Write(txt)
			}
			if inRow {
				if inRowLink {
					rowTitle.Write(txt)
				}
				if inTd {
					switch tdIndex {
					case 1:
						cell1.Write(txt)
					case 2:
						cell2.Write(txt)
					}
				}
				if inSeed {
					rowSeed.Write(txt)
				}
				if inLeech {
					rowLeech.Write(txt)
				}
			}

		case html.EndTagToken:
			name, _ := z.TagName()
			if inRow && ttNameDepth > 0 {
				ttNameDepth--
			}
			switch {
			case inTitle && bytes.Equal(name, []byte("title")):
				inTitle = false
				titleDone = true
				if isCloudflareTitle(titleBuf.String()) {
					return nil, ErrBlocked
				}

			case inRowLink && len(name) == 1 && name[0] == 'a':
				inRowLink = false

			case inRow && bytes.Equal(name, []byte("td")):
				inTd = false
				inSeed = false
				inLeech = false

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

func (p *LimeTorrents) ResolveMagnet(ctx context.Context, r Result) (string, error) {
	target, err := url.Parse(r.DetailURL)
	if err != nil {
		return "", ErrResponseFormat
	}
	allowed := false
	for _, base := range p.bases {
		u, err := url.Parse(base)
		if err == nil && target.Host == u.Host && target.Scheme == u.Scheme {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", errors.New("detail page does not belong to this source")
	}
	if cached, ok := sharedMagnetCache.Get(r.DetailURL); ok {
		return cached, nil
	}
	resp, err := fetch(ctx, p.client, r.DetailURL)
	if err != nil {
		return "", err
	}
	defer DrainAndClose(resp.Body)

	magnet, blocked, err := ExtractMagnetFromHTML(resp.Body)
	if err != nil {
		return "", ErrResponseFormat
	}
	if blocked {
		return "", ErrBlocked
	}
	if magnet == "" {
		return "", errors.New("no usable magnet on detail page")
	}
	sharedMagnetCache.Put(r.DetailURL, magnet)
	return magnet, nil
}
