package autopilot

import (
	"fmt"
	"sort"
	"strings"

	"github.com/anacrolix/torrent/metainfo"

	"github.com/melqtx/tork/internal/provider"
	"github.com/melqtx/tork/internal/rank"
)

// Pick is a chosen download with the reasoning behind it.
type Pick struct {
	Result provider.Result
	Tags   rank.Tags
	Score  float64
	Reason string
}

// Plan is the explainable result of an autopilot decision. Rejected contains
// calm aggregate reasons rather than a wall of every discarded release.
type Plan struct {
	Picks      []Pick
	Rejected   map[string]int
	TotalBytes int64
	Queued     int
	Outcome    string
}

type scoredCandidate struct {
	pick  Pick
	match rank.QueryMatch
}

type episodeKey struct {
	season int
	ep     int
}

func prepareIntentQuery(in Intent) rank.PreparedQuery {
	pq := rank.PrepareQuery(in.Query)
	if in.WantRes != rank.ResUnknown && pq.Tags.Resolution == rank.ResUnknown {
		pq.Tags.Resolution = in.WantRes
	}
	if in.WantSource != rank.SrcUnknown && pq.Tags.Source == rank.SrcUnknown {
		pq.Tags.Source = in.WantSource
	}
	if in.WantCodec != "" && pq.Tags.Codec == "" {
		pq.Tags.Codec = in.WantCodec
	}
	if in.Year != "" && pq.Year == "" {
		pq.Year = in.Year
	}
	if in.Season > 0 && pq.Season == 0 {
		pq.Season = in.Season
		pq.Tags.Season = in.Season
	}
	if in.Episode > 0 && pq.Episode == 0 {
		pq.Episode = in.Episode
		pq.Tags.Episode = in.Episode
	}
	return pq
}

// BuildPlan applies safety constraints and query-relevance filtering before the
// normal deterministic selector, then accounts for everything it did not choose.
func BuildPlan(results []provider.Result, in Intent, w rank.Weights, known map[metainfo.Hash]bool) Plan {
	plan := Plan{Rejected: map[string]int{}}
	pq := prepareIntentQuery(in)
	eligible := make([]provider.Result, 0, len(results))
	for _, r := range results {
		switch {
		case r.Seeders < in.MinSeeders:
			plan.Rejected["below seeder minimum"]++
		case in.MaxSizeBytes > 0 && r.SizeBytes <= 0:
			plan.Rejected["size unknown"]++
		case in.MaxSizeBytes > 0 && r.SizeBytes > in.MaxSizeBytes:
			plan.Rejected["over size limit"]++
		case len(in.Categories) > 0 && !categoryAllowed(r.Category, in.Categories):
			plan.Rejected["category not allowed"]++
		case resultKnown(r, known):
			plan.Rejected["already queued"]++
		default:
			t := rank.Parse(r.Title)
			if rank.IsHardFake(rank.SuspiciousReasons(r, t)) {
				plan.Rejected["suspicious or fake release"]++
				continue
			}
			_, match := rank.ScoreQuery(pq, r, t, w)
			if match.Excluded || (len(pq.Tokens) > 0 && !match.Matched) {
				plan.Rejected["title does not match query"]++
				continue
			}
			eligible = append(eligible, r)
		}
	}

	selectionIntent := in
	selectionIntent.MinSeeders = 0
	plan.Picks = Select(eligible, selectionIntent, w, nil)
	selected := map[string]bool{}
	for _, p := range plan.Picks {
		selected[resultIdentity(p.Result)] = true
		plan.TotalBytes += p.Result.SizeBytes
	}
	for _, r := range eligible {
		if !selected[resultIdentity(r)] {
			plan.Rejected["lower-ranked alternative or cap"]++
		}
	}
	return plan
}

func resultKnown(r provider.Result, known map[metainfo.Hash]bool) bool {
	h, ok := infoHash(r)
	return ok && known[h]
}

