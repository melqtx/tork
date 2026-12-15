// Package rank turns raw torrent release names into structured tags,
// normalized grouping keys, and quality scores. It is the shared foundation
// for smart ranking, the source-graph view, and autopilot.
package rank

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

type Resolution int

const (
	ResUnknown Resolution = iota
	Res480
	Res576
	Res720
	Res1080
	Res2160
)

func (r Resolution) String() string {
	switch r {
	case Res480:
		return "480p"
	case Res576:
		return "576p"
	case Res720:
		return "720p"
	case Res1080:
		return "1080p"
	case Res2160:
		return "2160p"
	}
	return ""
}

type Source int

const (
	SrcUnknown Source = iota
	SrcCam
	SrcDVD
	SrcHDTV
	SrcWebRip
	SrcWebDL
	SrcBluRay
	SrcRemux
)

func (s Source) String() string {
	switch s {
	case SrcCam:
		return "CAM"
	case SrcDVD:
		return "DVD"
	case SrcHDTV:
		return "HDTV"
	case SrcWebRip:
		return "WEBRip"
	case SrcWebDL:
		return "WEB-DL"
	case SrcBluRay:
		return "BluRay"
	case SrcRemux:
		return "REMUX"
	}
	return ""
}

// Tags is the structured interpretation of a release name. All fields are
// best-effort; a zero value simply means "not detected".
type Tags struct {
	Resolution Resolution
	Source     Source
	Codec      string // "x265", "x264", "av1", ""
	HDR        bool   // HDR / HDR10 / HDR10+
	DV         bool   // Dolby Vision
	Season     int    // 0 = none
	Episode    int    // 0 = none
	EpisodeEnd int    // >0 only for multi-episode ranges like S01E01-E04 or S01E01E02
	SeasonEnd  int    // >0 only for ranges like S01-S05
	Complete   bool   // complete/collection/batch, or a season range
	Audio      string // "Atmos", "TrueHD", "DTS-HD", "DTS-X", "FLAC", "DDP5.1", "DDP", "DTS", "AC3", "Opus", "AAC", ""
	Proper     bool   // PROPER / REPACK / RERIP
	Edition    string // "Extended", "IMAX", "Remastered", "Directors Cut", "Unrated", "Uncut", "Criterion", ""
	BitDepth   int    // 8, 10, 12, or 0
	Group      string // scene trailing -GROUP or anime leading [Group]
}

// IsPack reports whether the release covers a whole season (or more) rather
// than a single episode: a season with no episode, a range, or a complete set.
func (t Tags) IsPack() bool {
	if t.Complete || t.SeasonEnd > 0 {
		return true
	}
	return t.Season > 0 && t.Episode == 0
}

// rawToken is a byte span in the release string produced by the single-pass scanner.
type rawToken struct {
	start int
	end   int
	sep   byte // immediate separator byte before this token (0 if start of string)
}

// scanTokens tokenizes s into word spans (ASCII [A-Za-z0-9] or Unicode letters)
// in a single pass, writing into buf when possible to avoid heap allocations.
func scanTokens(s string, buf []rawToken) []rawToken {
	toks := buf[:0]
	n := len(s)
	i := 0
	for i < n {
		// Skip non-word delimiters.
		for i < n {
			b := s[i]
			if b < 0x80 {
				if isASCIIAlnum(b) {
					break
				}
				i++
			} else {
				r, sz := utf8.DecodeRuneInString(s[i:])
				if unicode.IsLetter(r) || unicode.IsDigit(r) {
					break
				}
				i += sz
			}
		}
		if i >= n {
			break
		}
		start := i
		var sep byte
		if start > 0 {
			sep = s[start-1]
		}
		for i < n {
			b := s[i]
			if b < 0x80 {
				if !isASCIIAlnum(b) {
					break
				}
				i++
			} else {
				r, sz := utf8.DecodeRuneInString(s[i:])
				if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
					break
				}
				i += sz
			}
		}
		toks = append(toks, rawToken{start: start, end: i, sep: sep})
	}
	return toks
}

func isASCIIAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isASCIIHex(b byte) bool {
	return isASCIIDigit(b) || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func lowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + 32
	}
	return b
}

// eqFoldASCII reports whether s equals lowerLit (which must already be lowercase ASCII).
func eqFoldASCII(s, lowerLit string) bool {
	if len(s) != len(lowerLit) {
		return false
	}
	for i := 0; i < len(s); i++ {
		if lowerASCII(s[i]) != lowerLit[i] {
			return false
		}
	}
	return true
}

func hasPrefixFoldASCII(s, lowerLit string) bool {
	if len(s) < len(lowerLit) {
		return false
	}
	for i := 0; i < len(lowerLit); i++ {
		if lowerASCII(s[i]) != lowerLit[i] {
			return false
		}
	}
	return true
}

func parseSmallUint(s string) (int, bool) {
	if len(s) == 0 || len(s) > 4 {
		return 0, false
	}
	v := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int(c-'0')
	}
	return v, true
}

func isYearToken(s string) bool {
	if len(s) != 4 {
		return false
	}
	return ((s[0] == '1' && s[1] == '9') || (s[0] == '2' && s[1] == '0')) &&
		isASCIIDigit(s[2]) && isASCIIDigit(s[3])
}

