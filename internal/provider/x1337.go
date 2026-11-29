package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/net/html"
)

// X1337 scrapes 1337x. Search results carry only a DetailURL; the magnet is
// resolved lazily via ResolveMagnet when the user selects a row. Cloudflare
// blocks surface as ErrBlocked and mirrors are raced via hedged MirrorPool.
type X1337 struct {
	client  *http.Client
	mirrors []string
	pool    *MirrorPool
}

// Public domains listed by 1337x's official status page. Explicit custom
// mirrors stay isolated; old built-in lists also gain the maintained aliases.
var x1337Mirrors = []string{"https://1337x.to", "https://1337x.st", "https://x1337x.ws", "https://x1337x.eu", "https://x1337x.cc"}

func NewX1337(client *http.Client, mirrors []string) *X1337 {
	if client == nil {
		client = DefaultClient
	}
	builtinOnly := true
	for _, mirror := range mirrors {
		known := false
		for _, builtin := range x1337Mirrors {
			if strings.TrimRight(mirror, "/") == builtin {
				known = true
				break
			}
		}
		if !known {
			builtinOnly = false
			break
		}
	}
	var clean []string
	seen := map[string]bool{}
	if builtinOnly {
		mirrors = append(append([]string(nil), mirrors...), x1337Mirrors...)
	}
	for _, mirror := range mirrors {
		mirror = strings.TrimRight(mirror, "/")
		if mirror != "" && !seen[mirror] {
			clean = append(clean, mirror)
			seen[mirror] = true
		}
	}
	return &X1337{client: client, mirrors: clean, pool: NewMirrorPool("1337x")}
}

func (x *X1337) Name() string { return "1337x" }

func (x *X1337) orderedMirrors() []string {
	return x.pool.Ordered(x.mirrors)
}

