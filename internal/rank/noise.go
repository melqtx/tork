package rank

import (
	"strings"

	"github.com/melqtx/tork/internal/provider"
)

// NoiseReasons explains why a release is likely irrelevant to the search that
// produced it: dead swarm, cam-quality, off-topic upload, or a language-variant
// release the query never asked for. query is the search terms, so a search for
// a language (e.g. "oppenheimer hindi") does not dim every release in that
// language.
func NoiseReasons(query, title string, t Tags, seeders int, known ...bool) []string {
	var reasons []string
	if seeders <= 0 && (len(known) == 0 || known[0]) {
		reasons = append(reasons, "zero seed")
	}
	if t.Source == SrcCam {
		reasons = append(reasons, "cam")
	}

	var tokBuf [64]rawToken
	toks := scanTokens(title, tokBuf[:0])
	if len(toks) == 0 {
		return reasons
	}

	var isSoundtrack, isRealStory bool
	var langHits [8]string
	langCount := 0

	for i := 0; i < len(toks); i++ {
		tok := title[toks[i].start:toks[i].end]
		c0 := lowerASCII(tok[0])
		switch c0 {
		case 's':
			if !isSoundtrack && eqFoldASCII(tok, "soundtrack") {
				isSoundtrack = true
			}
		case 'o':
			if !isSoundtrack && eqFoldASCII(tok, "ost") {
				isSoundtrack = true
			} else if !isSoundtrack && eqFoldASCII(tok, "original") && i+1 < len(toks) &&
				eqFoldASCII(title[toks[i+1].start:toks[i+1].end], "score") {
				isSoundtrack = true
			}
		case 'r':
			if !isRealStory && eqFoldASCII(tok, "real") && i+1 < len(toks) &&
				eqFoldASCII(title[toks[i+1].start:toks[i+1].end], "story") {
				isRealStory = true
			}
		case 't':
			if !isRealStory && eqFoldASCII(tok, "true") && i+1 < len(toks) &&
				eqFoldASCII(title[toks[i+1].start:toks[i+1].end], "story") {
				isRealStory = true
			}
		case 'm':
			if !isRealStory && eqFoldASCII(tok, "making") && i+1 < len(toks) &&
				eqFoldASCII(title[toks[i+1].start:toks[i+1].end], "of") {
				isRealStory = true
			}
		case 'b':
			if !isRealStory && eqFoldASCII(tok, "behind") && i+2 < len(toks) &&
				eqFoldASCII(title[toks[i+1].start:toks[i+1].end], "the") &&
				eqFoldASCII(title[toks[i+2].start:toks[i+2].end], "scenes") {
				isRealStory = true
			}
		case 'd':
			if eqFoldASCII(tok, "dubbed") && langCount < len(langHits) {
				langHits[langCount] = "dubbed"
				langCount++
			}
		case 'h':
			if eqFoldASCII(tok, "hindi") && langCount < len(langHits) {
				langHits[langCount] = "hindi"
				langCount++
			}
		case 'v':
			if eqFoldASCII(tok, "vostfr") && langCount < len(langHits) {
				langHits[langCount] = "vostfr"
				langCount++
			}
		case 'l':
			if eqFoldASCII(tok, "latino") && langCount < len(langHits) {
				langHits[langCount] = "latino"
				langCount++
			}
		case 'c':
			if eqFoldASCII(tok, "castellano") && langCount < len(langHits) {
				langHits[langCount] = "castellano"
				langCount++
			}
		case 'i':
			if eqFoldASCII(tok, "ita") && langCount < len(langHits) {
				langHits[langCount] = "ita"
				langCount++
			}
		}
	}

	if isSoundtrack && !containsFoldASCII(query, "soundtrack") && !containsFoldASCII(query, "ost") && !containsFoldASCII(query, "score") {
		reasons = append(reasons, "soundtrack")
	}
	if isRealStory && !containsFoldASCII(query, "real story") && !containsFoldASCII(query, "true story") &&
		!containsFoldASCII(query, "making of") && !containsFoldASCII(query, "behind the scenes") {
		reasons = append(reasons, "real story")
	}
	if langCount > 0 {
		requested := false
		for i := 0; i < langCount; i++ {
			if containsFoldASCII(query, langHits[i]) {
				requested = true
				break
			}
		}
		if !requested {
			reasons = append(reasons, "language variant")
		}
	}
	return reasons
}

