package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/PuerkitoBio/goquery"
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
	type pageDoc struct {
		doc    *goquery.Document
		mirror string
	}
	won, _, err := RaceMirrors(ctx, x.pool, x.mirrors, func(reqCtx context.Context, mirror string) (pageDoc, error) {
		u := fmt.Sprintf("%s/search/%s/1/", mirror, escaped)
		resp, err := fetch(reqCtx, x.client, u)
		if err != nil {
			return pageDoc{}, err
		}
		doc, parseErr := goquery.NewDocumentFromReader(resp.Body)
		DrainAndClose(resp.Body)
		if parseErr != nil {
			return pageDoc{}, fmt.Errorf("1337x: parse html: %w", parseErr)
		}
		if isCloudflareChallenge(doc) {
			return pageDoc{}, fmt.Errorf("%s: %w", mirror, ErrBlocked)
		}
		if doc.FindMatcher(selX1337Table).Length() == 0 && !strings.Contains(strings.ToLower(doc.FindMatcher(selX1337NoResults).Text()), "no results") {
			return pageDoc{}, ErrResponseFormat
		}
		return pageDoc{doc: doc, mirror: mirror}, nil
	})
	if err != nil {
		return err
	}
	return x.parseSearchPage(ctx, won.doc, won.mirror, out)
}

func (x *X1337) parseSearchPage(ctx context.Context, doc *goquery.Document, mirror string, out chan<- Result) error {
	var emitErr error
	doc.FindMatcher(selX1337Rows).EachWithBreak(func(_ int, row *goquery.Selection) bool {
		link := row.FindMatcher(selX1337NameLinks).FilterFunction(func(_ int, s *goquery.Selection) bool {
			href, _ := s.Attr("href")
			return strings.HasPrefix(href, "/torrent/")
		}).First()
		title := strings.TrimSpace(link.Text())
		href, _ := link.Attr("href")
		if title == "" || href == "" {
			return true
		}

		// size cell nests a span with the seeder count; keep only the leading text
		sizeCell := row.FindMatcher(selX1337SizeCell).Clone()
		sizeCell.FindMatcher(selX1337Span).Remove()
		size := strings.TrimSpace(sizeCell.Text())
		r := Result{
			Title:     title,
			Size:      size,
			SizeBytes: parseHumanSize(size),
			DetailURL: mirror + href,
			Provider:  x.Name(),
			Category:  iconCategory(row),
		}.WithSwarm(row.FindMatcher(selX1337Seeds).Text(), row.FindMatcher(selX1337Leeches).Text())
		if err := emit(ctx, out, r); err != nil {
			emitErr = err
			return false
		}
		return true
	})
	return emitErr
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

// iconCategory reads 1337x's per-row category from the name cell's icon class
// (the site tags each row with e.g. "flaticon-movie" or "flaticon-xxx"); the
// suffix is returned as the category so adult rows are caught even though 1337x
// exposes no other category field. Best-effort: empty when the icon is absent.
func iconCategory(row *goquery.Selection) string {
	cls, ok := row.FindMatcher(selX1337Icon).First().Attr("class")
	if !ok {
		return ""
	}
	for _, c := range strings.Fields(cls) {
		if suffix, found := strings.CutPrefix(c, "flaticon-"); found {
			return suffix
		}
	}
	return ""
}

func isCloudflareChallenge(doc *goquery.Document) bool {
	title := strings.ToLower(doc.FindMatcher(selTitle).Text())
	return strings.Contains(title, "just a moment") || strings.Contains(title, "attention required")
}
