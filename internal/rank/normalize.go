package rank

import (
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Normalize reduces a release name to a bare content title for grouping:
// "[SubsPlease] Sousou no Frieren - 28 (1080p) [ABCD1234].mkv"
//
//	-> "sousou no frieren 28"
func Normalize(title string) string {
	content, year := SplitTitle(title)
	if year == "" {
		return content
	}
	if content == "" {
		return year
	}
	return content + " " + year
}

// SplitTitle cuts a release name into its content title and release year.
// Scene names lead with the title - "Title.Year.Res.Source.Audio-GROUP" - so
// the content is everything before the year (or before the first tech token
// when no year is present). The year may also hide inside bracketed metadata
// ("Title [2026, WEB-DL 1080p]"). A leading year is the title itself, not the
// release year ("1917 2019 1080p" -> "1917", 2019): among year tokens seen
// before the first tech token, the last one wins.
func SplitTitle(title string) (content, year string) {
	s := stripExtension(title)
	if s == "" {
		return "", ""
	}

	var tokBuf [64]rawToken
	toks := scanTokens(s, tokBuf[:0])
	if len(toks) == 0 {
		return "", ""
	}

	// Single scan: detect unambiguous release boundary (for ReleaseGroup & techCut),
	// season/episode boundary, contextual bare source boundary, and year tokens.
	hasUnambigBoundary := false
	seenMetaBefore := false
	techCut := len(s)

	for i := 0; i < len(toks); i++ {
		tok := s[toks[i].start:toks[i].end]

		if ok, consumed := matchUnambiguousBoundary(s, toks, i); ok {
			hasUnambigBoundary = true
			seenMetaBefore = true
			if toks[i].start < techCut {
				techCut = toks[i].start
			}
			i += consumed - 1
			continue
		}

		if sm, ok := matchSeasonEp(s, toks, i); ok {
			if toks[i].start < techCut {
				techCut = toks[i].start
			}
			i += sm.consumed - 1
			continue
		}

		if _, ok := isBareSourceToken(tok); ok {
			if i > 0 {
				isMeta := seenMetaBefore
				if !isMeta && i+1 < len(toks) {
					if okNext, _ := matchUnambiguousBoundary(s, toks, i+1); okNext {
						isMeta = true
					}
				}
				if isMeta && toks[i].start < techCut {
					techCut = toks[i].start
				}
			}
			continue
		}

		if isYearToken(tok) {
			seenMetaBefore = true
		}
	}

	// Strip trailing scene -GROUP when the title has release metadata, matching
	// ReleaseGroup's behavior without re-scanning.
	if _, dashIdx := trailingSceneGroup(s, hasUnambigBoundary); dashIdx > 0 {
		s = strings.TrimRight(s[:dashIdx], " \t")
		if techCut > len(s) {
			techCut = len(s)
		}
		for len(toks) > 0 && toks[len(toks)-1].start >= len(s) {
			toks = toks[:len(toks)-1]
		}
	}

	// Find release year: among year tokens before techCut (excluding a leading
	// year at byte 0), the last one wins; otherwise take the first year after
	// techCut (e.g. inside bracketed metadata).
	cut := techCut
	for i := 0; i < len(toks); i++ {
		tok := s[toks[i].start:toks[i].end]
		if !isYearToken(tok) {
			continue
		}
		pos := toks[i].start
		switch {
		case pos == 0:
			// a year the title starts with is content, never the release year
		case pos <= techCut:
			year = tok
			cut = pos
		case year == "":
			year = tok
		}
	}

	content = cleanContent(s[:cut])
	if content == "" {
		content = cleanContent(s) // a title can itself begin with a technical-looking word
	}
	return content, year
}

// cleanContent strips complete bracketed blocks (unwrapping parenthesized years),
// folds Unicode diacritics via NFKD, normalizes apostrophes and "&" -> "and",
// lowercases ASCII, and collapses whitespace in a single pass.
func cleanContent(s string) string {
	if s == "" {
		return ""
	}
	// Fast check for non-ASCII or brackets.
	hasNonASCII := false
	hasBrackets := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			hasNonASCII = true
		} else if c == '[' || c == '(' || c == '{' {
			hasBrackets = true
		}
	}

	// Strip complete bracketed segments (preserving parenthesized years like "(2010)").
	if hasBrackets {
		s = stripCompleteBrackets(s)
		if s == "" {
			return ""
		}
	}

	if !hasNonASCII {
		return cleanASCIIContent(s)
	}
	return cleanUnicodeContent(s)
}

