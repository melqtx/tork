package sources

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/melqtx/tork/internal/config"
)

// DiscoveredIndexer represents one Torznab indexer discovered from Prowlarr,
// Jackett, or a direct Torznab endpoint.
type DiscoveredIndexer struct {
	ID        string
	Name      string
	SearchURL string
	APIKey    string
	Backend   string // "prowlarr", "jackett", or "torznab"
}

// DiscoverIndexers queries a Prowlarr or Jackett base URL (or direct Torznab
// feed) using apiKey and returns all enabled torrent Torznab indexers.
func DiscoverIndexers(ctx context.Context, client *http.Client, rawURL, apiKey string) ([]DiscoveredIndexer, string, error) {
	base := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	apiKey = strings.TrimSpace(apiKey)
	if base == "" {
		return nil, "", errors.New("indexer URL is required")
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, "", errors.New("indexer URL must be a valid http:// or https:// address")
	}
	if apiKey == "" {
		if qKey := strings.TrimSpace(u.Query().Get("apikey")); qKey != "" {
			apiKey = qKey
		}
	}
	if apiKey == "" {
		return nil, "", errors.New("API key is required (--key <api_key>)")
	}
	if client == nil {
		client = &http.Client{Timeout: 12 * time.Second}
	}

	cleanBase := u.Scheme + "://" + u.Host + strings.TrimRight(u.Path, "/")

	// 1. Try Prowlarr API: GET <base>/api/v1/indexer
	if items, err := discoverProwlarr(ctx, client, cleanBase, apiKey); err == nil {
		return items, "prowlarr", nil
	} else if errors.Is(err, errUnauthorized) {
		return nil, "prowlarr", errors.New("Prowlarr rejected the API key (HTTP 401/403)")
	} else if errors.Is(err, errNoEnabledIndexers) {
		return nil, "prowlarr", err
	}

	// 2. Try Jackett Torznab indexers API:
	//    GET <base>/api/v2.0/indexers/all/results/torznab/api?apikey=...&t=indexers&configured=true
	if items, err := discoverJackett(ctx, client, cleanBase, apiKey); err == nil {
		return items, "jackett", nil
	} else if errors.Is(err, errUnauthorized) {
		return nil, "jackett", errors.New("Jackett rejected the API key (HTTP 401/403)")
	} else if errors.Is(err, errNoEnabledIndexers) {
		return nil, "jackett", err
	}

	// 3. Fall back to probing a direct Torznab endpoint (?t=caps&apikey=...).
	if item, err := discoverDirectTorznab(ctx, client, base, apiKey); err == nil {
		return []DiscoveredIndexer{item}, "torznab", nil
	} else if errors.Is(err, errUnauthorized) {
		return nil, "torznab", errors.New("Torznab endpoint rejected the API key")
	}

	return nil, "", fmt.Errorf("could not discover indexers from %s (expected Prowlarr, Jackett, or a Torznab endpoint)", cleanBase)
}

var (
	errUnauthorized      = errors.New("unauthorized")
	errNoEnabledIndexers = errors.New("no enabled indexers")
)

type torznabErrorXML struct {
	Code string `xml:"code,attr"`
}

func isTorznabAuthError(body []byte) bool {
	if !strings.Contains(strings.ToLower(string(body)), "<error") {
		return false
	}
	var e torznabErrorXML
	if xml.Unmarshal(body, &e) == nil {
		return e.Code == "100" || e.Code == "101" || e.Code == "102"
	}
	return false
}

type prowlarrIndexer struct {
	ID       int    `json:"id"`
	Name     string `json:"name"`
	Enable   bool   `json:"enable"`
	Protocol string `json:"protocol"`
}

