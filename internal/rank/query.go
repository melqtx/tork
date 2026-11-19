package rank

import (
	"strconv"
	"strings"

	"github.com/melqtx/tork/internal/provider"
)

// QueryToken is a normalized content token from a PreparedQuery.
type QueryToken struct {
	Text     string // normalized lowercase ASCII token
	Stopword bool   // common English stopword (0.15x weight; cannot satisfy match floor alone)
	Roman    string // canonical "1".."10" when token is a Roman numeral I..X or digit 1..10
}

// QueryOperator is one structured inline operator extracted from a raw query
// (e.g. res:1080p, size:<5gb, seeders:>=10, -cam).
type QueryOperator struct {
	Key     string // normalized operator key ("res", "size", ..., or "not" for -term)
	Value   string // operator value
	Negated bool   // true for -term exclusions
}

// PreparedQuery is the pre-parsed representation of a user search query.
// Build it once via PrepareQuery and reuse it across every candidate result.
type PreparedQuery struct {
	Raw              string          // original raw query
	CleanQuery       string          // free-text query with inline operators stripped (safe for upstream providers)
	StructuredFilter string          // canonical space-joined inline operators (for post-filtering)
	Operators        []QueryOperator // parsed inline operators
	Title            string          // normalized content title extracted from CleanQuery
	TitleCompact     string          // Title with spaces removed
	Tokens           []QueryToken    // normalized title tokens with stopword & roman flags
	NonStopCount     int             // count of non-stopword tokens
	TotalWeight      float64         // sum of token weights (1.0 normal, 0.15 stopword)
	Tags             Tags            // merged explicit + implicit tech constraints
	Year             string          // extracted release year ("2024"), if any
	Season           int             // extracted season, if any
	Episode          int             // extracted episode, if any
	Group            string          // explicit or implicit release group constraint
	Audio            string          // explicit or implicit audio constraint
	Langs            []string        // requested languages (from lang: or query text)
	ExcludedTerms    []string        // negated -term tokens (lowercased)
	AllowsAdult      bool            // true when query explicitly asks for adult/xxx content
	QueryLower       string          // lowercased CleanQuery
}

// QueryMatch describes how well a candidate release matches a PreparedQuery.
type QueryMatch struct {
	TitleScore      float64  // 0..100 (exact=100, prefix/phrase=64..88, weighted token coverage minus dilution)
	ConstraintScore float64  // positive for matching constraints, negative for mismatches
	Coverage        float64  // weighted query token coverage in [0, 1]
	Exact           bool     // exact normalized title match
	Phrase          bool     // contiguous prefix or phrase match
	Matched         bool     // meets the title-relevance floor (stopwords alone never satisfy it)
	Excluded        bool     // matched an excluded -term
	Reasons         []string // concise explanation tags
}

