package provider

import (
	"container/list"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/cascadia"
	"golang.org/x/net/html"
)

// Pre-compiled CSS selectors avoid re-parsing selector strings on every search
// page and every table row.
var (
	selTitle = cascadia.MustCompile("title")

	// Knaben selectors
	selTable        = cascadia.MustCompile("table")
	selTheadTh      = cascadia.MustCompile("thead th")
	selTbody        = cascadia.MustCompile("tbody")
	selTbodyTr      = cascadia.MustCompile("tbody tr")
	selKnabenRow    = cascadia.MustCompile("tbody tr[data-id]")
	selMagnetAnchor = cascadia.MustCompile(`a[href^="magnet:"]`)
	selTd           = cascadia.MustCompile("td")
	selBrowseAnchor = cascadia.MustCompile(`a[href^="/browse/"]`)

	// 1337x selectors
	selX1337Table     = cascadia.MustCompile("table.table-list")
	selX1337NoResults = cascadia.MustCompile(".box-info-detail")
	selX1337Rows      = cascadia.MustCompile("table.table-list tbody tr")
	selX1337NameLinks = cascadia.MustCompile("td.name a")
	selX1337SizeCell  = cascadia.MustCompile("td.size")
	selX1337Span      = cascadia.MustCompile("span")
	selX1337Seeds     = cascadia.MustCompile("td.seeds")
	selX1337Leeches   = cascadia.MustCompile("td.leeches")
	selX1337Icon      = cascadia.MustCompile("td.coll-1 a.icon i")

	// EZTV HTML selectors
	selEZTVTable  = cascadia.MustCompile("table.forum_header_border")
	selEZTVRows   = cascadia.MustCompile("table.forum_header_border tr.forum_header_border, table.forum_header_border tr[name=hover]")
	selEZTVEpInfo = cascadia.MustCompile("td a.epinfo")
	selEZTVMagnet = cascadia.MustCompile("td a.magnet")

	// LimeTorrents selectors
	selLimeTable = cascadia.MustCompile("table.table2")
	selLimeRows  = cascadia.MustCompile("table.table2 tr")
	selLimeLink  = cascadia.MustCompile(`div.tt-name > a[href*="-torrent-"]`)
	selLimeSeed  = cascadia.MustCompile(".tdseed")
	selLimeLeech = cascadia.MustCompile(".tdleech")
)

// ExtractMagnetFromHTML streams HTML tokens using golang.org/x/net/html and
// stops on the very first <a> tag whose href is a valid magnet URI (carrying a
// valid infohash). Also detects Cloudflare challenge pages via <title>.
// Avoids building a full DOM tree on detail pages.
func ExtractMagnetFromHTML(r io.Reader) (magnet string, blocked bool, err error) {
	z := html.NewTokenizer(r)
	inTitle := false
	var titleBuf strings.Builder
	titleDone := false

	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			if z.Err() == io.EOF {
				return "", blocked, nil
			}
			return "", blocked, z.Err()

		case html.StartTagToken, html.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			if len(name) == 1 && name[0] == 'a' && hasAttr {
				for {
					key, val, more := z.TagAttr()
					if len(key) == 4 && string(key) == "href" {
						href := string(val)
						if hasMagnetPrefix(href) && ExtractInfoHashHex(href) != "" {
							return href, false, nil
						}
					}
					if !more {
						break
					}
				}
			} else if !titleDone && len(name) == 5 && string(name) == "title" {
				inTitle = true
			}

		case html.TextToken:
			if inTitle && titleBuf.Len() < 128 {
				titleBuf.Write(z.Text())
			}

		case html.EndTagToken:
			if inTitle {
				name, _ := z.TagName()
				if len(name) == 5 && string(name) == "title" {
					inTitle = false
					titleDone = true
					lower := strings.ToLower(titleBuf.String())
					if strings.Contains(lower, "just a moment") || strings.Contains(lower, "attention required") {
						blocked = true
					}
				}
			}
		}
	}
}

// magnetLRU is a bounded thread-safe LRU cache mapping detailURL -> magnet URI
// so repeated ResolveMagnet calls (e.g. preview/copy then download) never
// re-fetch the detail page.
type magnetLRU struct {
	mu      sync.Mutex
	cap     int
	ttl     time.Duration
	entries map[string]*list.Element
	order   *list.List
}

type magnetLRUEntry struct {
	key       string
	magnet    string
	expiresAt time.Time
}

func newMagnetLRU(capacity int, ttl time.Duration) *magnetLRU {
	return &magnetLRU{
		cap:     capacity,
		ttl:     ttl,
		entries: make(map[string]*list.Element, capacity),
		order:   list.New(),
	}
}

func (c *magnetLRU) Get(detailURL string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[detailURL]
	if !ok {
		return "", false
	}
	ent := el.Value.(*magnetLRUEntry)
	if time.Now().After(ent.expiresAt) {
		c.order.Remove(el)
		delete(c.entries, detailURL)
		return "", false
	}
	c.order.MoveToFront(el)
	return ent.magnet, true
}

func (c *magnetLRU) Put(detailURL, magnet string) {
	if detailURL == "" || magnet == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[detailURL]; ok {
		ent := el.Value.(*magnetLRUEntry)
		ent.magnet = magnet
		ent.expiresAt = time.Now().Add(c.ttl)
		c.order.MoveToFront(el)
		return
	}
	if c.order.Len() >= c.cap {
		oldest := c.order.Back()
		if oldest != nil {
			c.order.Remove(oldest)
			delete(c.entries, oldest.Value.(*magnetLRUEntry).key)
		}
	}
	el := c.order.PushFront(&magnetLRUEntry{
		key:       detailURL,
		magnet:    magnet,
		expiresAt: time.Now().Add(c.ttl),
	})
	c.entries[detailURL] = el
}

var sharedMagnetCache = newMagnetLRU(512, 30*time.Minute)

// parseUploadTime parses common timestamp formats returned by torrent indexes:
// unix seconds, RFC3339, RFC1123Z, RFC1123, RFC822Z, and YYYY-MM-DD.
func parseUploadTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	// Fast path: unix epoch seconds (9-11 digits).
	if len(s) >= 9 && len(s) <= 11 {
		if ts, err := strconv.ParseInt(s, 10, 64); err == nil && ts > 0 {
			return time.Unix(ts, 0).UTC()
		}
	}
	for _, layout := range []string{
		time.RFC3339,
		time.RFC3339Nano,
		time.RFC1123Z,
		time.RFC1123,
		"Mon, 2 Jan 2006 15:04:05 -0700",
		"Mon, 2 Jan 2006 15:04:05 MST",
		time.RFC822Z,
		time.RFC822,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}