// stripExtension removes a trailing media/torrent file extension in O(1) without allocating.
func stripExtension(s string) string {
	end := len(s)
	for end > 0 && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\r' || s[end-1] == '\n') {
		end--
	}
	s = s[:end]
	dot := strings.LastIndexByte(s, '.')
	if dot <= 0 || dot >= len(s)-1 {
		return s
	}
	ext := s[dot+1:]
	if len(ext) < 2 || len(ext) > 7 {
		return s
	}
	switch len(ext) {
	case 2:
		if eqFoldASCII(ext, "ts") {
			return s[:dot]
		}
	case 3:
		if eqFoldASCII(ext, "mkv") || eqFoldASCII(ext, "mp4") || eqFoldASCII(ext, "avi") ||
			eqFoldASCII(ext, "mov") || eqFoldASCII(ext, "wmv") || eqFoldASCII(ext, "flv") ||
			eqFoldASCII(ext, "m4v") || eqFoldASCII(ext, "iso") {
			return s[:dot]
		}
	case 7:
		if eqFoldASCII(ext, "torrent") {
			return s[:dot]
		}
	}
	return s
}

func codecRank(c string) int {
	switch c {
	case "av1":
		return 3
	case "x265":
		return 2
	case "x264":
		return 1
	}
	return 0
}

func audioRank(a string) int {
	switch a {
	case "Atmos":
		return 10
	case "TrueHD":
		return 9
	case "DTS-HD", "DTS-X":
		return 8
	case "FLAC":
		return 7
	case "DDP5.1":
		return 6
	case "DDP":
		return 5
	case "DTS":
		return 4
	case "AC3":
		return 3
	case "Opus":
		return 2
	case "AAC":
		return 1
	}
	return 0
}

// onlySpacesOrHyphen reports whether s[a:b] contains at most spaces and a single hyphen.
func hasHyphenBetween(s string, a, b int) bool {
	if a > b {
		return false
	}
	seenHyphen := false
	for i := a; i < b; i++ {
		switch s[i] {
		case '-':
			if seenHyphen {
				return false
			}
			seenHyphen = true
		case ' ', '\t':
		default:
			return false
		}
	}
	return seenHyphen
}

// isSimpleGap reports whether s[a:b] contains only spaces, dots, underscores, or hyphens.
func isSimpleGap(s string, a, b int) bool {
	if a > b || b-a > 3 {
		return false
	}
	for i := a; i < b; i++ {
		switch s[i] {
		case ' ', '.', '_', '-':
		default:
			return false
		}
	}
	return true
}

// parseResToken classifies a single resolution token.
func parseResToken(tok string) Resolution {
	switch len(tok) {
	case 2:
		if eqFoldASCII(tok, "4k") {
			return Res2160
		}
	case 3:
		if eqFoldASCII(tok, "uhd") {
			return Res2160
		}
	case 4:
		c3 := lowerASCII(tok[3])
		if c3 == 'p' || c3 == 'i' {
			if tok[0] == '7' && tok[1] == '2' && tok[2] == '0' {
				return Res720
			}
			if tok[0] == '5' && tok[1] == '7' && tok[2] == '6' {
				return Res576
			}
			if tok[0] == '4' && tok[1] == '8' && tok[2] == '0' {
				return Res480
			}
		}
	case 5:
		c4 := lowerASCII(tok[4])
		if c4 == 'p' || c4 == 'i' {
			if tok[0] == '2' && tok[1] == '1' && tok[2] == '6' && tok[3] == '0' && c4 == 'p' {
				return Res2160
			}
			if tok[0] == '1' && tok[1] == '0' && tok[2] == '8' && tok[3] == '0' {
				return Res1080
			}
		}
	}
	return ResUnknown
}

// matchUnambiguousBoundary checks if token i (and optionally i+1) is an unambiguous
// release metadata boundary (resolution, unambiguous source, codec, or xvid/divx).
// Returns (isBoundary, consumedTokens).
func matchUnambiguousBoundary(s string, toks []rawToken, i int) (bool, int) {
	tok := s[toks[i].start:toks[i].end]
	if parseResToken(tok) != ResUnknown {
		return true, 1
	}
	if _, n := matchUnambiguousSource(s, toks, i); n > 0 {
		return true, n
	}
	if _, n := matchCodec(s, toks, i); n > 0 {
		return true, n
	}
	if eqFoldASCII(tok, "xvid") || eqFoldASCII(tok, "divx") {
		return true, 1
	}
	return false, 0
}