// PrepareQuery parses a raw user search string ONCE per search, separating
// structured inline operators from free-text terms, extracting implicit tech
// constraints, and pre-tokenizing the normalized title for fast scoring.
func PrepareQuery(raw string) PreparedQuery {
	pq := PreparedQuery{Raw: raw}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return pq
	}

	words := splitQueryWords(trimmed)
	cleanParts := make([]string, 0, len(words))
	filterParts := make([]string, 0, 4)

	var opTags Tags
	var opYear string
	var opSeason, opEpisode int
	var opGroup, opAudio string

	for _, w := range words {
		if op, canon, ok := parseInlineOperator(w); ok {
			pq.Operators = append(pq.Operators, op)
			filterParts = append(filterParts, canon)
			applyOperator(&pq, &opTags, &opYear, &opSeason, &opEpisode, &opGroup, &opAudio, op)
			continue
		}
		cleanParts = append(cleanParts, w)
	}

	pq.CleanQuery = strings.Join(cleanParts, " ")
	pq.StructuredFilter = strings.Join(filterParts, " ")
	pq.QueryLower = strings.ToLower(pq.CleanQuery)

	// Extract implicit title, year, and tech tags from the free-text portion.
	title, year := SplitTitle(pq.CleanQuery)
	implicit := Parse(pq.CleanQuery)

	pq.Title = title
	pq.TitleCompact = compactSpaces(title)

	// Merge explicit operator constraints over implicit tags.
	merged := implicit
	if opTags.Resolution != ResUnknown {
		merged.Resolution = opTags.Resolution
	}
	if opTags.Source != SrcUnknown {
		merged.Source = opTags.Source
	}
	if opTags.Codec != "" {
		merged.Codec = opTags.Codec
	}
	if opTags.HDR {
		merged.HDR = true
	}
	if opTags.DV {
		merged.DV = true
	}
	if opTags.Proper {
		merged.Proper = true
	}
	if opTags.Complete {
		merged.Complete = true
	}
	if opAudio != "" {
		merged.Audio = opAudio
	}
	if opGroup != "" {
		merged.Group = opGroup
	}
	if opSeason > 0 {
		merged.Season = opSeason
	}
	if opEpisode > 0 {
		merged.Episode = opEpisode
	}
	pq.Tags = merged

	if opYear != "" {
		pq.Year = opYear
	} else {
		pq.Year = year
	}
	pq.Season = merged.Season
	pq.Episode = merged.Episode
	pq.Audio = merged.Audio
	pq.Group = merged.Group

	if !pq.AllowsAdult {
		pq.AllowsAdult = queryMentionsAdult(pq.QueryLower)
	}
	pq.Langs = collectQueryLangs(pq.QueryLower, pq.Langs)

	// Tokenize normalized title and compute stopword weights.
	if pq.Title != "" {
		rawToks := strings.Fields(pq.Title)
		pq.Tokens = make([]QueryToken, len(rawToks))
		nonStop := 0
		for i, tok := range rawToks {
			sw := isStopword(tok)
			if !sw {
				nonStop++
			}
			pq.Tokens[i] = QueryToken{
				Text:     tok,
				Stopword: sw,
				Roman:    romanToArabic(tok),
			}
		}
		// If every token in the query is a stopword (e.g. "It 2017"), promote
		// all tokens to normal weight so the title remains matchable.
		if nonStop == 0 {
			for i := range pq.Tokens {
				pq.Tokens[i].Stopword = false
			}
			nonStop = len(pq.Tokens)
		}
		pq.NonStopCount = nonStop
		var totalW float64
		for _, qt := range pq.Tokens {
			if qt.Stopword {
				totalW += stopwordWeight
			} else {
				totalW += 1.0
			}
		}
		pq.TotalWeight = totalW
	}

	return pq
}

const stopwordWeight = 0.15