// stripCompleteBrackets removes complete [...], (...), {...} blocks, unwrapping
// parenthesized 4-digit years "(2010)" -> " 2010 ". Unclosed opening brackets
// are left alone so cleanASCII/UnicodeContent turns them into spaces.
func stripCompleteBrackets(s string) string {
	var stack [128]byte
	var out []byte
	if len(s) <= len(stack) {
		out = stack[:0]
	} else {
		out = make([]byte, 0, len(s))
	}

	n := len(s)
	i := 0
	for i < n {
		c := s[i]
		if c == '[' || c == '(' || c == '{' {
			// Match reBracketed: [\[\(\{][^\]\)\}]*[\]\)\}]
			closePos := -1
			for j := i + 1; j < n; j++ {
				cj := s[j]
				if cj == ']' || cj == ')' || cj == '}' {
					closePos = j
					break
				}
			}
			if closePos != -1 {
				// Unwrap parenthesized 4-digit year: "(2010)" -> " 2010 "
				if c == '(' && s[closePos] == ')' && closePos-i-1 == 4 && isYearToken(s[i+1:closePos]) {
					out = append(out, ' ')
					out = append(out, s[i+1:closePos]...)
					out = append(out, ' ')
				} else {
					out = append(out, ' ')
				}
				i = closePos + 1
				continue
			}
		}
		out = append(out, c)
		i++
	}
	return string(out)
}

func cleanASCIIContent(s string) string {
	var stack [128]byte
	var out []byte
	if len(s)+16 <= len(stack) {
		out = stack[:0]
	} else {
		out = make([]byte, 0, len(s)+16)
	}

	needSpace := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			if needSpace && len(out) > 0 {
				out = append(out, ' ')
			}
			needSpace = false
			out = append(out, c)
		case c >= 'A' && c <= 'Z':
			if needSpace && len(out) > 0 {
				out = append(out, ' ')
			}
			needSpace = false
			out = append(out, c+32)
		case c == '\'':
			// Apostrophe normalization: "Schindler's" == "Schindlers"
		case c == '&':
			if len(out) > 0 {
				out = append(out, ' ')
			}
			out = append(out, 'a', 'n', 'd')
			needSpace = true
		default:
			if len(out) > 0 {
				needSpace = true
			}
		}
	}
	return string(out)
}

