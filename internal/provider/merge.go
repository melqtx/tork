package provider

import (
	"net/url"
	"sort"
	"strings"
)

// maxMergedTrackers caps a merged tracker list. Every tracker in a magnet is an
// announce the client will actually make, so a torrent listed on a dozen
// indexes should not turn into a hundred outbound announces. Real listings
// carry 10-40 trackers each and overlap heavily, so this only ever bites in
// pathological cases.
const maxMergedTrackers = 64

// InfoHash returns the lowercase hex infohash carried by r, using the
// pre-populated InfoHashHex when set and otherwise extracting directly from
// r.Magnet with zero allocations for lowercase hex magnets.
func (r Result) InfoHash() string {
	if r.InfoHashHex != "" {
		return r.InfoHashHex
	}
	if r.Magnet == "" {
		return ""
	}
	return ExtractInfoHashHex(r.Magnet)
}

// Trackers returns the announce URLs carried by r's magnet, returning the
// cached slice in O(1) when already populated. After Merge this is the union
// of every index's list, which is the whole point of merging: the UI can show
// what a merged row actually bought.
func (r Result) Trackers() []string {
	if r.CachedTrackers != nil {
		return r.CachedTrackers
	}
	if r.Magnet == "" {
		return nil
	}
	if ExtractInfoHashHex(r.Magnet) == "" {
		return nil
	}
	return ExtractMagnetTrackers(r.Magnet)
}

// TrackerCountFast returns the number of trackers on r in O(1) when cached or
// zero-alloc when scanning r.Magnet directly.
func (r Result) TrackerCountFast() int {
	if r.TrackerCount > 0 {
		return r.TrackerCount
	}
	if r.CachedTrackers != nil {
		return len(r.CachedTrackers)
	}
	if r.Magnet == "" {
		return 0
	}
	return CountMagnetTrackers(r.Magnet)
}

// Merge folds other into keep, which must be the same torrent (same infohash)
// listed on two indexes. keep holds on to its identity - title, provider,
// category, detail URL - because the caller is better placed to decide which
// listing describes the release well. What combines is everything the two
// indexes can each know a different piece of:
//
//   - trackers: the union, rebuilt into the magnet. This is the point of the
//     whole exercise. Every index ships whichever tracker set it happened to
//     record, so a torrent listed three times means three partial views of one
//     swarm; announcing to the union finds peers that no single listing would
//     have led us to.
//   - observations: retain each source's report and use live verified counts,
//     median consensus (>=3 non-zero observations), or one paired seed/leech
//     observation for scoring, without treating missing counts as zero.
//   - trusted: one index vouching for a release is enough.
//   - size: whichever is known. Identical infohashes are identical bytes, so a
//     zero here only ever means "that index didn't say".
//   - AlsoOn: the other listing's provider, so the UI can show corroboration.
//
// Non-tracker magnet parameters (webseeds, peer hints) stay with keep. They
// point at hosts rather than at announce endpoints, and quietly inheriting one
// index's idea of where to fetch bytes from is a bigger trust step than
// widening the set of trackers we ask about peers.
func Merge(keep, other Result) Result {
	out := keep
	if out.InfoHashHex == "" {
		if h := keep.InfoHash(); h != "" {
			out.InfoHashHex = h
		} else {
			out.InfoHashHex = other.InfoHash()
		}
	}
	out.Observations = mergeObservations(keep, other)
	out.Seeders, out.Leechers, out.SeedersUnknown, out.LeechersUnknown,
		out.SeedersVerified, out.VerifiedSeeders, out.VerifiedLeechers = mergeSwarm(keep, other, out.Observations)

	out.Trusted = keep.Trusted || other.Trusted
	if out.SizeBytes <= 0 && other.SizeBytes > 0 {
		// Take the scraped string with the byte count, or the row would sort by
		// one index's size while displaying another's placeholder.
		out.SizeBytes, out.Size = other.SizeBytes, other.Size
	}
	if strings.TrimSpace(out.Size) == "" {
		out.Size = other.Size
	}
	if out.TorrentURL == "" {
		out.TorrentURL = other.TorrentURL
	}
	if !other.UploadedAt.IsZero() && (out.UploadedAt.IsZero() || other.UploadedAt.Before(out.UploadedAt)) {
		out.UploadedAt = other.UploadedAt
	}
	left, right := NormalizeCategory(keep.Category), NormalizeCategory(other.Category)
	out.CategoryConflict = keep.CategoryConflict || other.CategoryConflict || (left != "" && right != "" && left != right)
	if out.CategoryConflict {
		out.Category = ""
	} else if left == "" && right != "" {
		out.Category = other.Category
	} else if out.Category == "" {
		out.Category = other.Category
	}
	out.AlsoOn = mergedSources(keep, other)
	magnet, trackers := unionMagnetFast(keep, other)
	out.Magnet = magnet
	out.CachedTrackers = trackers
	out.TrackerCount = len(trackers)
	return out
}