func (x *X1337) Search(ctx context.Context, query string, out chan<- Result) error {
	if len(x.mirrors) == 0 {
		return errors.New("1337x: no mirrors configured")
	}
	escaped := url.PathEscape(query)
	won, _, err := RaceMirrors(ctx, x.pool, x.mirrors, func(reqCtx context.Context, mirror string) ([]Result, error) {
		u := fmt.Sprintf("%s/search/%s/1/", mirror, escaped)
		resp, err := fetch(reqCtx, x.client, u)
		if err != nil {
			return nil, err
		}
		rows, parseErr := parseX1337HTML(resp.Body, mirror, x.Name())
		DrainAndClose(resp.Body)
		if parseErr != nil {
			if errors.Is(parseErr, ErrBlocked) {
				return nil, fmt.Errorf("%s: %w", mirror, ErrBlocked)
			}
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

// parseX1337HTML streams 1337x search HTML without building a DOM tree.
func parseX1337HTML(r io.Reader, mirror, provName string) ([]Result, error) {
	z := html.NewTokenizer(r)

	inTitle := false
	var titleBuf strings.Builder
	titleDone := false

	hasTable := false
	inTable := false
	tableNest := 0
	inTbody := false

	boxDetailDepth := 0
	hasNoResults := false
	var boxDetailBuf strings.Builder

	// Per-row state
	inRow := false
	type tdKind uint8
	const (
		tdOther tdKind = iota
		tdName
		tdSeeds
		tdLeeches
		tdSize
	)
	curTd := tdOther
	inColl1 := false
	inIconAnchor := false
	inTorrentAnchor := false
	sizeSpanDepth := 0

	var (
		rowHref     string
		rowTitle    strings.Builder
		rowCategory string
		rowSeeds    strings.Builder
		rowLeeches  strings.Builder
		rowSize     strings.Builder
	)

	var results []Result

	flushRow := func() {
		if !inRow {
			return
		}
		inRow = false
		title := strings.TrimSpace(rowTitle.String())
		if title == "" || rowHref == "" {
			return
		}
		size := strings.TrimSpace(rowSize.String())
		results = append(results, Result{
			Title:     title,
			Size:      size,
			SizeBytes: parseHumanSize(size),
			DetailURL: mirror + rowHref,
			Provider:  provName,
			Category:  rowCategory,
		}.WithSwarm(rowSeeds.String(), rowLeeches.String()))
	}

	resetRow := func() {
		curTd = tdOther
		inColl1 = false
		inIconAnchor = false
		inTorrentAnchor = false
		sizeSpanDepth = 0
		rowHref = ""
		rowTitle.Reset()
		rowCategory = ""
		rowSeeds.Reset()
		rowLeeches.Reset()
		rowSize.Reset()
	}

	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			if z.Err() == io.EOF {
				flushRow()
				if !hasTable && !hasNoResults {
					return nil, ErrResponseFormat
				}
				return results, nil
			}
			return nil, fmt.Errorf("1337x: parse html: %w", z.Err())

		case html.StartTagToken, html.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			isSelfClosing := tt == html.SelfClosingTagToken || isHTMLVoidTag(name)

			if boxDetailDepth > 0 && !isSelfClosing {
				boxDetailDepth++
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
						if bytes.Equal(k, []byte("class")) && hasTokenClass(v, "table-list") {
							hasTable = true
							inTable = true
							tableNest = 1
						}
						if !more {
							break
						}
					}
				}

			case inTable && tableNest == 1 && bytes.Equal(name, []byte("tbody")):
				inTbody = true

			case inTbody && tableNest == 1 && bytes.Equal(name, []byte("tr")):
				flushRow()
				resetRow()
				inRow = true

			case inRow && bytes.Equal(name, []byte("td")):
				curTd = tdOther
				inColl1 = false
				sizeSpanDepth = 0
				if hasAttr {
					for {
						k, v, more := z.TagAttr()
						if bytes.Equal(k, []byte("class")) {
							if hasTokenClass(v, "coll-1") {
								inColl1 = true
							}
							switch {
							case hasTokenClass(v, "name"):
								curTd = tdName
							case hasTokenClass(v, "seeds"):
								curTd = tdSeeds
							case hasTokenClass(v, "leeches"):
								curTd = tdLeeches
							case hasTokenClass(v, "size"):
								curTd = tdSize
							}
						}
						if !more {
							break
						}
					}
				}

			case inRow && len(name) == 1 && name[0] == 'a' && hasAttr:
				var href string
				var isIcon bool
				for {
					k, v, more := z.TagAttr()
					if bytes.Equal(k, []byte("href")) {
						href = string(v)
					} else if bytes.Equal(k, []byte("class")) && hasTokenClass(v, "icon") {
						isIcon = true
					}
					if !more {
						break
					}
				}
				if inColl1 && isIcon {
					inIconAnchor = true
				}
				if curTd == tdName && rowHref == "" && strings.HasPrefix(href, "/torrent/") {
					rowHref = href
					inTorrentAnchor = true
				}

			case inRow && inIconAnchor && len(name) == 1 && name[0] == 'i' && hasAttr && rowCategory == "":
				for {
					k, v, more := z.TagAttr()
					if bytes.Equal(k, []byte("class")) {
						rowCategory = extractFlaticonCategory(string(v))
					}
					if !more {
						break
					}
				}

			case inRow && curTd == tdSize && bytes.Equal(name, []byte("span")) && !isSelfClosing:
				sizeSpanDepth++

			default:
				if !hasNoResults && boxDetailDepth == 0 && hasAttr {
					for {
						k, v, more := z.TagAttr()
						if bytes.Equal(k, []byte("class")) && hasTokenClass(v, "box-info-detail") {
							if !isSelfClosing {
								boxDetailDepth = 1
								boxDetailBuf.Reset()
							}
						}
						if !more {
							break
						}
					}
				}
			}

		case html.TextToken:
			txt := z.Text()
			if inTitle && titleBuf.Len() < 128 {
				titleBuf.Write(txt)
			}
			if boxDetailDepth > 0 && !hasTable && boxDetailBuf.Len() < 4096 {
				boxDetailBuf.Write(txt)
			}
			if inRow {
				switch {
				case inTorrentAnchor:
					rowTitle.Write(txt)
				case curTd == tdSeeds:
					rowSeeds.Write(txt)
				case curTd == tdLeeches:
					rowLeeches.Write(txt)
				case curTd == tdSize && sizeSpanDepth == 0:
					rowSize.Write(txt)
				}
			}

		case html.EndTagToken:
			name, _ := z.TagName()
			if boxDetailDepth > 0 {
				boxDetailDepth--
				if boxDetailDepth == 0 && strings.Contains(strings.ToLower(boxDetailBuf.String()), "no results") {
					hasNoResults = true
				}
			}
			switch {
			case inTitle && bytes.Equal(name, []byte("title")):
				inTitle = false
				titleDone = true
				if isCloudflareTitle(titleBuf.String()) {
					return nil, ErrBlocked
				}

			case inRow && len(name) == 1 && name[0] == 'a':
				inIconAnchor = false
				inTorrentAnchor = false

			case inRow && curTd == tdSize && sizeSpanDepth > 0 && bytes.Equal(name, []byte("span")):
				sizeSpanDepth--

			case inRow && bytes.Equal(name, []byte("td")):
				curTd = tdOther
				inColl1 = false
				inIconAnchor = false
				inTorrentAnchor = false
				sizeSpanDepth = 0

			case inRow && bytes.Equal(name, []byte("tr")):
				flushRow()

			case inTbody && tableNest == 1 && bytes.Equal(name, []byte("tbody")):
				flushRow()
				inTbody = false

			case inTable && bytes.Equal(name, []byte("table")):
				tableNest--
				if tableNest == 0 {
					flushRow()
					inTable = false
					inTbody = false
				}
			}
		}
	}
}

// ResolveMagnet fetches the detail page using a streaming HTML tokenizer (no
// DOM construction) and caches resolved magnets in an in-memory LRU so repeated
// actions on the same row never re-fetch.
func (x *X1337) ResolveMagnet(ctx context.Context, r Result) (string, error) {
	if cached, ok := sharedMagnetCache.Get(r.DetailURL); ok {
		return cached, nil
	}
	resp, err := fetch(ctx, x.client, r.DetailURL)
	if err != nil {
		return "", err
	}
	defer DrainAndClose(resp.Body)

	magnet, blocked, err := ExtractMagnetFromHTML(resp.Body)
	if err != nil {
		return "", fmt.Errorf("1337x: parse detail page: %w", err)
	}
	if blocked {
		return "", fmt.Errorf("%s: %w", r.DetailURL, ErrBlocked)
	}
	if magnet == "" {
		return "", errors.New("1337x: no magnet link on detail page")
	}
	sharedMagnetCache.Put(r.DetailURL, magnet)
	return magnet, nil
}

// extractFlaticonCategory reads 1337x's per-row category from an icon's class
// attribute (e.g. "flaticon-movie" or "flaticon-xxx"); the suffix is returned
// so adult rows are caught even though 1337x exposes no other category field.
func extractFlaticonCategory(cls string) string {
	for _, c := range strings.Fields(cls) {
		if suffix, found := strings.CutPrefix(c, "flaticon-"); found {
			return suffix
		}
	}
	return ""
}