func cleanUnicodeContent(s string) string {
	// Pre-fold Latin letters/apostrophes that NFKD does not decompose to ASCII,
	// then decompose remaining diacritics via NFKD.
	var pre strings.Builder
	pre.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\u2019', '\u2018', '\u02BC', '`', '\'':
			// Drop ASCII & typographic apostrophes ("Schindler’s" == "Schindlers").
			continue
		case 'ø', 'Ø':
			pre.WriteByte('o')
		case 'ł', 'Ł':
			pre.WriteByte('l')
		case 'ß':
			pre.WriteString("ss")
		case 'æ', 'Æ':
			pre.WriteString("ae")
		case 'œ', 'Œ':
			pre.WriteString("oe")
		case 'đ', 'Đ', 'ð', 'Ð':
			pre.WriteByte('d')
		case 'þ', 'Þ':
			pre.WriteString("th")
		default:
			pre.WriteRune(r)
		}
	}

	decomposed := norm.NFKD.String(pre.String())
	var out strings.Builder
	out.Grow(len(decomposed))
	needSpace := false

	for _, r := range decomposed {
		if unicode.Is(unicode.Mn, r) {
			// Skip combining diacritical marks (e.g. é -> e + U+0301 -> e).
			continue
		}
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			if needSpace && out.Len() > 0 {
				out.WriteByte(' ')
			}
			needSpace = false
			out.WriteByte(byte(r))
		case r >= 'A' && r <= 'Z':
			if needSpace && out.Len() > 0 {
				out.WriteByte(' ')
			}
			needSpace = false
			out.WriteByte(byte(r + 32))
		case r == '&':
			if out.Len() > 0 {
				out.WriteByte(' ')
			}
			out.WriteString("and")
			needSpace = true
		default:
			if out.Len() > 0 {
				needSpace = true
			}
		}
	}
	return out.String()
}

// ReleaseGroup extracts the release group from a release name: either a leading
// anime bracketed group ("[SubsPlease]", "[Erai-raws]") or the trailing -GROUP
// tag of a scene release name. Returns "" when the name does not look like a
// release (so a hyphenated plain title never loses its last word).
func ReleaseGroup(title string) string {
	s := stripExtension(title)
	if s == "" {
		return ""
	}
	if g := leadingBracketGroup(s); g != "" {
		return g
	}
	var tokBuf [64]rawToken
	toks := scanTokens(s, tokBuf[:0])
	hasBoundary := false
	for i := 0; i < len(toks); i++ {
		if ok, _ := matchUnambiguousBoundary(s, toks, i); ok {
			hasBoundary = true
			break
		}
	}
	g, _ := trailingSceneGroup(s, hasBoundary)
	return g
}

// GroupKey clusters results that are the same content at the same quality:
// content title + year + resolution + season/episode marker.
func GroupKey(title string, t Tags) string {
	content, year := SplitTitle(title)
	res := t.Resolution.String()
	sm := seasonMarker(t)
	var b strings.Builder
	b.Grow(len(content) + len(year) + len(res) + len(sm) + 3)
	b.WriteString(content)
	b.WriteByte('|')
	b.WriteString(year)
	b.WriteByte('|')
	b.WriteString(res)
	b.WriteByte('|')
	b.WriteString(sm)
	return b.String()
}

func seasonMarker(t Tags) string {
	switch {
	case t.SeasonEnd > 0:
		return formatSeasonRange(t.Season, t.SeasonEnd)
	case t.Season > 0 && t.Episode > 0:
		return formatSeasonEp(t.Season, t.Episode)
	case t.Season > 0:
		return formatSeason(t.Season)
	}
	return ""
}

func appendTwoDigits(buf []byte, n int) []byte {
	if n >= 0 && n < 10 {
		return append(buf, '0', byte('0'+n))
	}
	if n >= 10 && n < 100 {
		return append(buf, byte('0'+n/10), byte('0'+n%10))
	}
	return strconv.AppendInt(buf, int64(n), 10)
}

func formatSeason(s int) string {
	var buf [8]byte
	b := append(buf[:0], 's')
	b = appendTwoDigits(b, s)
	return string(b)
}

func formatSeasonEp(s, e int) string {
	var buf [12]byte
	b := append(buf[:0], 's')
	b = appendTwoDigits(b, s)
	b = append(b, 'e')
	b = appendTwoDigits(b, e)
	return string(b)
}

func formatSeasonRange(s1, s2 int) string {
	var buf [12]byte
	b := append(buf[:0], 's')
	b = appendTwoDigits(b, s1)
	b = append(b, '-', 's')
	b = appendTwoDigits(b, s2)
	return string(b)
}

// ContentKey groups by title + year + season only (resolution-agnostic), used
// by autopilot to choose the best quality of the same content.
func ContentKey(title string, t Tags) string {
	content, year := SplitTitle(title)
	sm := seasonMarker(t)
	var b strings.Builder
	b.Grow(len(content) + len(year) + len(sm) + 2)
	b.WriteString(content)
	b.WriteByte('|')
	b.WriteString(year)
	b.WriteByte('|')
	b.WriteString(sm)
	return b.String()
}

// GroupKeyAndLabel computes both GroupKey and GroupLabel from an already-split
// (content, year) pair so callers avoid running SplitTitle multiple times.
func GroupKeyAndLabel(content, year string, t Tags) (key, label string) {
	res := t.Resolution.String()
	sm := seasonMarker(t)

	var kb strings.Builder
	kb.Grow(len(content) + len(year) + len(res) + len(sm) + 3)
	kb.WriteString(content)
	kb.WriteByte('|')
	kb.WriteString(year)
	kb.WriteByte('|')
	kb.WriteString(res)
	kb.WriteByte('|')
	kb.WriteString(sm)
	key = kb.String()

	var lb strings.Builder
	lb.Grow(len(content) + len(year) + len(sm) + len(res) + 6)
	lb.WriteString(content)
	if year != "" {
		lb.WriteByte(' ')
		lb.WriteString(year)
	}
	if sm != "" {
		lb.WriteByte(' ')
		lb.WriteString(sm)
	}
	if res != "" {
		lb.WriteString(" · ")
		lb.WriteString(res)
	}
	return key, lb.String()
}

// GroupLabel is a human-readable heading for a group: content title with the
// year, season, and resolution appended.
func GroupLabel(title string, t Tags) string {
	content, year := SplitTitle(title)
	_, label := GroupKeyAndLabel(content, year, t)
	return label
}
