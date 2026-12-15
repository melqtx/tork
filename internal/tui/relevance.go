package tui

import (
	"fmt"
	"strings"

	"github.com/melqtx/tork/internal/rank"
)

type queryAssessment struct {
	title, constraints int
	excluded           bool
	reasons            []string
}

func queryMatchToAssessment(pq rank.PreparedQuery, qm rank.QueryMatch) queryAssessment {
	m := queryAssessment{
		constraints: int(qm.ConstraintScore),
		excluded:    qm.Excluded,
		reasons:     qm.Reasons,
	}
	if len(pq.Tokens) == 0 {
		return m
	}
	switch {
	case qm.Exact:
		m.title = 100
	case qm.Phrase:
		// Keep phrase/prefix matches in the same relevance tier so swarm health
		// and ScoreQuery's TitleScore*2.5 weighting decide between sibling variants.
		m.title = 60
	case qm.Matched:
		score := int(qm.TitleScore)
		if score < 1 {
			score = 1
		} else if score > 59 {
			score = 59
		}
		m.title = score
	}
	return m
}

func assessPreparedQuery(pq rank.PreparedQuery, row scoredRow) queryAssessment {
	qm := rank.AssessQuery(pq, row.res.Title, row.tags)
	return queryMatchToAssessment(pq, qm)
}

func assessQuery(query string, row scoredRow) queryAssessment {
	return assessPreparedQuery(rank.PrepareQuery(query), row)
}

// Related, constraint-compatible releases with reported availability precede
// unavailable exact matches. Unrelated popular uploads stay below matches.
func availability(row scoredRow) int {
	if row.res.KnownSeeders() && row.res.Seeders <= 0 {
		return 0
	}
	if row.tags.Source == rank.SrcCam {
		return 1
	}
	if !row.res.KnownSeeders() {
		return 2
	}
	return 3
}

func (r *resultsModel) relevanceBetter(a, b scoredRow) bool {
	am, bm := r.assessment(a), r.assessment(b)
	aBad := a.hardFake || am.excluded
	bBad := b.hardFake || bm.excluded
	if aBad != bBad {
		return !aBad
	}
	if (am.title > 0) != (bm.title > 0) {
		return am.title > 0
	}
	if am.constraints != bm.constraints {
		return am.constraints > bm.constraints
	}
	if av, bv := availability(a), availability(b); av != bv {
		return av > bv
	}
	if am.title != bm.title {
		return am.title > bm.title
	}
	switch r.pickPrefs.preference {
	case 1:
		if (a.res.SizeBytes > 0) != (b.res.SizeBytes > 0) {
			return a.res.SizeBytes > 0
		}
		if a.res.SizeBytes != b.res.SizeBytes {
			return a.res.SizeBytes < b.res.SizeBytes
		}
	case 2:
		if a.tags.Source != b.tags.Source {
			return a.tags.Source > b.tags.Source
		}
	}
	if a.score != b.score {
		return a.score > b.score
	}
	return rowIdentity(a) < rowIdentity(b)
}

func (r *resultsModel) assessment(row scoredRow) queryAssessment {
	if row.matchTitle == row.res.Title && row.matchQuery == r.query && row.matchTitle != "" {
		return row.match
	}
	return assessPreparedQuery(r.ensurePreparedQuery(), row)
}

func (r *resultsModel) rankingReason(row scoredRow) string {
	parts := make([]string, 0, 6)
	if r.sort == sortSeeders {
		parts = append(parts, "sorted by reported seeders")
	}
	if r.sort == sortSize {
		parts = append(parts, "sorted by size, largest first")
	}
	parts = append(parts, r.assessment(row).reasons...)
	switch availability(row) {
	case 0:
		parts = append(parts, "zero seeders reported")
	case 1:
		parts = append(parts, "CAM source")
	case 2:
		parts = append(parts, "availability unknown")
	default:
		parts = append(parts, fmt.Sprintf("%d reported seeds", row.res.Seeders))
	}
	if r.sort == sortScore {
		switch r.pickPrefs.preference {
		case 1:
			parts = append(parts, "smaller files preferred")
		case 2:
			parts = append(parts, "source quality preferred")
		default:
			parts = append(parts, "swarm, quality and trust score")
		}
	}
	return strings.Join(parts, " · ")
}

// A sparse listing with a large swarm must not erase richer release metadata
// when two sources report the same infohash. Swarm observations merge separately.
func richerRelease(a, b scoredRow) bool {
	completeness := func(row scoredRow) int {
		n := 0
		year := row.year
		if !row.computed {
			_, year = rank.SplitTitle(row.res.Title)
		}
		if year != "" {
			n++
		}
		if row.tags.Resolution != rank.ResUnknown {
			n++
		}
		if row.tags.Source != rank.SrcUnknown {
			n++
		}
		if row.tags.Codec != "" {
			n++
		}
		if row.tags.Season > 0 {
			n++
		}
		if row.tags.Episode > 0 {
			n++
		}
		if row.tags.HDR {
			n++
		}
		if row.tags.DV {
			n++
		}
		return n
	}
	if ac, bc := completeness(a), completeness(b); ac != bc {
		return ac > bc
	}
	if len(a.res.Title) != len(b.res.Title) {
		return len(a.res.Title) > len(b.res.Title)
	}
	if a.res.Provider != b.res.Provider {
		return a.res.Provider < b.res.Provider
	}
	return a.res.Title < b.res.Title
}