// AssessQuery evaluates how well a candidate release title and its parsed tags
// match a PreparedQuery.
func AssessQuery(pq PreparedQuery, title string, tags Tags) QueryMatch {
	var m QueryMatch

	// 1. Check negated -term exclusions against the raw title.
	if len(pq.ExcludedTerms) > 0 {
		var tokBuf [64]rawToken
		toks := scanTokens(title, tokBuf[:0])
		for _, excl := range pq.ExcludedTerms {
			for i := 0; i < len(toks); i++ {
				if eqFoldASCII(title[toks[i].start:toks[i].end], excl) {
					m.Excluded = true
					m.ConstraintScore -= 200
					m.Reasons = append(m.Reasons, "excluded term")
					break
				}
			}
			if m.Excluded {
				break
			}
		}
	}

	// 2. Title relevance matching.
	candTitle, candYear := SplitTitle(title)
	if len(pq.Tokens) == 0 {
		m.Matched = true
		m.Coverage = 1.0
	} else if candTitle != "" {
		assessTitleMatch(pq, candTitle, &m)
	} else {
		m.Reasons = append(m.Reasons, "title match uncertain")
	}

	// 3. Tech & metadata constraint checks.
	check := func(label string, requested, known, matches bool, boost, missingPen, diffPen float64) {
		if !requested {
			return
		}
		switch {
		case matches:
			m.ConstraintScore += boost
			m.Reasons = append(m.Reasons, label+" matches")
		case !known:
			m.ConstraintScore -= missingPen
			m.Reasons = append(m.Reasons, label+" unlisted")
		default:
			m.ConstraintScore -= diffPen
			m.Reasons = append(m.Reasons, label+" differs")
		}
	}

	// Year (allow ±1 year tolerance with mild penalty for festival/theatrical drift).
	if pq.Year != "" {
		switch {
		case candYear == pq.Year:
			m.ConstraintScore += 40
			m.Reasons = append(m.Reasons, "year matches")
		case candYear == "":
			m.ConstraintScore -= 15
			m.Reasons = append(m.Reasons, "year unlisted")
		case yearDiff(pq.Year, candYear) == 1:
			m.ConstraintScore -= 10
			m.Reasons = append(m.Reasons, "year close")
		default:
			m.ConstraintScore -= 70
			m.Reasons = append(m.Reasons, "year differs")
		}
	}

	// Season & Episode
	if pq.Season > 0 {
		seasonMatches := tags.Season == pq.Season ||
			(tags.SeasonEnd > 0 && tags.Season <= pq.Season && pq.Season <= tags.SeasonEnd) ||
			(tags.Complete && tags.Season == 0)
		check("season", true, tags.Season > 0 || tags.Complete, seasonMatches, 40, 20, 80)
	}
	if pq.Episode > 0 {
		epMatches := tags.Episode == pq.Episode ||
			(tags.EpisodeEnd > 0 && tags.Episode <= pq.Episode && pq.Episode <= tags.EpisodeEnd)
		check("episode", true, tags.Episode > 0, epMatches, 40, 15, 80)
	}

	// Resolution, Source, Codec, HDR, DV, Audio, Group
	check("resolution", pq.Tags.Resolution != ResUnknown, tags.Resolution != ResUnknown,
		tags.Resolution == pq.Tags.Resolution, 35, 10, 45)
	check("source", pq.Tags.Source != SrcUnknown, tags.Source != SrcUnknown,
		tags.Source == pq.Tags.Source, 30, 8, 35)
	check("codec", pq.Tags.Codec != "", tags.Codec != "",
		tags.Codec == pq.Tags.Codec, 25, 6, 25)
	if pq.Tags.HDR {
		if tags.HDR {
			m.ConstraintScore += 20
			m.Reasons = append(m.Reasons, "HDR matches")
		} else {
			m.ConstraintScore -= 15
		}
	}
	if pq.Tags.DV {
		if tags.DV {
			m.ConstraintScore += 20
			m.Reasons = append(m.Reasons, "DV matches")
		} else {
			m.ConstraintScore -= 15
		}
	}
	if pq.Audio != "" {
		audMatch := tags.Audio != "" && (strings.EqualFold(tags.Audio, pq.Audio) ||
			containsFoldASCII(tags.Audio, strings.ToLower(pq.Audio)))
		check("audio", true, tags.Audio != "", audMatch, 20, 10, 15)
	}
	if pq.Group != "" {
		grpMatch := tags.Group != "" && strings.EqualFold(tags.Group, pq.Group)
		check("group", true, tags.Group != "", grpMatch, 35, 20, 25)
	}

	return m
}

// ScoreQuery computes the unified query-aware score combining swarm/quality
// health, title relevance, explicit tech constraints, noise demotion (-80),
// and hard-sinking obvious fake/malware releases (-400).
func ScoreQuery(pq PreparedQuery, r provider.Result, t Tags, w Weights) (float64, QueryMatch) {
	base := Score(r, t, w)
	m := AssessQuery(pq, r.Title, t)

	score := base + m.TitleScore*2.5 + m.ConstraintScore*2.0
	if len(pq.Tokens) > 0 && !m.Matched {
		score -= 250
	}

	// Strongly demote noise reasons (-80), skipping "zero seed" which Score
	// already penalized via DeadPenalty.
	noiseQuery := pq.CleanQuery
	if len(pq.Langs) > 0 && noiseQuery == "" {
		noiseQuery = strings.Join(pq.Langs, " ")
	} else if len(pq.Langs) > 0 {
		noiseQuery = pq.CleanQuery + " " + strings.Join(pq.Langs, " ")
	}
	if reasons := NoiseReasons(noiseQuery, r.Title, t, r.Seeders, r.KnownSeeders()); len(reasons) > 0 {
		nonDeadNoise := false
		for _, reason := range reasons {
			if reason != "zero seed" {
				nonDeadNoise = true
				break
			}
		}
		if nonDeadNoise {
			score -= 80
		}
	}

	// Hard-sink obvious fakes/malware (-400); demote other suspicious flags (-80).
	if susp := SuspiciousReasons(r, t); len(susp) > 0 {
		if IsHardFake(susp) {
			score -= 400
		} else {
			hasActiveSusp := false
			for _, reason := range susp {
				if reason == "3d" && containsFoldASCII(pq.QueryLower, "3d") {
					continue
				}
				hasActiveSusp = true
				break
			}
			if hasActiveSusp {
				score -= 80
			}
		}
	}

	return score, m
}