func matchUnambiguousSource(s string, toks []rawToken, i int) (Source, int) {
	tok := s[toks[i].start:toks[i].end]
	hasNext := i+1 < len(toks)
	var next string
	if hasNext {
		next = s[toks[i+1].start:toks[i+1].end]
	}

	switch lowerASCII(tok[0]) {
	case 'r':
		if eqFoldASCII(tok, "remux") {
			return SrcRemux, 1
		}
	case 'b':
		if eqFoldASCII(tok, "bluray") || eqFoldASCII(tok, "bdrip") || eqFoldASCII(tok, "brrip") || eqFoldASCII(tok, "bdmv") {
			return SrcBluRay, 1
		}
		if eqFoldASCII(tok, "blu") && hasNext && eqFoldASCII(next, "ray") &&
			(toks[i+1].start-toks[i].end == 1 && s[toks[i].end] == '-') {
			return SrcBluRay, 2
		}
	case 'w':
		if eqFoldASCII(tok, "webrip") {
			return SrcWebRip, 1
		}
		if eqFoldASCII(tok, "webdl") {
			return SrcWebDL, 1
		}
		if eqFoldASCII(tok, "web") && hasNext {
			gap := toks[i+1].start - toks[i].end
			if gap == 1 && s[toks[i].end] == '-' && eqFoldASCII(next, "rip") {
				return SrcWebRip, 2
			}
			if gap <= 1 && (gap == 0 || s[toks[i].end] == '-' || s[toks[i].end] == '.' || s[toks[i].end] == '_' || s[toks[i].end] == ' ') && eqFoldASCII(next, "dl") {
				return SrcWebDL, 2
			}
		}
	case 'h':
		if eqFoldASCII(tok, "hdtv") || eqFoldASCII(tok, "pdtv") {
			return SrcHDTV, 1
		}
		if eqFoldASCII(tok, "hdcam") || eqFoldASCII(tok, "hdts") || eqFoldASCII(tok, "hdtc") {
			return SrcCam, 1
		}
	case 'p':
		if eqFoldASCII(tok, "pdtv") {
			return SrcHDTV, 1
		}
	case 'd':
		if eqFoldASCII(tok, "dvdrip") || eqFoldASCII(tok, "dvdr") {
			return SrcDVD, 1
		}
	case 'c':
		if eqFoldASCII(tok, "camrip") {
			return SrcCam, 1
		}
	case 't':
		if eqFoldASCII(tok, "telesync") || eqFoldASCII(tok, "telecine") {
			return SrcCam, 1
		}
	}
	return SrcUnknown, 0
}

func matchCodec(s string, toks []rawToken, i int) (string, int) {
	tok := s[toks[i].start:toks[i].end]
	switch lowerASCII(tok[0]) {
	case 'a':
		if eqFoldASCII(tok, "av1") {
			return "av1", 1
		}
		if eqFoldASCII(tok, "avc") {
			return "x264", 1
		}
	case 'x':
		if eqFoldASCII(tok, "x265") {
			return "x265", 1
		}
		if eqFoldASCII(tok, "x264") {
			return "x264", 1
		}
	case 'h':
		if eqFoldASCII(tok, "hevc") || eqFoldASCII(tok, "h265") {
			return "x265", 1
		}
		if eqFoldASCII(tok, "h264") {
			return "x264", 1
		}
		if len(tok) == 1 && i+1 < len(toks) {
			gap := toks[i+1].start - toks[i].end
			if gap <= 1 && (gap == 0 || s[toks[i].end] == '.' || s[toks[i].end] == ' ' || s[toks[i].end] == '-') {
				next := s[toks[i+1].start:toks[i+1].end]
				if next == "265" {
					return "x265", 2
				}
				if next == "264" {
					return "x264", 2
				}
			}
		}
	}
	return "", 0
}

type seasonMatch struct {
	season     int
	seasonEnd  int
	episode    int
	episodeEnd int
	complete   bool
	consumed   int
}