func resultIdentity(r provider.Result) string {
	return r.Provider + "\x00" + r.Magnet + "\x00" + r.DetailURL + "\x00" + r.Title
}

// categoryAllowed matches a provider category against the allowlist by whole
// hierarchy segments, never substrings, so "movies" admits "Movies > HD" but
// not "XXX Movies". Comparison ignores a trailing plural so 1337x's singular
// labels ("movie") match the documented allowlist spelling ("movies").
func categoryAllowed(category string, allowed []string) bool {
	segments := categorySegments(category)
	if len(segments) == 0 {
		return false
	}
	for _, want := range allowed {
		want = normalizeCategory(want)
		if want == "" {
			continue
		}
		for _, segment := range segments {
			if segment == want {
				return true
			}
		}
	}
	return false
}

// categorySegments splits hierarchical labels such as "Movies > HD",
// "movies/hd", or nyaa's "Anime - English-translated". A compound label with
// no separator ("XXX Movies") stays one segment.
func categorySegments(category string) []string {
	category = strings.ReplaceAll(category, " - ", ">")
	parts := strings.FieldsFunc(category, func(r rune) bool {
		return r == '>' || r == '/' || r == ',' || r == '|'
	})
	segments := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = normalizeCategory(part); part != "" {
			segments = append(segments, part)
		}
	}
	return segments
}

func normalizeCategory(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	return strings.TrimSuffix(s, "s")
}

// Select turns raw search results into a deduplicated set of best-choice
// downloads honoring the intent. `known` holds infohashes already present so
// autopilot never re-queues an existing download. Pure and deterministic.
func Select(results []provider.Result, in Intent, w rank.Weights, known map[metainfo.Hash]bool) []Pick {
	maxDownloads := in.Max
	if maxDownloads <= 0 {
		if in.AllSeasons || (in.Season > 0 && in.Episode == 0) || in.Plural {
			maxDownloads = 10
		} else {
			maxDownloads = 1
		}
	}

	pq := prepareIntentQuery(in)

	// 1. Relevance-aware scoring + seeder floor + fake/off-topic rejection
	cands := make([]scoredCandidate, 0, len(results))
	for _, r := range results {
		if r.Seeders < in.MinSeeders {
			continue
		}
		t := rank.Parse(r.Title)
		if rank.IsHardFake(rank.SuspiciousReasons(r, t)) {
			continue
		}
		score, match := rank.ScoreQuery(pq, r, t, w)
		if match.Excluded || (len(pq.Tokens) > 0 && !match.Matched) {
			continue
		}
		cands = append(cands, scoredCandidate{
			pick:  Pick{Result: r, Tags: t, Score: score},
			match: match,
		})
	}

	// 2. Best candidate per source group (title + year + season/ep + resolution)
	best := map[string]scoredCandidate{}
	for _, c := range cands {
		k := rank.GroupKey(c.pick.Result.Title, c.pick.Tags)
		if e, ok := best[k]; !ok || c.pick.Score > e.pick.Score ||
			(c.pick.Score == e.pick.Score && resultIdentity(c.pick.Result) < resultIdentity(e.pick.Result)) {
			best[k] = c
		}
	}
	groups := make([]scoredCandidate, 0, len(best))
	for _, g := range best {
		groups = append(groups, g)
	}
	sort.SliceStable(groups, func(i, j int) bool {
		if groups[i].pick.Score != groups[j].pick.Score {
			return groups[i].pick.Score > groups[j].pick.Score
		}
		return resultIdentity(groups[i].pick.Result) < resultIdentity(groups[j].pick.Result)
	})

	// 3. Resolution preference: within each content, drop non-matching
	//    resolutions unless nothing matches (fallback keeps the best available)
	if in.WantRes != rank.ResUnknown {
		groups = preferResolution(groups, in.WantRes)
	}

	// 4. Selection
	sel := &selector{maxDownloads: maxDownloads, known: known}
	if in.Episode > 0 {
		return sel.singleEpisode(groups, in)
	}
	if in.AllSeasons || in.Season > 0 {
		return sel.seasons(groups, in)
	}
	return sel.byContent(groups, in)
}