// assessTitleMatch computes Exact / Prefix / Phrase / Weighted-Token-Coverage
// with Damerau-Levenshtein <= 1 typo tolerance and extra-token dilution penalty.
func assessTitleMatch(pq PreparedQuery, candTitle string, m *QueryMatch) {
	var candBuf [32]string
	candToks := splitSpacesInto(candTitle, candBuf[:0])
	if len(candToks) == 0 {
		m.Reasons = append(m.Reasons, "title match uncertain")
		return
	}

	// 1. Exact normalized match (direct, compact no-space, or Roman<->Arabic equal).
	if candTitle == pq.Title || equalTokensExactOrRoman(pq.Tokens, candToks) ||
		(pq.TitleCompact != "" && compactEqual(candTitle, pq.TitleCompact)) {
		m.Exact = true
		m.Phrase = true
		m.Matched = true
		m.Coverage = 1.0
		m.TitleScore = 100
		m.Reasons = append(m.Reasons, "exact title match")
		return
	}

	// 2. Contiguous prefix or phrase match (word-level or compact boundary-level).
	if pos, spanLen, ok := findContiguousPhrase(pq.Tokens, pq.TitleCompact, candToks); ok {
		extra := len(candToks) - spanLen
		if extra < 0 {
			extra = 0
		}
		dilution := min(24.0, float64(extra)*4.0)
		base := 78.0
		if pos == 0 {
			base = 88.0
		}
		m.Phrase = true
		m.Matched = true
		m.Coverage = 1.0
		m.TitleScore = max(0, base-dilution)
		if pos == 0 {
			m.Reasons = append(m.Reasons, "title prefix match")
		} else {
			m.Reasons = append(m.Reasons, "title contains query")
		}
		return
	}

	// 3. Weighted token coverage + Damerau-Levenshtein <= 1 typo tolerance.
	var matchedWeight float64
	matchedNonStop := 0
	var usedCand [32]bool
	usedCandCount := 0

	for qi, qt := range pq.Tokens {
		bestQuality := 0.0
		bestIdx := -1
		bestSpan := 1

		for ci, ct := range candToks {
			q := tokenMatchQuality(qt, qi, ct, ci)
			if q > bestQuality {
				bestQuality = q
				bestIdx = ci
				bestSpan = 1
				if q == 1.0 {
					break
				}
			}
			// Handle compound word split across two candidate tokens (e.g. "spiderman" vs "spider man").
			if bestQuality < 0.95 && ci+1 < len(candToks) && len(qt.Text) == len(ct)+len(candToks[ci+1]) {
				if strings.HasPrefix(qt.Text, ct) && strings.HasSuffix(qt.Text, candToks[ci+1]) {
					bestQuality = 0.95
					bestIdx = ci
					bestSpan = 2
				}
			}
		}

		// Handle two adjacent query tokens merged in one candidate token (e.g. "spider man" vs "spiderman").
		if bestQuality == 0 && qi+1 < len(pq.Tokens) {
			mergedLen := len(qt.Text) + len(pq.Tokens[qi+1].Text)
			for ci, ct := range candToks {
				if len(ct) == mergedLen && strings.HasPrefix(ct, qt.Text) && strings.HasSuffix(ct, pq.Tokens[qi+1].Text) {
					bestQuality = 0.95
					bestIdx = ci
					bestSpan = 1
					break
				}
			}
		}
		if bestQuality == 0 && qi > 0 {
			mergedLen := len(pq.Tokens[qi-1].Text) + len(qt.Text)
			for ci, ct := range candToks {
				if len(ct) == mergedLen && strings.HasPrefix(ct, pq.Tokens[qi-1].Text) && strings.HasSuffix(ct, qt.Text) {
					bestQuality = 0.95
					bestIdx = ci
					bestSpan = 1
					break
				}
			}
		}

		if bestQuality > 0 {
			w := 1.0
			if qt.Stopword {
				w = stopwordWeight
			} else {
				matchedNonStop++
			}
			matchedWeight += w * bestQuality
			if bestIdx >= 0 {
				for k := 0; k < bestSpan && bestIdx+k < len(usedCand); k++ {
					if !usedCand[bestIdx+k] {
						usedCand[bestIdx+k] = true
						usedCandCount++
					}
				}
			}
		}
	}

	// Stopwords alone can NEVER satisfy the match floor.
	if pq.NonStopCount > 0 && matchedNonStop == 0 {
		m.Coverage = 0
		m.TitleScore = 0
		m.Matched = false
		m.Reasons = append(m.Reasons, "title match uncertain")
		return
	}

	if pq.TotalWeight > 0 {
		m.Coverage = matchedWeight / pq.TotalWeight
		if m.Coverage > 1.0 {
			m.Coverage = 1.0
		}
	}

	extra := len(candToks) - usedCandCount
	if extra < 0 {
		extra = 0
	}
	dilution := min(22.0, float64(extra)*3.5)
	m.TitleScore = max(0, 72.0*m.Coverage-dilution)

	switch {
	case pq.NonStopCount <= 1:
		m.Matched = matchedNonStop >= 1
	case pq.NonStopCount == 2:
		m.Matched = matchedNonStop == 2 || m.Coverage >= 0.60
	default:
		m.Matched = matchedNonStop >= 2 && m.Coverage >= 0.55
	}

	if m.Matched {
		m.Reasons = append(m.Reasons, "partial title match")
	} else {
		m.Reasons = append(m.Reasons, "title match uncertain")
	}
}