// Noisy is the compact predicate kept for callers that only need dimming.
func Noisy(query, title string, t Tags, seeders int, known ...bool) bool {
	return len(NoiseReasons(query, title, t, seeders, known...)) > 0
}

// SuspiciousReasons flags likely fake, malware, spam, or undesirable trap
// releases (executable payloads on media, password traps, impossible
// size-for-resolution, 3D/HSBS, hardcoded subs, screeners).
func SuspiciousReasons(r provider.Result, t Tags) []string {
	var reasons []string
	title := strings.TrimSpace(r.Title)
	if title == "" {
		return nil
	}

	// 1. Malware / executable traps
	malwareTrap := isMalwareTrap(title, r.Category, t)
	if malwareTrap {
		reasons = append(reasons, "malware trap")
	}

	var tokBuf [64]rawToken
	toks := scanTokens(title, tokBuf[:0])

	var hasPassword, hasPassContext, hasCodec, hasCodecTrap bool
	var has3D, hasHC, hasScreener bool

	for i := 0; i < len(toks); i++ {
		tok := title[toks[i].start:toks[i].end]
		c0 := lowerASCII(tok[0])
		switch c0 {
		case 'p':
			if eqFoldASCII(tok, "password") || eqFoldASCII(tok, "passwd") {
				hasPassword = true
			} else if eqFoldASCII(tok, "protected") {
				hasPassContext = true
			}
		case 'r':
			if eqFoldASCII(tok, "rar") || eqFoldASCII(tok, "readme") {
				hasPassContext = true
			} else if eqFoldASCII(tok, "r5") {
				hasScreener = true
			} else if eqFoldASCII(tok, "required") {
				hasCodecTrap = true
			}
		case 'z':
			if eqFoldASCII(tok, "zip") {
				hasPassContext = true
			}
		case 't':
			if eqFoldASCII(tok, "txt") {
				hasPassContext = true
			} else if eqFoldASCII(tok, "telesync") {
				hasScreener = true
			}
		case 'a':
			if eqFoldASCII(tok, "archive") {
				hasPassContext = true
			} else if eqFoldASCII(tok, "anaglyph") {
				has3D = true
			}
		case 'c':
			if eqFoldASCII(tok, "codec") {
				hasCodec = true
			}
		case 'd':
			if eqFoldASCII(tok, "download") {
				hasCodecTrap = true
			} else if eqFoldASCII(tok, "dvdscr") {
				hasScreener = true
			}
		case 'i':
			if eqFoldASCII(tok, "install") {
				hasCodecTrap = true
			}
		case '3':
			if eqFoldASCII(tok, "3d") {
				has3D = true
			}
		case 'h':
			if eqFoldASCII(tok, "hsbs") || eqFoldASCII(tok, "hou") {
				has3D = true
			} else if eqFoldASCII(tok, "half") && i+1 < len(toks) {
				next := title[toks[i+1].start:toks[i+1].end]
				if eqFoldASCII(next, "sbs") || eqFoldASCII(next, "ou") {
					has3D = true
				}
			} else if eqFoldASCII(tok, "hc") || eqFoldASCII(tok, "hardsub") || eqFoldASCII(tok, "hardsubs") || eqFoldASCII(tok, "hardcoded") {
				hasHC = true
			} else if eqFoldASCII(tok, "hdts") {
				hasScreener = true
			}
		case 's':
			if eqFoldASCII(tok, "sbs") {
				has3D = true
			} else if eqFoldASCII(tok, "screener") {
				hasScreener = true
			} else if eqFoldASCII(tok, "scr") {
				// Don't double-report a trailing ".scr" malware extension as a screener.
				if !(malwareTrap && i == len(toks)-1 && toks[i].sep == '.') {
					hasScreener = true
				}
			}
		case 'k':
			if eqFoldASCII(tok, "korsub") || eqFoldASCII(tok, "korsubs") {
				hasHC = true
			}
		case 'b':
			if eqFoldASCII(tok, "bdscr") {
				hasScreener = true
			}
		case 'w':
			if eqFoldASCII(tok, "webscr") {
				hasScreener = true
			}
		}
	}

	// 2. Password / codec spam traps
	if (hasPassword && hasPassContext) || (hasCodec && hasCodecTrap) {
		reasons = append(reasons, "password trap")
	}

	// 3. Impossible size-for-resolution
	const (
		minHDMovieBytes = 200 << 20 // 200 MiB for 1080p/2160p movie
		minAnyHDBytes   = 10 << 20  // 10 MiB absolute floor for any 720p+ video
	)
	if r.SizeBytes > 0 {
		switch {
		case (t.Resolution == Res1080 || t.Resolution == Res2160) && t.Episode == 0 && !isAnimeCategory(r.Category) && r.SizeBytes < minHDMovieBytes:
			reasons = append(reasons, "suspiciously small for resolution")
		case (t.Resolution == Res720 || t.Resolution == Res1080 || t.Resolution == Res2160) && r.SizeBytes < minAnyHDBytes:
			reasons = append(reasons, "suspiciously small for resolution")
		}
	}

	// 4. 3D / HSBS
	if has3D {
		reasons = append(reasons, "3d")
	}

	// 5. Hardcoded subs
	if hasHC {
		reasons = append(reasons, "hardcoded subs")
	}

	// 6. Screeners
	if hasScreener {
		reasons = append(reasons, "screener")
	}

	return reasons
}