type selector struct {
	maxDownloads int
	known        map[metainfo.Hash]bool
	usedHash     map[metainfo.Hash]bool
	picks        []Pick
}

func (s *selector) add(p Pick, reason string) bool {
	if s.usedHash == nil {
		s.usedHash = map[metainfo.Hash]bool{}
	}
	if h, ok := infoHash(p.Result); ok {
		if s.known[h] || s.usedHash[h] {
			return false
		}
		s.usedHash[h] = true
	}
	p.Reason = reason
	s.picks = append(s.picks, p)
	return true
}

func (s *selector) full() bool { return len(s.picks) >= s.maxDownloads }

// byContent picks the single best group per distinct content (one per movie).
// For single-title non-plural queries where an exact title match exists, it
// stops after picking the single best matching release so spin-offs and extras
// are not downloaded alongside the requested title.
func (s *selector) byContent(groups []scoredCandidate, in Intent) []Pick {
	seen := map[string]bool{}
	for _, g := range groups {
		if s.full() {
			break
		}
		ck := rank.ContentKey(g.pick.Result.Title, g.pick.Tags)
		if seen[ck] {
			continue
		}
		seen[ck] = true
		if s.add(g.pick, reasonFor(g.pick, in)) {
			if g.match.Exact && !in.Plural && !in.AllSeasons && in.Season == 0 {
				break
			}
		}
	}
	return s.picks
}

// singleEpisode picks the single best release covering a requested episode
// (preferring an explicit episode release over a full season pack).
func (s *selector) singleEpisode(groups []scoredCandidate, in Intent) []Pick {
	// Pass 1: exact episode (or multi-episode range containing it)
	for _, g := range groups {
		t := g.pick.Tags
		if in.Season > 0 && t.Season > 0 && t.Season != in.Season {
			continue
		}
		epMatch := t.Episode == in.Episode ||
			(t.Episode > 0 && t.EpisodeEnd >= in.Episode && t.Episode <= in.Episode)
		if epMatch && s.add(g.pick, reasonFor(g.pick, in)) {
			return s.picks
		}
	}
	// Pass 2: fallback to a season pack covering the requested season
	if in.Season > 0 {
		for _, g := range groups {
			if g.pick.Tags.IsPack() && covers(g.pick.Tags, in.Season) {
				if s.add(g.pick, reasonFor(g.pick, in)) {
					return s.picks
				}
			}
		}
	}
	return s.picks
}