func tokenMatchQuality(qt QueryToken, qi int, ct string, ci int) float64 {
	if qt.Text == ct {
		return 1.0
	}
	if qt.Roman != "" {
		if romanMatch(qt.Text, qt.Roman, qi, ct, ci) {
			return 1.0
		}
	}
	// Damerau-Levenshtein <= 1 typo tolerance for tokens of length >= 5.
	if len(qt.Text) >= 5 && len(ct) >= 4 && damerauLevenshteinAtMost1(qt.Text, ct) {
		return 0.80
	}
	return 0
}

func romanMatch(qText, qRoman string, qi int, ct string, ci int) bool {
	cRoman := romanToArabic(ct)
	if cRoman == "" || cRoman != qRoman {
		return false
	}
	// Guard single-letter Roman numerals ("i", "v", "x") so "I Robot" at token 0
	// does not equate with "1 Robot". Multi-character Roman numerals ("ii".."ix")
	// match unconditionally; single-letter ones require a non-leading position.
	singleLetter := qText == "i" || qText == "v" || qText == "x" || ct == "i" || ct == "v" || ct == "x"
	if singleLetter && (qi == 0 || ci == 0) {
		return false
	}
	return true
}

func romanToArabic(tok string) string {
	switch tok {
	case "1", "i":
		return "1"
	case "2", "ii":
		return "2"
	case "3", "iii":
		return "3"
	case "4", "iv":
		return "4"
	case "5", "v":
		return "5"
	case "6", "vi":
		return "6"
	case "7", "vii":
		return "7"
	case "8", "viii":
		return "8"
	case "9", "ix":
		return "9"
	case "10", "x":
		return "10"
	}
	return ""
}

// damerauLevenshteinAtMost1 reports whether two ASCII strings are within
// optimal string alignment (Damerau-Levenshtein) edit distance <= 1 in O(n)
// time with zero allocations.
func damerauLevenshteinAtMost1(a, b string) bool {
	la, lb := len(a), len(b)
	diff := la - lb
	if diff < -1 || diff > 1 {
		return false
	}
	switch diff {
	case 0:
		i := 0
		for i < la && a[i] == b[i] {
			i++
		}
		if i == la {
			return true
		}
		// Single substitution
		if a[i+1:] == b[i+1:] {
			return true
		}
		// Single adjacent transposition
		if i+1 < la && a[i] == b[i+1] && a[i+1] == b[i] && a[i+2:] == b[i+2:] {
			return true
		}
		return false
	case 1:
		// One extra char in a
		i := 0
		for i < lb && a[i] == b[i] {
			i++
		}
		return a[i+1:] == b[i:]
	default: // diff == -1
		// One extra char in b
		i := 0
		for i < la && a[i] == b[i] {
			i++
		}
		return a[i:] == b[i+1:]
	}
}