// matchSeasonEp parses S01-S05, S01E01-E04, S01E01E02, S02E05, S02 E05, S02,
// 1x02, 01x02-04, Season 3, Seasons 1-5.
func matchSeasonEp(s string, toks []rawToken, i int) (seasonMatch, bool) {
	tok := s[toks[i].start:toks[i].end]
	if len(tok) < 2 {
		return seasonMatch{}, false
	}
	c0 := lowerASCII(tok[0])

	// Pattern 1: "season" / "seasons" followed by number (and optional -number)
	if c0 == 's' && (eqFoldASCII(tok, "season") || eqFoldASCII(tok, "seasons")) {
		if i+1 < len(toks) && isSimpleGap(s, toks[i].end, toks[i+1].start) {
			if sn, ok := parseSmallUint(s[toks[i+1].start:toks[i+1].end]); ok && sn > 0 && sn <= 99 {
				sm := seasonMatch{season: sn, consumed: 2}
				// Check Season 1-5
				if i+2 < len(toks) && hasHyphenBetween(s, toks[i+1].end, toks[i+2].start) {
					if sn2, ok := parseSmallUint(s[toks[i+2].start:toks[i+2].end]); ok && sn2 >= sn && sn2 <= 99 {
						sm.seasonEnd = sn2
						sm.complete = true
						sm.consumed = 3
					}
				}
				return sm, true
			}
		}
		return seasonMatch{}, false
	}

	// Pattern 2: S<digits>... (S01, S01-S05, S01E05, S01E01E02, S01E01-E04, S01 E05)
	if c0 == 's' && isASCIIDigit(tok[1]) {
		// Parse 1-2 season digits after 's'
		p := 1
		for p < len(tok) && isASCIIDigit(tok[p]) {
			p++
		}
		snLen := p - 1
		if snLen < 1 || snLen > 2 {
			return seasonMatch{}, false
		}
		sn, ok := parseSmallUint(tok[1:p])
		if !ok {
			return seasonMatch{}, false
		}

		// Case 2a: token ends right after S<digits>
		if p == len(tok) {
			// Check season range: S01-S05 or S01-05
			if i+1 < len(toks) && hasHyphenBetween(s, toks[i].end, toks[i+1].start) {
				next := s[toks[i+1].start:toks[i+1].end]
				nextNum := next
				if len(next) >= 2 && lowerASCII(next[0]) == 's' && isASCIIDigit(next[1]) {
					nextNum = next[1:]
				}
				if len(nextNum) >= 1 && len(nextNum) <= 2 {
					if sn2, ok := parseSmallUint(nextNum); ok && sn2 >= sn {
						return seasonMatch{season: sn, seasonEnd: sn2, complete: true, consumed: 2}, true
					}
				}
			}
			// Check S01 E05 (space-separated episode)
			if i+1 < len(toks) {
				gap := s[toks[i].end:toks[i+1].start]
				onlySpace := true
				for k := 0; k < len(gap); k++ {
					if gap[k] != ' ' && gap[k] != '\t' {
						onlySpace = false
						break
					}
				}
				if onlySpace {
					next := s[toks[i+1].start:toks[i+1].end]
					if len(next) >= 2 && len(next) <= 4 && lowerASCII(next[0]) == 'e' {
						if ep, ok := parseSmallUint(next[1:]); ok {
							return seasonMatch{season: sn, episode: ep, consumed: 2}, true
						}
					}
				}
			}
			return seasonMatch{season: sn, consumed: 1}, true
		}

		// Case 2b: S<digits>E<digits>[E<digits>...]
		if lowerASCII(tok[p]) == 'e' && p+1 < len(tok) && isASCIIDigit(tok[p+1]) {
			epStartPos := p + 1
			q := epStartPos
			for q < len(tok) && isASCIIDigit(tok[q]) {
				q++
			}
			if q-epStartPos < 1 || q-epStartPos > 3 {
				return seasonMatch{}, false
			}
			ep, ok := parseSmallUint(tok[epStartPos:q])
			if !ok {
				return seasonMatch{}, false
			}
			epEnd := 0
			// Chained episodes inside same token: S01E01E02 or S01E01E02E03
			for q < len(tok) {
				if lowerASCII(tok[q]) != 'e' || q+1 >= len(tok) || !isASCIIDigit(tok[q+1]) {
					return seasonMatch{}, false // trailing garbage, not a clean SxxEyy token
				}
				e2Start := q + 1
				q = e2Start
				for q < len(tok) && isASCIIDigit(tok[q]) {
					q++
				}
				if q-e2Start < 1 || q-e2Start > 3 {
					return seasonMatch{}, false
				}
				if e2, ok := parseSmallUint(tok[e2Start:q]); ok && e2 > ep {
					epEnd = e2
				}
			}
			consumed := 1
			// Check hyphenated range: S01E01-E04 or S01E01-04
			if epEnd == 0 && i+1 < len(toks) && hasHyphenBetween(s, toks[i].end, toks[i+1].start) {
				next := s[toks[i+1].start:toks[i+1].end]
				nextNum := next
				if len(next) >= 2 && lowerASCII(next[0]) == 'e' && isASCIIDigit(next[1]) {
					nextNum = next[1:]
				}
				if len(nextNum) >= 1 && len(nextNum) <= 3 {
					if e2, ok := parseSmallUint(nextNum); ok && e2 > ep && e2 <= 999 {
						epEnd = e2
						consumed = 2
					}
				}
			}
			return seasonMatch{season: sn, episode: ep, episodeEnd: epEnd, consumed: consumed}, true
		}
		return seasonMatch{}, false
	}

	// Pattern 3: 1x02 / 01x02 / 1x02-04 (require >=2 digits for episode so "4x4" doesn't false-match)
	if isASCIIDigit(c0) && len(tok) >= 4 && len(tok) <= 6 {
		xPos := -1
		for k := 1; k <= 2 && k < len(tok)-2; k++ {
			if tok[k] == 'x' || tok[k] == 'X' {
				xPos = k
				break
			}
		}
		if xPos > 0 {
			epPart := tok[xPos+1:]
			if len(epPart) >= 2 && len(epPart) <= 3 {
				sn, ok1 := parseSmallUint(tok[:xPos])
				ep, ok2 := parseSmallUint(epPart)
				if ok1 && ok2 && sn > 0 && sn <= 50 && ep > 0 && ep <= 999 {
					sm := seasonMatch{season: sn, episode: ep, consumed: 1}
					if i+1 < len(toks) && hasHyphenBetween(s, toks[i].end, toks[i+1].start) {
						next := s[toks[i+1].start:toks[i+1].end]
						if len(next) >= 2 && len(next) <= 3 {
							if e2, ok := parseSmallUint(next); ok && e2 > ep && e2 <= 999 {
								sm.episodeEnd = e2
								sm.consumed = 2
							}
						}
					}
					return sm, true
				}
			}
		}
	}
	return seasonMatch{}, false
}

func isBareSourceToken(tok string) (Source, bool) {
	switch len(tok) {
	case 2:
		if eqFoldASCII(tok, "ts") || eqFoldASCII(tok, "tc") {
			return SrcCam, true
		}
	case 3:
		if eqFoldASCII(tok, "web") {
			return SrcWebDL, true
		}
		if eqFoldASCII(tok, "cam") {
			return SrcCam, true
		}
		if eqFoldASCII(tok, "dvd") {
			return SrcDVD, true
		}
	}
	return SrcUnknown, false
}

