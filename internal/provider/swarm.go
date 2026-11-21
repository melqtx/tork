package provider

import (
	"sort"
	"strconv"
	"strings"
	"time"
)

// SwarmObservation is one source's report, captured when fetched. FetchedAt
// does not claim that the index refreshed its tracker statistics at that time.
type SwarmObservation struct {
	Provider                        string
	Seeders, Leechers               int
	SeedersUnknown, LeechersUnknown bool
	FetchedAt                       time.Time
}

func (r Result) WithSwarm(seeders, leechers string) Result {
	r.Seeders, r.SeedersUnknown = parseSwarmCount(seeders)
	r.Leechers, r.LeechersUnknown = parseSwarmCount(leechers)
	return r
}

func parseSwarmCount(s string) (int, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, true
	}
	if strings.IndexByte(s, ',') >= 0 {
		s = strings.ReplaceAll(s, ",", "")
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, true
	}
	return n, false
}

func (r Result) KnownSeeders() bool  { return !r.SeedersUnknown && r.Seeders >= 0 }
func (r Result) KnownLeechers() bool { return !r.LeechersUnknown && r.Leechers >= 0 }

func (r Result) WithObservation(at time.Time) Result {
	if len(r.Observations) == 0 {
		r.Observations = []SwarmObservation{{r.Provider, r.Seeders, r.Leechers, !r.KnownSeeders(), !r.KnownLeechers(), at}}
	}
	return r
}

// Retain one latest report per source, in deterministic display order.
func mergeObservations(a, b Result) []SwarmObservation {
	a, b = a.WithObservation(time.Time{}), b.WithObservation(time.Time{})
	bySource := make(map[string]SwarmObservation, len(a.Observations)+len(b.Observations))
	for _, list := range [2][]SwarmObservation{a.Observations, b.Observations} {
		for _, observation := range list {
			prev, ok := bySource[observation.Provider]
			if !ok || observation.FetchedAt.After(prev.FetchedAt) ||
				(observation.FetchedAt.Equal(prev.FetchedAt) && observationBetter(observation, prev)) {
				bySource[observation.Provider] = observation
			}
		}
	}
	out := make([]SwarmObservation, 0, len(bySource))
	for _, observation := range bySource {
		out = append(out, observation)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Provider < out[j].Provider })
	return out
}

// mergeSwarm selects the consensus swarm observation from merged results.
//   - If either listing carries live BEP 15 verified counts, verified counts
//     always win (deterministic tie-break when both are verified).
//   - When >=3 distinct indexers report non-zero seeders, use the median
//     observation so a single spoofed mirror (e.g. 9,999 seeders) cannot
//     override consensus from real indexers.
//   - Otherwise, keep the best paired observation via observationBetter.
func mergeSwarm(keep, other Result, observations []SwarmObservation) (seeders, leechers int, seedersUnknown, leechersUnknown bool, verified bool, vSeeders, vLeechers int) {
	if keep.SeedersVerified || other.SeedersVerified {
		switch {
		case keep.SeedersVerified && other.SeedersVerified:
			if other.VerifiedSeeders > keep.VerifiedSeeders ||
				(other.VerifiedSeeders == keep.VerifiedSeeders && other.VerifiedLeechers < keep.VerifiedLeechers) {
				vSeeders, vLeechers = other.VerifiedSeeders, other.VerifiedLeechers
			} else {
				vSeeders, vLeechers = keep.VerifiedSeeders, keep.VerifiedLeechers
			}
		case keep.SeedersVerified:
			vSeeders, vLeechers = keep.VerifiedSeeders, keep.VerifiedLeechers
		default:
			vSeeders, vLeechers = other.VerifiedSeeders, other.VerifiedLeechers
		}
		return vSeeders, vLeechers, false, false, true, vSeeders, vLeechers
	}

	if len(observations) == 0 {
		return 0, 0, true, true, false, 0, 0
	}

	// Outlier-resistant consensus:
	//   - With >=4 distinct non-zero indexers (e.g. 3 real indexers + 1 outlier),
	//     always use the median paired observation.
	//   - With 3 distinct non-zero indexers, use the median when the top report
	//     is an extreme outlier (>=1000 and >10x the middle report, e.g. a spoofed
	//     9,999 mirror), while preserving normal best-scrape behavior otherwise.
	nonZeroCount := 0
	for _, obs := range observations {
		if !obs.SeedersUnknown && obs.Seeders > 0 {
			nonZeroCount++
		}
	}
	if nonZeroCount >= 3 {
		nonZero := make([]SwarmObservation, 0, nonZeroCount)
		for _, obs := range observations {
			if !obs.SeedersUnknown && obs.Seeders > 0 {
				nonZero = append(nonZero, obs)
			}
		}
		sort.Slice(nonZero, func(i, j int) bool {
			if nonZero[i].Seeders != nonZero[j].Seeders {
				return nonZero[i].Seeders < nonZero[j].Seeders
			}
			if nonZero[i].LeechersUnknown != nonZero[j].LeechersUnknown {
				return !nonZero[i].LeechersUnknown
			}
			if nonZero[i].Leechers != nonZero[j].Leechers {
				return nonZero[i].Leechers < nonZero[j].Leechers
			}
			return nonZero[i].Provider < nonZero[j].Provider
		})
		top := nonZero[len(nonZero)-1]
		med := nonZero[len(nonZero)/2]
		if nonZeroCount >= 4 || (top.Seeders >= 1000 && top.Seeders > med.Seeders*10) {
			return med.Seeders, med.Leechers, med.SeedersUnknown, med.LeechersUnknown, false, 0, 0
		}
	}

	// Use an actual reported pair for scoring. Combining independent maxima
	// would invent a seed/leech ratio no source observed.
	best := observations[0]
	for _, observation := range observations[1:] {
		if observationBetter(observation, best) {
			best = observation
		}
	}
	return best.Seeders, best.Leechers, best.SeedersUnknown, best.LeechersUnknown, false, 0, 0
}

func observationBetter(a, b SwarmObservation) bool {
	if a.SeedersUnknown != b.SeedersUnknown {
		return !a.SeedersUnknown
	}
	if a.Seeders != b.Seeders {
		return a.Seeders > b.Seeders
	}
	if a.LeechersUnknown != b.LeechersUnknown {
		return !a.LeechersUnknown
	}
	if !a.FetchedAt.Equal(b.FetchedAt) {
		return a.FetchedAt.After(b.FetchedAt)
	}
	if a.Leechers != b.Leechers {
		return a.Leechers < b.Leechers
	}
	return a.Provider < b.Provider
}