// seasons covers whole series/seasons, preferring packs over individual episodes.
// When no season pack exists, it collects every distinct episode (E01..En) up
// to maxDownloads rather than stopping after a single episode.
func (s *selector) seasons(groups []scoredCandidate, in Intent) []Pick {
	// A complete/range pack covers everything: take the best one and stop.
	if in.AllSeasons {
		for _, g := range groups {
			if g.pick.Tags.Complete || g.pick.Tags.SeasonEnd > 0 {
				if s.add(g.pick, reasonFor(g.pick, in)) {
					return s.picks
				}
			}
		}
	}

	// First pass: season packs
	coveredPack := map[int]bool{}
	for _, g := range groups {
		if s.full() {
			return s.picks
		}
		t := g.pick.Tags
		if !t.IsPack() || t.Season == 0 {
			continue
		}
		if in.Season > 0 && !covers(t, in.Season) {
			continue
		}
		if coveredPack[t.Season] {
			continue
		}
		if s.add(g.pick, reasonFor(g.pick, in)) {
			endSeason := t.Season
			if t.SeasonEnd > endSeason {
				endSeason = t.SeasonEnd
			}
			for sn := t.Season; sn <= endSeason; sn++ {
				coveredPack[sn] = true
			}
		}
	}

	// Second pass: individual (or multi-episode) releases for seasons still uncovered.
	// Keyed by (season, episode) so every episode E01..En of an uncovered season is collected.
	epStartIdx := len(s.picks)
	coveredEp := map[episodeKey]bool{}
	for _, g := range groups {
		if s.full() {
			break
		}
		t := g.pick.Tags
		if t.Season == 0 || t.Episode == 0 || t.IsPack() {
			continue
		}
		if in.Season > 0 && t.Season != in.Season {
			continue
		}
		if coveredPack[t.Season] {
			continue
		}
		epEnd := t.Episode
		if t.EpisodeEnd > epEnd {
			epEnd = t.EpisodeEnd
		}
		allCovered := true
		for ep := t.Episode; ep <= epEnd; ep++ {
			if !coveredEp[episodeKey{season: t.Season, ep: ep}] {
				allCovered = false
				break
			}
		}
		if allCovered {
			continue
		}
		if s.add(g.pick, reasonFor(g.pick, in)) {
			for ep := t.Episode; ep <= epEnd; ep++ {
				coveredEp[episodeKey{season: t.Season, ep: ep}] = true
			}
		}
	}

	// Order collected individual episodes naturally by (season, episode).
	if len(s.picks)-epStartIdx > 1 {
		eps := s.picks[epStartIdx:]
		sort.SliceStable(eps, func(i, j int) bool {
			if eps[i].Tags.Season != eps[j].Tags.Season {
				return eps[i].Tags.Season < eps[j].Tags.Season
			}
			return eps[i].Tags.Episode < eps[j].Tags.Episode
		})
	}
	return s.picks
}

// covers reports whether a pack's season span includes season n.
func covers(t rank.Tags, n int) bool {
	if t.SeasonEnd > 0 {
		return t.Season <= n && n <= t.SeasonEnd
	}
	if t.Complete {
		return true
	}
	return t.Season == n
}

// preferResolution keeps, per content, only groups matching want when at least
// one does; otherwise the content's groups pass through untouched (fallback).
func preferResolution(groups []scoredCandidate, want rank.Resolution) []scoredCandidate {
	hasMatch := map[string]bool{}
	for _, g := range groups {
		if g.pick.Tags.Resolution == want {
			hasMatch[rank.ContentKey(g.pick.Result.Title, g.pick.Tags)] = true
		}
	}
	out := groups[:0]
	for _, g := range groups {
		ck := rank.ContentKey(g.pick.Result.Title, g.pick.Tags)
		if hasMatch[ck] && g.pick.Tags.Resolution != want {
			continue
		}
		out = append(out, g)
	}
	return out
}

func reasonFor(p Pick, in Intent) string {
	switch {
	case p.Tags.SeasonEnd > 0:
		return fmt.Sprintf("pack S%02d-S%02d, %d seeders", p.Tags.Season, p.Tags.SeasonEnd, p.Result.Seeders)
	case p.Tags.Complete:
		return fmt.Sprintf("complete pack, %d seeders", p.Result.Seeders)
	case p.Tags.IsPack():
		return fmt.Sprintf("S%02d pack, %d seeders", p.Tags.Season, p.Result.Seeders)
	}
	res := p.Tags.Resolution.String()
	if res == "" {
		res = "best available"
	}
	if in.WantRes != rank.ResUnknown && p.Tags.Resolution != in.WantRes {
		return fmt.Sprintf("fallback %s (no %s), %d seeders", res, in.WantRes, p.Result.Seeders)
	}
	return fmt.Sprintf("best %s, %d seeders", res, p.Result.Seeders)
}

func infoHash(r provider.Result) (metainfo.Hash, bool) {
	if r.Magnet == "" {
		return metainfo.Hash{}, false
	}
	m, err := metainfo.ParseMagnetUri(r.Magnet)
	if err != nil {
		return metainfo.Hash{}, false
	}
	return m.InfoHash, true
}