func equalTokensExactOrRoman(qToks []QueryToken, candToks []string) bool {
	if len(qToks) != len(candToks) {
		return false
	}
	for i, qt := range qToks {
		ct := candToks[i]
		if qt.Text == ct {
			continue
		}
		if qt.Roman != "" && romanMatch(qt.Text, qt.Roman, i, ct, i) {
			continue
		}
		return false
	}
	return true
}

func findContiguousPhrase(qToks []QueryToken, qCompact string, candToks []string) (pos, spanLen int, ok bool) {
	qn := len(qToks)
	cn := len(candToks)
	// Direct token-sequence match (including Roman<->Arabic equivalence).
	if qn <= cn {
		for start := 0; start <= cn-qn; start++ {
			match := true
			for k := 0; k < qn; k++ {
				qt := qToks[k]
				ct := candToks[start+k]
				if qt.Text == ct {
					continue
				}
				if qt.Roman != "" && romanMatch(qt.Text, qt.Roman, k, ct, start+k) {
					continue
				}
				match = false
				break
			}
			if match {
				return start, qn, true
			}
		}
	}
	// Compact word-boundary match (e.g. "spider man" inside "spiderman no way home").
	if qCompact != "" {
		wantLen := len(qCompact)
		for start := 0; start < cn; start++ {
			off := 0
			for end := start; end < cn; end++ {
				w := candToks[end]
				if off+len(w) > wantLen || qCompact[off:off+len(w)] != w {
					break
				}
				off += len(w)
				if off == wantLen {
					return start, end - start + 1, true
				}
			}
		}
	}
	return 0, 0, false
}

func splitSpacesInto(s string, buf []string) []string {
	out := buf[:0]
	n := len(s)
	i := 0
	for i < n {
		for i < n && s[i] == ' ' {
			i++
		}
		if i >= n {
			break
		}
		start := i
		for i < n && s[i] != ' ' {
			i++
		}
		out = append(out, s[start:i])
	}
	return out
}

func compactSpaces(s string) string {
	if !strings.ContainsRune(s, ' ') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != ' ' {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// compactEqual reports whether s with spaces removed equals compact without allocating.
func compactEqual(s, compact string) bool {
	j := 0
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' {
			continue
		}
		if j >= len(compact) || s[i] != compact[j] {
			return false
		}
		j++
	}
	return j == len(compact)
}

func isStopword(tok string) bool {
	switch tok {
	case "a", "an", "the", "of", "in", "on", "at", "to", "for", "and", "or", "by", "with", "from", "is", "it", "as", "be":
		return true
	}
	return false
}

func yearDiff(a, b string) int {
	na, err1 := strconv.Atoi(a)
	nb, err2 := strconv.Atoi(b)
	if err1 != nil || err2 != nil {
		return 999
	}
	d := na - nb
	if d < 0 {
		d = -d
	}
	return d
}

// splitQueryWords splits raw query into whitespace-separated tokens, respecting
// simple double-quoted values like group:"foo bar".
func splitQueryWords(s string) []string {
	var out []string
	n := len(s)
	i := 0
	for i < n {
		for i < n && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}
		start := i
		inQuote := false
		for i < n {
			c := s[i]
			if c == '"' {
				inQuote = !inQuote
			} else if !inQuote && (c == ' ' || c == '\t') {
				break
			}
			i++
		}
		out = append(out, s[start:i])
	}
	return out
}

