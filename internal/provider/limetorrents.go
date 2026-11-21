package provider

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/PuerkitoBio/goquery"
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
	type pageDoc struct {
		doc  *goquery.Document
		base string
	}
	won, _, err := RaceMirrors(ctx, p.pool, p.bases, func(reqCtx context.Context, base string) (pageDoc, error) {
		base = strings.TrimRight(base, "/")
		resp, err := fetch(reqCtx, p.client, base+path)
		if err != nil {
			return pageDoc{}, err
		}
		doc, parseErr := goquery.NewDocumentFromReader(resp.Body)
		DrainAndClose(resp.Body)
		if parseErr != nil {
			return pageDoc{}, ErrResponseFormat
		}
		if isCloudflareChallenge(doc) {
			return pageDoc{}, ErrBlocked
		}
		if doc.FindMatcher(selLimeTable).Length() == 0 {
			return pageDoc{}, ErrResponseFormat
		}
		return pageDoc{doc: doc, base: base}, nil
	})
	if err != nil {
		return err
	}

	origin, _ := url.Parse(won.base)
	var emitErr error
	won.doc.FindMatcher(selLimeRows).EachWithBreak(func(_ int, row *goquery.Selection) bool {
		link := row.FindMatcher(selLimeLink).First()
		href, _ := link.Attr("href")
		title := strings.TrimSpace(link.Text())
		if title == "" || href == "" {
			return true
		}
		relative, err := url.Parse(href)
		if err != nil {
			return true
		}
		detail := origin.ResolveReference(relative)
		if detail.Scheme != origin.Scheme || detail.Host != origin.Host || !strings.HasSuffix(detail.Path, ".html") {
			return true
		}
		cells := row.FindMatcher(selTd)
		size := strings.TrimSpace(cells.Eq(2).Text())
		category := ""
		added := strings.TrimSpace(cells.Eq(1).Text())
		if i := strings.LastIndex(added, " in "); i >= 0 {
			category = strings.TrimSpace(strings.TrimSuffix(added[i+4:], "."))
		}
		r := Result{
			Title:     title,
			DetailURL: detail.String(),
			Provider:  p.Name(),
			Category:  category,
			Size:      size,
			SizeBytes: parseHumanSize(size),
		}.WithSwarm(row.FindMatcher(selLimeSeed).Text(), row.FindMatcher(selLimeLeech).Text())
		if err := emit(ctx, out, r); err != nil {
			emitErr = err
			return false
		}
		return true
	})
	return emitErr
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