// matchAudio checks token i (and optionally i+1..i+2) for an audio codec tag.
func matchAudio(s string, toks []rawToken, i int) (string, int) {
	tok := s[toks[i].start:toks[i].end]
	hasNext := i+1 < len(toks)
	var next string
	if hasNext {
		next = s[toks[i+1].start:toks[i+1].end]
	}

	switch lowerASCII(tok[0]) {
	case 'a':
		if eqFoldASCII(tok, "atmos") {
			return "Atmos", 1
		}
		if eqFoldASCII(tok, "ac3") {
			return "AC3", 1
		}
		if eqFoldASCII(tok, "ac") && hasNext && next == "3" && toks[i+1].start-toks[i].end <= 1 {
			return "AC3", 2
		}
		if eqFoldASCII(tok, "aac") || eqFoldASCII(tok, "aac2") || eqFoldASCII(tok, "aac5") || eqFoldASCII(tok, "aac20") || eqFoldASCII(tok, "aac51") {
			return "AAC", 1
		}
	case 't':
		if eqFoldASCII(tok, "truehd") || eqFoldASCII(tok, "truehd7") || eqFoldASCII(tok, "truehd5") {
			return "TrueHD", 1
		}
		if eqFoldASCII(tok, "true") && hasNext && eqFoldASCII(next, "hd") && toks[i+1].start-toks[i].end <= 1 {
			return "TrueHD", 2
		}
	case 'd':
		if eqFoldASCII(tok, "dtshd") {
			return "DTS-HD", 1
		}
		if eqFoldASCII(tok, "dtsx") {
			return "DTS-X", 1
		}
		if eqFoldASCII(tok, "dts") {
			if hasNext && toks[i+1].start-toks[i].end <= 1 {
				if eqFoldASCII(next, "hd") {
					return "DTS-HD", 2
				}
				if eqFoldASCII(next, "x") && s[toks[i].end] == '-' {
					return "DTS-X", 2
				}
			}
			return "DTS", 1
		}
		if eqFoldASCII(tok, "ddp51") || eqFoldASCII(tok, "ddpa51") {
			return "DDP5.1", 1
		}
		if eqFoldASCII(tok, "ddp5") || eqFoldASCII(tok, "ddpa5") {
			if hasNext && next == "1" && toks[i+1].start-toks[i].end == 1 && s[toks[i].end] == '.' {
				return "DDP5.1", 2
			}
			return "DDP5.1", 1
		}
		if eqFoldASCII(tok, "ddp") || eqFoldASCII(tok, "ddpa") || eqFoldASCII(tok, "ddp2") || eqFoldASCII(tok, "ddp7") {
			if hasNext && next == "5" && i+2 < len(toks) && s[toks[i+2].start:toks[i+2].end] == "1" && toks[i+2].start-toks[i+1].end == 1 && s[toks[i+1].end] == '.' {
				return "DDP5.1", 3
			}
			return "DDP", 1
		}
		if eqFoldASCII(tok, "dd") && toks[i].end < len(s) && s[toks[i].end] == '+' {
			if hasNext && next == "5" && i+2 < len(toks) && s[toks[i+2].start:toks[i+2].end] == "1" {
				return "DDP5.1", 3
			}
			return "DDP", 1
		}
		if eqFoldASCII(tok, "dd51") || eqFoldASCII(tok, "dd5") {
			return "AC3", 1
		}
	case 'e':
		if eqFoldASCII(tok, "eac3") || eqFoldASCII(tok, "eac351") {
			return "DDP5.1", 1
		}
		if len(tok) == 1 && hasNext && eqFoldASCII(next, "ac3") && toks[i+1].start-toks[i].end == 1 && s[toks[i].end] == '-' {
			return "DDP", 2
		}
	case 'f':
		if eqFoldASCII(tok, "flac") {
			return "FLAC", 1
		}
	case 'o':
		if eqFoldASCII(tok, "opus") {
			return "Opus", 1
		}
	}
	return "", 0
}

func matchHDR(s string, toks []rawToken, i int) bool {
	tok := s[toks[i].start:toks[i].end]
	if len(tok) < 3 || len(tok) > 9 {
		return false
	}
	if !hasPrefixFoldASCII(tok, "hdr") {
		return false
	}
	rest := tok[3:]
	return rest == "" || rest == "10" || eqFoldASCII(rest, "10p") || eqFoldASCII(rest, "10plus") ||
		eqFoldASCII(rest, "p") || eqFoldASCII(rest, "plus")
}

func matchDV(s string, toks []rawToken, i int) (bool, int) {
	tok := s[toks[i].start:toks[i].end]
	if eqFoldASCII(tok, "dv") || eqFoldASCII(tok, "dovi") || eqFoldASCII(tok, "dolbyvision") {
		return true, 1
	}
	if eqFoldASCII(tok, "dolby") && i+1 < len(toks) && isSimpleGap(s, toks[i].end, toks[i+1].start) {
		if eqFoldASCII(s[toks[i+1].start:toks[i+1].end], "vision") {
			return true, 2
		}
	}
	return false, 0
}