// MergeAll collapses results sharing an infohash into one entry each.
//
// The keeper is chosen by a total order that ignores arrival order, so a
// concurrent fan-out over several providers yields the same list every run:
// most seeders first, then the longest title (a full scene name carries the
// codec and release group that a tidied-up listing drops, which is what the
// tag parser and the ranker read), then provider and title alphabetically to
// break the remaining ties.
//
// Results without a magnet keep their own row: with no infohash there is
// nothing to match on, and resolving every detail page just to find out would
// cost a network round trip per row.
func MergeAll(in []Result) []Result {
	out := make([]Result, 0, len(in))
	at := make(map[string]int, len(in))
	dirtyMagnet := make(map[int]bool)

	for _, r := range in {
		hash := r.InfoHash()
		if hash == "" {
			out = append(out, r)
			continue
		}
		if r.InfoHashHex == "" {
			r.InfoHashHex = hash
		}
		i, ok := at[hash]
		if !ok {
			at[hash] = len(out)
			out = append(out, r)
			continue
		}
		keep, other := out[i], r
		swapped := betterKeeper(other, keep)
		if swapped {
			keep, other = other, keep
		}
		merged, trackersAdded := mergeWithoutMagnetRebuild(keep, other)
		out[i] = merged
		if trackersAdded {
			dirtyMagnet[i] = true
		} else if swapped {
			delete(dirtyMagnet, i)
		}
	}
	for i := range dirtyMagnet {
		if len(out[i].CachedTrackers) > 0 {
			out[i].Magnet = rebuildMagnetTrackers(out[i].Magnet, out[i].CachedTrackers)
		}
	}
	return out
}

func mergeWithoutMagnetRebuild(keep, other Result) (Result, bool) {
	out := keep
	if out.InfoHashHex == "" {
		if h := keep.InfoHash(); h != "" {
			out.InfoHashHex = h
		} else {
			out.InfoHashHex = other.InfoHash()
		}
	}
	out.Observations = mergeObservations(keep, other)
	out.Seeders, out.Leechers, out.SeedersUnknown, out.LeechersUnknown,
		out.SeedersVerified, out.VerifiedSeeders, out.VerifiedLeechers = mergeSwarm(keep, other, out.Observations)

	out.Trusted = keep.Trusted || other.Trusted
	if out.SizeBytes <= 0 && other.SizeBytes > 0 {
		out.SizeBytes, out.Size = other.SizeBytes, other.Size
	}
	if strings.TrimSpace(out.Size) == "" {
		out.Size = other.Size
	}
	if out.TorrentURL == "" {
		out.TorrentURL = other.TorrentURL
	}
	if !other.UploadedAt.IsZero() && (out.UploadedAt.IsZero() || other.UploadedAt.Before(out.UploadedAt)) {
		out.UploadedAt = other.UploadedAt
	}
	left, right := NormalizeCategory(keep.Category), NormalizeCategory(other.Category)
	out.CategoryConflict = keep.CategoryConflict || other.CategoryConflict || (left != "" && right != "" && left != right)
	if out.CategoryConflict {
		out.Category = ""
	} else if left == "" && right != "" {
		out.Category = other.Category
	} else if out.Category == "" {
		out.Category = other.Category
	}
	out.AlsoOn = mergedSources(keep, other)
	if keep.InfoHash() == "" || other.InfoHash() == "" {
		return out, false
	}
	merged, added := unionTrackersSinglePass(keep.Trackers(), other.Trackers())
	out.CachedTrackers = merged
	out.TrackerCount = len(merged)
	return out, added
}

// keeperOwnSeeders returns the seeder count reported by r's own provider, so
// betterKeeper remains a strict total order independent of arrival order even
// after median consensus adjusts r.Seeders on a merged row.
func keeperOwnSeeders(r Result) int {
	for _, obs := range r.Observations {
		if obs.Provider == r.Provider {
			return obs.Seeders
		}
	}
	return r.Seeders
}

