package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"unicode"
)

// RARBG uses TheRARBG's public search API. This is TheRARBG, not the original
// RARBG service. No account or separate indexer manager is required.
type RARBG struct {
	client *http.Client
	bases  []string
	pool   *MirrorPool
}

func NewRARBG(client *http.Client, bases ...string) *RARBG {
	if client == nil {
		client = DefaultClient
	}
	if len(bases) == 0 {
		bases = []string{"https://therarbg.to", "https://therarbg.com"}
	}
	clean := make([]string, 0, len(bases))
	for _, b := range bases {
		if b = strings.TrimRight(strings.TrimSpace(b), "/"); b != "" {
			clean = append(clean, b)
		}
	}
	if len(clean) == 0 {
		clean = []string{"https://therarbg.to", "https://therarbg.com"}
	}
	return &RARBG{client: client, bases: clean, pool: NewMirrorPool("therarbg")}
}
func (*RARBG) Name() string { return "therarbg" }

type rarbgItem struct {
	Title    string    `json:"n"`
	Category string    `json:"c"`
	Hash     string    `json:"h"`
	Size     int64     `json:"s"`
	Seeders  apiNumber `json:"se"`
	Leechers apiNumber `json:"le"`
}

func (p *RARBG) Search(ctx context.Context, query string, out chan<- Result) error {
	// Colons delimit API options. Keep search text from becoming API syntax, and
	// normalize punctuation the same way the site's free-text search does.
	query = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return ' '
	}, query)), " ")
	if query == "" {
		return nil
	}
	path := "/get-posts/order:-se:keywords:" + url.PathEscape(query) + ":paginate_by:100:format:json/"
	results, _, err := RaceMirrors(ctx, p.pool, p.bases, func(reqCtx context.Context, base string) ([]Result, error) {
		u := strings.TrimRight(base, "/") + path
		resp, err := fetch(reqCtx, p.client, u)
		if err != nil {
			return nil, err
		}
		defer DrainAndClose(resp.Body)

		var body struct {
			Results *[]rarbgItem `json:"results"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body.Results == nil {
			return nil, ErrResponseFormat
		}
		rows := make([]Result, 0, len(*body.Results))
		for _, item := range *body.Results {
			if strings.TrimSpace(item.Title) == "" {
				continue
			}
			hash := NormalizeInfoHashHex(strings.TrimSpace(item.Hash))
			if hash == "" {
				continue
			}
			r := Result{
				Title:          item.Title,
				Category:       item.Category,
				Magnet:         BuildMagnet(hash, item.Title, DefaultTrackers),
				InfoHashHex:    hash,
				CachedTrackers: DefaultTrackers,
				TrackerCount:   len(DefaultTrackers),
				SizeBytes:      max(0, item.Size),
				Provider:       p.Name(),
			}.WithSwarm(string(item.Seeders), string(item.Leechers))
			if r.SizeBytes > 0 {
				r.Size = humanSize(r.SizeBytes)
			}
			rows = append(rows, r)
		}
		if len(*body.Results) > 0 && len(rows) == 0 {
			return nil, ErrResponseFormat
		}
		return rows, nil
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