func matchBitDepth(s string, toks []rawToken, i int) (int, int) {
	tok := s[toks[i].start:toks[i].end]
	switch {
	case eqFoldASCII(tok, "10bit") || eqFoldASCII(tok, "10bits") || eqFoldASCII(tok, "hi10p") || eqFoldASCII(tok, "hi10"):
		return 10, 1
	case eqFoldASCII(tok, "12bit") || eqFoldASCII(tok, "12bits"):
		return 12, 1
	case eqFoldASCII(tok, "8bit") || eqFoldASCII(tok, "8bits"):
		return 8, 1
	case (tok == "10" || tok == "12" || tok == "8") && i+1 < len(toks) && toks[i+1].start-toks[i].end <= 1:
		next := s[toks[i+1].start:toks[i+1].end]
		if eqFoldASCII(next, "bit") || eqFoldASCII(next, "bits") {
			v, _ := parseSmallUint(tok)
			return v, 2
		}
	}
	return 0, 0
}

func matchEdition(s string, toks []rawToken, i int) (string, int) {
	if i == 0 {
		return "", 0
	}
	tok := s[toks[i].start:toks[i].end]
	switch lowerASCII(tok[0]) {
	case 'e':
		if eqFoldASCII(tok, "extended") {
			return "Extended", 1
		}
	case 'i':
		if eqFoldASCII(tok, "imax") {
			return "IMAX", 1
		}
	case 'r':
		if eqFoldASCII(tok, "remastered") {
			return "Remastered", 1
		}
	case 'd':
		if eqFoldASCII(tok, "directors") && i+1 < len(toks) && eqFoldASCII(s[toks[i+1].start:toks[i+1].end], "cut") {
			return "Directors Cut", 2
		}
		if eqFoldASCII(tok, "director") && i+2 < len(toks) &&
			eqFoldASCII(s[toks[i+1].start:toks[i+1].end], "s") &&
			eqFoldASCII(s[toks[i+2].start:toks[i+2].end], "cut") {
			return "Directors Cut", 3
		}
	case 'u':
		if eqFoldASCII(tok, "unrated") {
			return "Unrated", 1
		}
		if eqFoldASCII(tok, "uncut") {
			return "Uncut", 1
		}
	case 'c':
		if eqFoldASCII(tok, "criterion") {
			return "Criterion", 1
		}
	}
	return "", 0
}

// isNoiseOrTechGroup rejects tech tokens from being misinterpreted as release groups.
func isNoiseOrTechGroup(g string) bool {
	if isYearToken(g) || parseResToken(g) != ResUnknown {
		return true
	}
	// 8-char hex CRC32 like ABCD1234
	if len(g) == 8 {
		allHex := true
		hasDigit := false
		for i := 0; i < 8; i++ {
			if !isASCIIHex(g[i]) {
				allHex = false
				break
			}
			if isASCIIDigit(g[i]) {
				hasDigit = true
			}
		}
		if allHex && hasDigit {
			return true
		}
	}
	// Season/episode tokens like S05, E04, S01E02
	if len(g) >= 2 && (lowerASCII(g[0]) == 's' || lowerASCII(g[0]) == 'e') && isASCIIDigit(g[1]) {
		allDigits := true
		for i := 2; i < len(g); i++ {
			if !isASCIIDigit(g[i]) {
				allDigits = false
				break
			}
		}
		if allDigits {
			return true
		}
	}
	// Known audio/video/release decoration tokens.
	switch lowerASCII(g[0]) {
	case 'a':
		return eqFoldASCII(g, "aac") || hasPrefixFoldASCII(g, "aac") && allDigits(g[3:]) ||
			eqFoldASCII(g, "ac3") || eqFoldASCII(g, "atmos") || eqFoldASCII(g, "audio") ||
			eqFoldASCII(g, "amzn") || eqFoldASCII(g, "atvp") || eqFoldASCII(g, "avc") ||
			eqFoldASCII(g, "av1") || eqFoldASCII(g, "azw3")
	case 'b':
		return eqFoldASCII(g, "bluray") || eqFoldASCII(g, "bdrip") || eqFoldASCII(g, "brrip") ||
			eqFoldASCII(g, "bdmv") || eqFoldASCII(g, "bd") || eqFoldASCII(g, "bit") ||
			eqFoldASCII(g, "bits") || eqFoldASCII(g, "batch")
	case 'c':
		return eqFoldASCII(g, "cam") || eqFoldASCII(g, "camrip") || eqFoldASCII(g, "complete")
	case 'd':
		return eqFoldASCII(g, "dl") || eqFoldASCII(g, "dts") || eqFoldASCII(g, "dtshd") ||
			eqFoldASCII(g, "dtsx") || eqFoldASCII(g, "dolby") || eqFoldASCII(g, "dovi") ||
			eqFoldASCII(g, "dv") || eqFoldASCII(g, "dual") || eqFoldASCII(g, "dubbed") ||
			eqFoldASCII(g, "dub") || eqFoldASCII(g, "dsnp") || eqFoldASCII(g, "dvdrip") ||
			eqFoldASCII(g, "dvd") || eqFoldASCII(g, "divx") || eqFoldASCII(g, "ddp") ||
			hasPrefixFoldASCII(g, "dd") && (len(g) > 2 && (isASCIIDigit(g[2]) || lowerASCII(g[2]) == 'p'))
	case 'e':
		return eqFoldASCII(g, "eac3") || hasPrefixFoldASCII(g, "eac3") && allDigits(g[4:]) ||
			eqFoldASCII(g, "extended") || eqFoldASCII(g, "epub") || eqFoldASCII(g, "eng")
	case 'f':
		return eqFoldASCII(g, "flac")
	case 'h':
		return eqFoldASCII(g, "hd") || eqFoldASCII(g, "hdr") || hasPrefixFoldASCII(g, "hdr") ||
			eqFoldASCII(g, "hi10p") || eqFoldASCII(g, "hybrid") || eqFoldASCII(g, "hc") ||
			eqFoldASCII(g, "hmax") || eqFoldASCII(g, "hdtv") || eqFoldASCII(g, "hdcam") ||
			eqFoldASCII(g, "hdts") || eqFoldASCII(g, "hevc") || eqFoldASCII(g, "h264") ||
			eqFoldASCII(g, "h265")
	case 'i':
		return eqFoldASCII(g, "internal") || eqFoldASCII(g, "imax") || eqFoldASCII(g, "itunes")
	case 'j':
		return eqFoldASCII(g, "jap") || eqFoldASCII(g, "jpn")
	case 'l':
		return eqFoldASCII(g, "limited")
	case 'm':
		return eqFoldASCII(g, "mp3") || eqFoldASCII(g, "multi") || eqFoldASCII(g, "mobi") || eqFoldASCII(g, "ma")
	case 'n':
		return eqFoldASCII(g, "nordic") || eqFoldASCII(g, "nf")
	case 'o':
		return eqFoldASCII(g, "opus")
	case 'p':
		return eqFoldASCII(g, "proper")
	case 'r':
		return eqFoldASCII(g, "ray") || eqFoldASCII(g, "rip") || eqFoldASCII(g, "repack") ||
			eqFoldASCII(g, "remastered") || eqFoldASCII(g, "readnfo") || eqFoldASCII(g, "remux") ||
			eqFoldASCII(g, "raw")
	case 's':
		return eqFoldASCII(g, "sdr") || eqFoldASCII(g, "subbed") || eqFoldASCII(g, "sub") || eqFoldASCII(g, "subs")
	case 't':
		return eqFoldASCII(g, "truehd") || hasPrefixFoldASCII(g, "truehd") && allDigits(g[6:]) ||
			eqFoldASCII(g, "telesync") || eqFoldASCII(g, "telecine") || eqFoldASCII(g, "ts") || eqFoldASCII(g, "tc")
	case 'u':
		return eqFoldASCII(g, "unrated") || eqFoldASCII(g, "uncut")
	case 'v':
		return eqFoldASCII(g, "vision") || eqFoldASCII(g, "vostfr") ||
			(len(g) == 3 && lowerASCII(g[1]) == 'f' && (lowerASCII(g[2]) == 'f' || lowerASCII(g[2]) == 'q' || isASCIIDigit(g[2]))) ||
			eqFoldASCII(g, "vf")
	case 'w':
		return eqFoldASCII(g, "webrip") || eqFoldASCII(g, "webdl") || eqFoldASCII(g, "web")
	case 'x':
		return eqFoldASCII(g, "xvid") || eqFoldASCII(g, "x264") || eqFoldASCII(g, "x265")
	case '1', '2', '6', '7', '8':
		return eqFoldASCII(g, "10bit") || eqFoldASCII(g, "10bits") || eqFoldASCII(g, "8bit") ||
			eqFoldASCII(g, "12bit") || eqFoldASCII(g, "2ch") || eqFoldASCII(g, "6ch") ||
			eqFoldASCII(g, "7ch") || eqFoldASCII(g, "8ch") || g == "264" || g == "265"
	}
	return false
}

func allDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isASCIIDigit(s[i]) {
			return false
		}
	}
	return true
}

// leadingBracketGroup extracts a leading anime release group like "[SubsPlease]" or "[Erai-raws]".
func leadingBracketGroup(s string) string {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	if i >= len(s) || s[i] != '[' {
		return ""
	}
	closeIdx := -1
	for j := i + 1; j < len(s); j++ {
		if s[j] == '[' {
			return ""
		}
		if s[j] == ']' {
			closeIdx = j
			break
		}
	}
	if closeIdx <= i+1 || closeIdx >= len(s)-1 {
		return ""
	}
	// Require non-whitespace content after the leading bracket.
	hasAfter := false
	for j := closeIdx + 1; j < len(s); j++ {
		if s[j] != ' ' && s[j] != '\t' {
			hasAfter = true
			break
		}
	}
	if !hasAfter {
		return ""
	}
	inner := strings.TrimSpace(s[i+1 : closeIdx])
	if len(inner) < 2 || len(inner) > 24 {
		return ""
	}
	hasLetter := false
	for j := 0; j < len(inner); j++ {
		c := inner[j]
		if isASCIILetter(c) {
			hasLetter = true
			continue
		}
		if isASCIIDigit(c) || c == '-' || c == '_' || c == '.' || c == ' ' || c == '&' || c == '\'' || c == '+' {
			continue
		}
		return ""
	}
	if !hasLetter || isNoiseOrTechGroup(inner) {
		return ""
	}
	return inner
}

// trailingSceneGroup extracts the trailing "-GROUP" from an extension-stripped title
// when the title has release metadata. Returns (group, dashIdx).
func trailingSceneGroup(s string, hasReleaseBoundary bool) (string, int) {
	if !hasReleaseBoundary || len(s) < 4 {
		return "", -1
	}
	end := len(s)
	for end > 0 && (s[end-1] == ' ' || s[end-1] == '\t') {
		end--
	}
	start := end
	for start > 0 && isASCIIAlnum(s[start-1]) {
		start--
	}
	n := end - start
	if n < 2 || n > 15 || start == 0 || s[start-1] != '-' {
		return "", -1
	}
	g := s[start:end]
	if isNoiseOrTechGroup(g) {
		return "", -1
	}
	return g, start - 1
}