// IsHardFake reports whether SuspiciousReasons contains an obvious malware,
// password-trap, or impossible-size fake release.
func IsHardFake(reasons []string) bool {
	for _, r := range reasons {
		switch r {
		case "malware trap", "password trap", "suspiciously small for resolution":
			return true
		}
	}
	return false
}

func isMalwareTrap(title, category string, t Tags) bool {
	dot := strings.LastIndexByte(title, '.')
	if dot <= 0 || dot >= len(title)-1 {
		return false
	}
	ext := title[dot+1:]
	if len(ext) < 2 || len(ext) > 4 {
		return false
	}
	// Always suspicious on any torrent listing.
	if eqFoldASCII(ext, "lnk") || eqFoldASCII(ext, "scr") || eqFoldASCII(ext, "hta") ||
		eqFoldASCII(ext, "vbs") || eqFoldASCII(ext, "bat") || eqFoldASCII(ext, "cmd") ||
		eqFoldASCII(ext, "ps1") || eqFoldASCII(ext, "pif") {
		return true
	}
	// .exe / .msi on media-looking releases or double-extension traps like .mp4.exe.
	if eqFoldASCII(ext, "exe") || eqFoldASCII(ext, "msi") {
		if t.Resolution != ResUnknown || t.Source != SrcUnknown || t.Season > 0 || t.Episode > 0 || isMediaCategory(category) {
			return true
		}
		// Double extension like "Movie.mkv.exe" or "Video.mp4.exe"
		before := title[:dot]
		if dot2 := strings.LastIndexByte(before, '.'); dot2 > 0 && dot2 < len(before)-1 {
			ext2 := before[dot2+1:]
			if eqFoldASCII(ext2, "mkv") || eqFoldASCII(ext2, "mp4") || eqFoldASCII(ext2, "avi") ||
				eqFoldASCII(ext2, "mov") || eqFoldASCII(ext2, "wmv") || eqFoldASCII(ext2, "flv") ||
				eqFoldASCII(ext2, "m4v") || eqFoldASCII(ext2, "zip") || eqFoldASCII(ext2, "rar") {
				return true
			}
		}
	}
	return false
}

func isMediaCategory(cat string) bool {
	if cat == "" {
		return false
	}
	return containsFoldASCII(cat, "movie") || containsFoldASCII(cat, "tv") ||
		containsFoldASCII(cat, "video") || containsFoldASCII(cat, "anime") ||
		containsFoldASCII(cat, "film") || containsFoldASCII(cat, "series")
}

func isAnimeCategory(cat string) bool {
	return cat != "" && containsFoldASCII(cat, "anime")
}

// containsFoldASCII reports whether s contains lowerSub (which must already be
// lowercase ASCII) case-insensitively without allocating.
func containsFoldASCII(s, lowerSub string) bool {
	n := len(lowerSub)
	if n == 0 {
		return true
	}
	if len(s) < n {
		return false
	}
	first := lowerSub[0]
	limit := len(s) - n
	for i := 0; i <= limit; i++ {
		if lowerASCII(s[i]) != first {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			if lowerASCII(s[i+j]) != lowerSub[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}