// betterKeeper reports whether a's listing should front a merged row instead
// of b's. Deliberately independent of arrival order - see MergeAll.
func betterKeeper(a, b Result) bool {
	as, bs := keeperOwnSeeders(a), keeperOwnSeeders(b)
	if as != bs {
		return as > bs
	}
	if len(a.Title) != len(b.Title) {
		return len(a.Title) > len(b.Title)
	}
	if a.Provider != b.Provider {
		return a.Provider < b.Provider
	}
	return a.Title < b.Title
}

// mergedSources is the sorted set of other indexes carrying this torrent, with
// the keeper's own provider left out - the UI renders that one separately.
func mergedSources(keep, other Result) []string {
	set := make(map[string]bool, len(keep.AlsoOn)+len(other.AlsoOn)+2)
	for _, name := range keep.AlsoOn {
		set[name] = true
	}
	for _, name := range other.AlsoOn {
		set[name] = true
	}
	set[other.Provider] = true
	delete(set, keep.Provider)
	delete(set, "")

	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// unionMagnetFast rebuilds keep's magnet carrying both listings' trackers in a
// single pass without calling metainfo.ParseMagnetUri. It returns keep's magnet
// byte-identical when either side has no valid infohash or when other adds no
// new trackers.
func unionMagnetFast(keep, other Result) (string, []string) {
	if keep.InfoHash() == "" || other.InfoHash() == "" {
		return keep.Magnet, keep.CachedTrackers
	}
	keepList := keep.Trackers()
	otherList := other.Trackers()

	merged, added := unionTrackersSinglePass(keepList, otherList)
	if !added {
		return keep.Magnet, keepList
	}
	return rebuildMagnetTrackers(keep.Magnet, merged), merged
}

// unionMagnet is retained for compatibility and delegates to single-pass union.
func unionMagnet(keepMagnet, otherMagnet string) string {
	m, _ := unionMagnetFast(Result{Magnet: keepMagnet}, Result{Magnet: otherMagnet})
	return m
}

// rebuildMagnetTrackers replaces all tr= parameters in magnet with trackers
// while preserving all non-tracker parameters (xt, dn, ws, etc.) verbatim.
func rebuildMagnetTrackers(magnet string, trackers []string) string {
	if !hasMagnetPrefix(magnet) {
		return magnet
	}
	var b strings.Builder
	b.Grow(len(magnet) + len(trackers)*48)
	b.WriteString(magnet[:8]) // "magnet:?"
	first := true
	rest := magnet[8:]
	for rest != "" {
		var param string
		if idx := strings.IndexByte(rest, '&'); idx >= 0 {
			param = rest[:idx]
			rest = rest[idx+1:]
		} else {
			param = rest
			rest = ""
		}
		if param == "" {
			continue
		}
		if len(param) >= 3 && eqFold2(param[0], param[1], 't', 'r') && param[2] == '=' {
			continue
		}
		if !first {
			b.WriteByte('&')
		}
		first = false
		b.WriteString(param)
	}
	for _, tr := range trackers {
		if !first {
			b.WriteByte('&')
		}
		first = false
		b.WriteString("tr=")
		b.WriteString(url.QueryEscape(tr))
	}
	return b.String()
}

// unionTrackersSinglePass computes the deduplicated sorted union of a and b in
// a single pass, reporting whether b contributed any tracker absent from a.
func unionTrackersSinglePass(a, b []string) ([]string, bool) {
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, tr := range a {
		tr = strings.TrimSpace(tr)
		key := trackerKey(tr)
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, tr)
	}
	added := false
	for _, tr := range b {
		tr = strings.TrimSpace(tr)
		key := trackerKey(tr)
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, tr)
		added = true
	}
	if !added {
		return out, false
	}
	sort.Strings(out)
	if len(out) > maxMergedTrackers {
		out = out[:maxMergedTrackers]
	}
	return out, true
}

// unionTrackers is the deduplicated set of both announce lists, sorted.
//
// Sorting rather than preserving either side's order is what makes a merged
// magnet reproducible: folding four listings together pairwise would otherwise
// interleave their trackers by arrival, so the same search could yield a
// different magnet string run to run. Order carries no meaning to a client -
// every tracker in a magnet gets announced to - so there is nothing to lose by
// fixing one.
func unionTrackers(a, b []string) []string {
	out, added := unionTrackersSinglePass(a, b)
	if !added {
		sort.Strings(out)
		if len(out) > maxMergedTrackers {
			out = out[:maxMergedTrackers]
		}
	}
	return out
}

// trackerKey normalizes an announce URL for comparison only; the original
// string is what ends up in the magnet. Indexes differ on case and on a
// trailing slash while meaning the same endpoint.
func trackerKey(tr string) string {
	return strings.TrimSuffix(strings.ToLower(tr), "/")
}