// Parse extracts structured tags from a release name in a single fast token pass.
func Parse(title string) Tags {
	var t Tags
	s := stripExtension(title)
	if s == "" {
		return t
	}

	var tokBuf [64]rawToken
	toks := scanTokens(s, tokBuf[:0])
	if len(toks) == 0 {
		return t
	}

	// Track whether an unambiguous release boundary or year appeared before token i,
	// so contextual bare sources (web/cam/ts/tc) are resolved in the same pass.
	seenMetaBefore := false
	hasReleaseBoundary := false
	haveSeason := false

	// Remember contextual bare source candidates seen before any boundary (could still
	// qualify if immediately followed by a boundary).
	for i := 0; i < len(toks); i++ {
		tok := s[toks[i].start:toks[i].end]

		// 1. Resolution (highest wins)
		if res := parseResToken(tok); res != ResUnknown {
			if res > t.Resolution {
				t.Resolution = res
			}
			seenMetaBefore = true
			hasReleaseBoundary = true
			continue
		}

		// 2. Unambiguous Source (strongest wins)
		if src, consumed := matchUnambiguousSource(s, toks, i); consumed > 0 {
			if src > t.Source {
				t.Source = src
			}
			seenMetaBefore = true
			hasReleaseBoundary = true
			i += consumed - 1
			continue
		}

		// 3. Codec (av1 > x265 > x264)
		if codec, consumed := matchCodec(s, toks, i); consumed > 0 {
			if codecRank(codec) > codecRank(t.Codec) {
				t.Codec = codec
			}
			seenMetaBefore = true
			hasReleaseBoundary = true
			i += consumed - 1
			continue
		}

		// 4. Season / Episode (ranges win over single season/ep)
		if sm, ok := matchSeasonEp(s, toks, i); ok {
			if !haveSeason || (sm.seasonEnd > 0 && t.SeasonEnd == 0) {
				t.Season = sm.season
				t.SeasonEnd = sm.seasonEnd
				t.Episode = sm.episode
				t.EpisodeEnd = sm.episodeEnd
				if sm.complete {
					t.Complete = true
				}
				haveSeason = true
			}
			i += sm.consumed - 1
			continue
		}

		// 5. Bare / contextual source (dvd unconditional; web/cam/ts/tc require metadata context)
		if bareSrc, ok := isBareSourceToken(tok); ok {
			if bareSrc == SrcDVD {
				if SrcDVD > t.Source {
					t.Source = SrcDVD
				}
			} else if i > 0 {
				isMeta := seenMetaBefore
				if !isMeta && i+1 < len(toks) {
					if okNext, _ := matchUnambiguousBoundary(s, toks, i+1); okNext {
						isMeta = true
					}
				}
				if isMeta && bareSrc > t.Source {
					t.Source = bareSrc
				}
			}
			continue
		}

		// 6. HDR / DV
		if matchHDR(s, toks, i) {
			t.HDR = true
			continue
		}
		if okDV, consumed := matchDV(s, toks, i); okDV {
			t.DV = true
			i += consumed - 1
			continue
		}

		// 7. Audio
		if aud, consumed := matchAudio(s, toks, i); consumed > 0 {
			if audioRank(aud) > audioRank(t.Audio) {
				t.Audio = aud
			}
			i += consumed - 1
			continue
		}

		// 8. BitDepth
		if bd, consumed := matchBitDepth(s, toks, i); consumed > 0 {
			if bd > t.BitDepth {
				t.BitDepth = bd
			}
			i += consumed - 1
			continue
		}

		// 9. Proper / Repack
		if eqFoldASCII(tok, "proper") || eqFoldASCII(tok, "repack") || eqFoldASCII(tok, "rerip") {
			t.Proper = true
			continue
		}

		// 10. Edition
		if t.Edition == "" {
			if ed, consumed := matchEdition(s, toks, i); consumed > 0 {
				t.Edition = ed
				i += consumed - 1
				continue
			}
		}

		// 11. Complete / Collection / Batch / All Seasons
		if eqFoldASCII(tok, "complete") || eqFoldASCII(tok, "collection") || eqFoldASCII(tok, "batch") {
			t.Complete = true
			continue
		}
		if eqFoldASCII(tok, "all") && i+1 < len(toks) && isSimpleGap(s, toks[i].end, toks[i+1].start) &&
			eqFoldASCII(s[toks[i+1].start:toks[i+1].end], "seasons") {
			t.Complete = true
			i++
			continue
		}

		// 12. Year / XviD / DivX (boundary/metadata signals for contextual sources)
		if isYearToken(tok) {
			seenMetaBefore = true
			continue
		}
		if eqFoldASCII(tok, "xvid") || eqFoldASCII(tok, "divx") {
			seenMetaBefore = true
			hasReleaseBoundary = true
			continue
		}
	}

	// Group: leading anime [Group] takes precedence over trailing scene -GROUP.
	if g := leadingBracketGroup(s); g != "" {
		t.Group = g
	} else if g, _ := trailingSceneGroup(s, hasReleaseBoundary); g != "" {
		t.Group = g
	}

	return t
}