// parseInlineOperator recognizes supported structured operators:
// res:, size:, seeders:, source:, codec:, provider:, prov:, category:, cat:,
// year:, season:, ep:, group:, audio:, lang:, is:, and -term.
func parseInlineOperator(word string) (QueryOperator, string, bool) {
	if len(word) >= 2 && word[0] == '-' && isASCIIAlnum(word[1]) {
		term := strings.ToLower(strings.Trim(word[1:], `"`))
		if term != "" {
			return QueryOperator{Key: "not", Value: term, Negated: true}, "-" + term, true
		}
	}
	colon := strings.IndexByte(word, ':')
	if colon <= 0 || colon >= len(word)-1 {
		return QueryOperator{}, "", false
	}
	key := strings.ToLower(word[:colon])
	val := strings.Trim(word[colon+1:], `"`)
	if val == "" {
		return QueryOperator{}, "", false
	}
	switch key {
	case "res", "size", "seeders", "source", "codec", "provider", "prov",
		"category", "cat", "year", "season", "ep", "group", "audio", "lang", "is":
		return QueryOperator{Key: key, Value: val}, key + ":" + val, true
	}
	return QueryOperator{}, "", false
}

func applyOperator(pq *PreparedQuery, opTags *Tags, opYear *string, opSeason, opEpisode *int, opGroup, opAudio *string, op QueryOperator) {
	if op.Negated {
		pq.ExcludedTerms = append(pq.ExcludedTerms, op.Value)
		return
	}
	val := strings.TrimLeft(op.Value, "><=")
	lval := strings.ToLower(val)

	switch op.Key {
	case "res":
		if r := parseResToken(val); r != ResUnknown {
			opTags.Resolution = r
		} else if t := Parse(val); t.Resolution != ResUnknown {
			opTags.Resolution = t.Resolution
		}
	case "source":
		switch lval {
		case "remux":
			opTags.Source = SrcRemux
		case "bluray", "blu-ray", "bdrip", "brrip":
			opTags.Source = SrcBluRay
		case "web-dl", "webdl", "web":
			opTags.Source = SrcWebDL
		case "webrip", "web-rip":
			opTags.Source = SrcWebRip
		case "hdtv":
			opTags.Source = SrcHDTV
		case "dvd", "dvdrip":
			opTags.Source = SrcDVD
		case "cam", "hdcam", "ts", "hdts":
			opTags.Source = SrcCam
		}
	case "codec":
		switch lval {
		case "av1":
			opTags.Codec = "av1"
		case "x265", "hevc", "h265", "h.265":
			opTags.Codec = "x265"
		case "x264", "avc", "h264", "h.264":
			opTags.Codec = "x264"
		}
	case "year":
		if isYearToken(val) {
			*opYear = val
		}
	case "season":
		v := strings.TrimPrefix(lval, "s")
		if n, ok := parseSmallUint(v); ok && n > 0 {
			*opSeason = n
		}
	case "ep":
		v := strings.TrimPrefix(lval, "e")
		if n, ok := parseSmallUint(v); ok && n > 0 {
			*opEpisode = n
		}
	case "group":
		*opGroup = val
	case "audio":
		if t := Parse("x " + val); t.Audio != "" {
			*opAudio = t.Audio
		} else {
			*opAudio = val
		}
	case "lang":
		pq.Langs = append(pq.Langs, lval)
	case "cat", "category":
		if isAdultKeyword(lval) {
			pq.AllowsAdult = true
		}
	case "is":
		switch lval {
		case "hdr", "hdr10", "hdr10+":
			opTags.HDR = true
		case "dv", "dovi", "dolbyvision":
			opTags.DV = true
		case "pack", "complete", "batch":
			opTags.Complete = true
		case "proper", "repack":
			opTags.Proper = true
		case "adult", "xxx", "nsfw", "porn":
			pq.AllowsAdult = true
		}
	}
}

func isAdultKeyword(tok string) bool {
	switch tok {
	case "xxx", "porn", "nsfw", "adult", "hentai", "jav", "erotica":
		return true
	}
	return false
}

func queryMentionsAdult(qLower string) bool {
	var tokBuf [32]rawToken
	toks := scanTokens(qLower, tokBuf[:0])
	for i := 0; i < len(toks); i++ {
		if isAdultKeyword(qLower[toks[i].start:toks[i].end]) {
			return true
		}
	}
	return false
}

func collectQueryLangs(qLower string, existing []string) []string {
	var tokBuf [32]rawToken
	toks := scanTokens(qLower, tokBuf[:0])
	out := existing
	for i := 0; i < len(toks); i++ {
		tok := qLower[toks[i].start:toks[i].end]
		switch tok {
		case "dubbed", "hindi", "vostfr", "latino", "castellano", "ita":
			out = append(out, tok)
		}
	}
	return out
}