func discoverProwlarr(ctx context.Context, client *http.Client, base, apiKey string) ([]DiscoveredIndexer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/indexer", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Api-Key", apiKey)
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, errUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	var list []prowlarrIndexer
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&list); err != nil {
		return nil, err
	}
	out := make([]DiscoveredIndexer, 0, len(list))
	seenIDs := map[string]bool{}
	for _, ix := range list {
		if !ix.Enable {
			continue
		}
		if ix.Protocol != "" && !strings.EqualFold(ix.Protocol, "torrent") {
			continue
		}
		name := strings.TrimSpace(ix.Name)
		if name == "" {
			name = fmt.Sprintf("prowlarr-%d", ix.ID)
		}
		slug := slugifyIndexer(name)
		if slug == "" {
			slug = fmt.Sprintf("%d", ix.ID)
		}
		id := uniqueIndexerID("prowlarr-"+slug, seenIDs)
		out = append(out, DiscoveredIndexer{
			ID:        id,
			Name:      name,
			SearchURL: fmt.Sprintf("%s/%d/api", base, ix.ID),
			APIKey:    apiKey,
			Backend:   "prowlarr",
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("Prowlarr returned %w", errNoEnabledIndexers)
	}
	return out, nil
}

type jackettIndexersXML struct {
	Indexers []struct {
		ID         string `xml:"id,attr"`
		Configured string `xml:"configured,attr"`
		Title      string `xml:"title"`
		Type       string `xml:"type"`
	} `xml:"indexer"`
}

func discoverJackett(ctx context.Context, client *http.Client, base, apiKey string) ([]DiscoveredIndexer, error) {
	q := url.Values{}
	q.Set("apikey", apiKey)
	q.Set("t", "indexers")
	q.Set("configured", "true")
	endpoint := base + "/api/v2.0/indexers/all/results/torznab/api?" + q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, errUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if isTorznabAuthError(body) {
		return nil, errUnauthorized
	}
	var parsed jackettIndexersXML
	if err := xml.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	out := make([]DiscoveredIndexer, 0, len(parsed.Indexers))
	seenIDs := map[string]bool{}
	for _, ix := range parsed.Indexers {
		ixID := strings.TrimSpace(ix.ID)
		if ixID == "" {
			continue
		}
		if ix.Configured != "" && !strings.EqualFold(ix.Configured, "true") {
			continue
		}
		name := strings.TrimSpace(ix.Title)
		if name == "" {
			name = ixID
		}
		slug := slugifyIndexer(ixID)
		if slug == "" {
			slug = fmt.Sprintf("%d", len(out)+1)
		}
		id := uniqueIndexerID("jackett-"+slug, seenIDs)
		out = append(out, DiscoveredIndexer{
			ID:        id,
			Name:      name,
			SearchURL: fmt.Sprintf("%s/api/v2.0/indexers/%s/results/torznab/api", base, url.PathEscape(ixID)),
			APIKey:    apiKey,
			Backend:   "jackett",
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("Jackett returned %w", errNoEnabledIndexers)
	}
	return out, nil
}

type torznabCapsXML struct {
	Server struct {
		Title string `xml:"title,attr"`
	} `xml:"server"`
}

func discoverDirectTorznab(ctx context.Context, client *http.Client, base, apiKey string) (DiscoveredIndexer, error) {
	u, err := url.Parse(base)
	if err != nil {
		return DiscoveredIndexer{}, err
	}
	q := u.Query()
	q.Set("t", "caps")
	q.Set("apikey", apiKey)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return DiscoveredIndexer{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return DiscoveredIndexer{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return DiscoveredIndexer{}, errUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return DiscoveredIndexer{}, fmt.Errorf("status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return DiscoveredIndexer{}, err
	}
	if isTorznabAuthError(body) {
		return DiscoveredIndexer{}, errUnauthorized
	}
	if !strings.Contains(strings.ToLower(string(body)), "<caps") {
		return DiscoveredIndexer{}, errors.New("not a torznab caps document")
	}
	var caps torznabCapsXML
	_ = xml.Unmarshal(body, &caps)
	name := strings.TrimSpace(caps.Server.Title)
	if name == "" {
		name = u.Hostname()
	}
	// Strip apikey/t from stored search URL cleanly.
	cleanURL, _ := url.Parse(base)
	cq := cleanURL.Query()
	cq.Del("apikey")
	cq.Del("t")
	cleanURL.RawQuery = cq.Encode()

	id := slugifyIndexer(name)
	if id == "" {
		id = "torznab-feed"
	} else if config.IsBuiltinSource(id) {
		id = "torznab-" + id
	}
	return DiscoveredIndexer{
		ID:        id,
		Name:      name,
		SearchURL: cleanURL.String(),
		APIKey:    apiKey,
		Backend:   "torznab",
	}, nil
}

func slugifyIndexer(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		case !lastDash && b.Len() > 0:
			b.WriteByte('-')
			lastDash = true
		}
		if b.Len() >= 48 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}

func uniqueIndexerID(base string, seen map[string]bool) string {
	if base == "" || config.IsBuiltinSource(base) {
		base = "custom-" + base
	}
	id := base
	for i := 2; seen[id] || config.IsBuiltinSource(id); i++ {
		id = fmt.Sprintf("%s-%d", base, i)
	}
	seen[id] = true
	return id
}

// ImportResult summarizes a Prowlarr/Jackett/Torznab import into config.yaml.
type ImportResult struct {
	Backend string
	Added   []DiscoveredIndexer
	Updated []DiscoveredIndexer
}

// ImportIndexers saves discovered Torznab indexers into cfg (atomically with
// 0600 permissions) and returns which entries were added vs updated.
func ImportIndexers(cfg *config.Config, backend string, items []DiscoveredIndexer) (ImportResult, error) {
	res := ImportResult{Backend: backend}
	for _, item := range items {
		_, exists := cfg.Providers[item.ID]
		pc := config.ProviderConfig{
			Label:     item.Name,
			Type:      "torznab",
			SearchURL: item.SearchURL,
			APIKey:    item.APIKey,
			Enabled:   true,
		}
		if err := cfg.WriteCustomSource(item.ID, pc, exists); err != nil {
			return res, fmt.Errorf("save %s: %w", item.Name, err)
		}
		cfg.Providers[item.ID] = pc
		if exists {
			res.Updated = append(res.Updated, item)
		} else {
			res.Added = append(res.Added, item)
		}
	}
	return res, nil
}
