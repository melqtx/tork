// Package autopilot turns a natural-language intent into a set of best-choice
// downloads: parse the request, search, rank, pick, dedupe, queue.
package autopilot

import (
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/melqtx/tork/internal/rank"
)

// Intent is the heuristic interpretation of an autopilot request.
type Intent struct {
	Query        string          // cleaned search terms
	WantRes      rank.Resolution // preferred resolution, ResUnknown if unspecified
	WantSource   rank.Source     // preferred source (BluRay, WEB-DL, REMUX, ...), SrcUnknown if unspecified
	WantCodec    string          // preferred codec ("x265", "x264", "av1"), "" if unspecified
	Year         string          // requested release year ("2024"), "" if unspecified
	AllSeasons   bool            // "all seasons" / "complete" / "every season"
	Season       int             // specific season, 0 if none
	Episode      int             // specific episode, 0 if none
	Plural       bool            // user requested multiple items (seasons, collection, trilogy, pack)
	MinSeeders   int             // from config
	Max          int             // cap on downloads, from config
	MaxSizeBytes int64           // 0 means unlimited
	Categories   []string        // optional case-insensitive category allowlist
}

var (
	reSizeLimit    = regexp.MustCompile(`(?i)^\s*(\d+(?:\.\d+)?)\s*(tb|tib|gb|gib|mb|mib)\s*$`)
	reComplete     = regexp.MustCompile(`(?i)\b(complete[ ._]series|complete|collection|batch)\b`)
	rePluralHint   = regexp.MustCompile(`(?i)\b(trilogy|quadrilogy|anthology|saga|movies|films|episodes|seasons|pack|packs)\b`)
	rePluralSeason = regexp.MustCompile(`(?i)\b(seasons|every[ ._]seasons?|all[ ._]seasons?)\b`) // plural implies "all"
	reSeasonNum    = regexp.MustCompile(`(?i)\bseasons?[ ._]*(\d{1,2})\b`)
	reSeasonAny    = regexp.MustCompile(`(?i)\bseasons?([ ._]*\d{1,2})?\b`)
	reEpisodeNum   = regexp.MustCompile(`(?i)\b(?:episodes?|ep\.?)[ ._]*(\d{1,3})\b`)
	reSeasonEpCode = regexp.MustCompile(`(?i)\b(?:s\d{1,2}(?:\s*-\s*s?\d{1,2}|\s*e\d{1,3}(?:\s*-\s*e?\d{1,3}|(?:e\d{1,3})*))?|\d{1,2}x\d{2,3}(?:-\d{2,3})?)\b`)
	reResToken     = regexp.MustCompile(`(?i)\b(2160p|4k|uhd|1080[pi]|720[pi]|576[pi]|480[pi])\b`)
	reSourceToken  = regexp.MustCompile(`(?i)\b(remux|blu-?ray|bdrip|brrip|bdmv|web[ ._-]?dl|web-?rip|hdtv|dvdrip)\b`)
	reCodecToken   = regexp.MustCompile(`(?i)\b(x265|hevc|h[ .]?265|x264|h[ .]?264|avc|av1)\b`)
	reMaxSize      = regexp.MustCompile(`(?i)\b(?:under|max(?:imum)?|up[ ._]+to)\s*(\d+(?:\.\d+)?)\s*(tb|tib|gb|gib|mb|mib)\b`)
	reWS           = regexp.MustCompile(`\s+`)
)

// phrasalGetFollowers guards movie/show titles starting with "Get" (such as
// "Get Out", "Get Shorty", "Get Smart") from losing their leading word.
var phrasalGetFollowers = map[string]bool{
	"out": true, "up": true, "in": true, "on": true, "off": true,
	"down": true, "back": true, "over": true, "away": true,
	"smart": true, "shorty": true, "hard": true, "low": true,
	"rich": true, "him": true, "her": true, "carter": true,
	"even": true, "crazy": true, "lost": true, "real": true,
}

// ParseIntent extracts constraints and a clean query from a raw request like
// "download all breaking bad seasons 1080p".
func ParseIntent(raw string) Intent {
	in := Intent{}

	// Support structured inline operators too (e.g. res:1080p, year:2024, codec:x265).
	pq := rank.PrepareQuery(raw)
	workRaw := pq.CleanQuery
	if workRaw == "" {
		workRaw = strings.TrimSpace(raw)
	}

	tags := rank.Parse(workRaw)
	in.WantRes = firstRes(pq.Tags.Resolution, tags.Resolution)
	in.WantSource = firstSource(pq.Tags.Source, tags.Source)
	in.WantCodec = firstNonEmpty(pq.Tags.Codec, tags.Codec)
	in.Year = pq.Year
	if in.Year == "" {
		_, in.Year = rank.SplitTitle(workRaw)
	}

	if m := reMaxSize.FindStringSubmatch(workRaw); m != nil {
		in.MaxSizeBytes, _ = parseSizeParts(m[1], m[2])
	}

	// Detect season / episode constraints on a resolution-stripped copy so tokens
	// like "1080p" can't be misread as a season or episode number.
	work := reResToken.ReplaceAllString(workRaw, " ")
	if pq.Season > 0 {
		in.Season = pq.Season
	} else if tags.Season > 0 {
		in.Season = tags.Season
	} else if m := reSeasonNum.FindStringSubmatch(work); m != nil {
		in.Season = atoi(m[1])
	}
	if pq.Episode > 0 {
		in.Episode = pq.Episode
	} else if tags.Episode > 0 {
		in.Episode = tags.Episode
	} else if m := reEpisodeNum.FindStringSubmatch(work); m != nil {
		in.Episode = atoi(m[1])
	}

	if tags.SeasonEnd > 0 || tags.Complete || pq.Tags.Complete || reComplete.MatchString(work) || rePluralSeason.MatchString(work) {
		in.AllSeasons = true
		in.Season = 0 // "all" overrides a specific season
	}
	if in.AllSeasons || (in.Season > 0 && in.Episode == 0) || rePluralHint.MatchString(work) {
		in.Plural = true
	}

	// Build the search query: strip leading command prefixes ONLY (never mid-title
	// words), then strip extracted constraint tokens while keeping the year.
	q := stripLeadingCommands(workRaw, in.AllSeasons)
	q = reMaxSize.ReplaceAllString(q, " ")
	q = reResToken.ReplaceAllString(q, " ")
	q = reSourceToken.ReplaceAllString(q, " ")
	q = reCodecToken.ReplaceAllString(q, " ")
	q = reComplete.ReplaceAllString(q, " ")
	q = reSeasonEpCode.ReplaceAllString(q, " ")
	q = reEpisodeNum.ReplaceAllString(q, " ")
	q = reSeasonAny.ReplaceAllString(q, " ") // "season 3", "seasons", "season"
	// Re-check leading quantifier once constraints are gone (e.g. "all breaking bad" after stripping "seasons").
	if in.AllSeasons {
		q = stripLeadingQuantifiers(q)
	}
	q = reWS.ReplaceAllString(q, " ")
	in.Query = strings.TrimSpace(q)

	return in
}

// stripLeadingCommands strips conversational command prefixes ("please",
// "download", "grab", "fetch", "i want to", "need to", "for me", and
// non-phrasal "get") ONLY from the start (and trailing "for me"/"please"),
// preserving mid-title words like "Get Out", "Need for Speed",
// "The Last of Us", and "Full Metal Jacket".
func stripLeadingCommands(s string, allSeasons bool) string {
	words := strings.Fields(s)
	if len(words) == 0 {
		return ""
	}

	// Strip trailing polite filler: "... for me", "... please"
	for len(words) >= 2 {
		last := strings.ToLower(words[len(words)-1])
		if last == "please" {
			words = words[:len(words)-1]
			continue
		}
		if len(words) >= 3 && last == "me" && strings.ToLower(words[len(words)-2]) == "for" {
			words = words[:len(words)-2]
			continue
		}
		break
	}

	strippedVerb := false
	for len(words) > 1 {
		w0 := strings.ToLower(words[0])
		w1 := strings.ToLower(words[1])

		switch {
		case w0 == "please":
			words = words[1:]
			continue
		case w0 == "i" && (w1 == "want" || w1 == "need"):
			words = words[2:]
			if len(words) > 1 && strings.ToLower(words[0]) == "to" {
				words = words[1:]
			}
			strippedVerb = true
			continue
		case (w0 == "want" || w0 == "need") && w1 == "to":
			words = words[2:]
			strippedVerb = true
			continue
		case w0 == "download" || w0 == "downloads" || w0 == "grab" || w0 == "fetch":
			words = words[1:]
			strippedVerb = true
			// Strip optional "me" or "for me" directly following the command verb.
			if len(words) > 1 && strings.ToLower(words[0]) == "me" {
				words = words[1:]
			} else if len(words) > 2 && strings.ToLower(words[0]) == "for" && strings.ToLower(words[1]) == "me" {
				words = words[2:]
			}
			continue
		case w0 == "get":
			if w1 == "me" && len(words) > 2 {
				words = words[2:]
				strippedVerb = true
				continue
			}
			if !phrasalGetFollowers[w1] {
				words = words[1:]
				strippedVerb = true
				continue
			}
		case strippedVerb && w0 == "for" && w1 == "me" && len(words) > 2:
			words = words[2:]
			continue
		case (strippedVerb || allSeasons) && (w0 == "all" || w0 == "every" || w0 == "entire" || w0 == "whole" || w0 == "some"):
			words = words[1:]
			continue
		}
		break
	}

	return strings.Join(words, " ")
}

func stripLeadingQuantifiers(s string) string {
	words := strings.Fields(s)
	for len(words) > 1 {
		w0 := strings.ToLower(words[0])
		if w0 == "all" || w0 == "every" || w0 == "entire" || w0 == "whole" {
			words = words[1:]
			continue
		}
		break
	}
	return strings.Join(words, " ")
}

func firstRes(a, b rank.Resolution) rank.Resolution {
	if a != rank.ResUnknown {
		return a
	}
	return b
}

func firstSource(a, b rank.Source) rank.Source {
	if a != rank.SrcUnknown {
		return a
	}
	return b
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// ParseSizeLimit accepts compact command-line limits such as 750MB, 8gb, or
// 1.5TiB. Torrent sizes are conventionally binary, so both GB and GiB use a
// 1024-based multiplier here.
func ParseSizeLimit(raw string) (int64, error) {
	m := reSizeLimit.FindStringSubmatch(raw)
	if m == nil {
		return 0, strconv.ErrSyntax
	}
	return parseSizeParts(m[1], m[2])
}

func parseSizeParts(number, unit string) (int64, error) {
	n, err := strconv.ParseFloat(number, 64)
	if err != nil || n <= 0 {
		return 0, strconv.ErrSyntax
	}
	var mul float64
	switch strings.ToLower(unit) {
	case "mb", "mib":
		mul = 1 << 20
	case "gb", "gib":
		mul = 1 << 30
	case "tb", "tib":
		mul = 1 << 40
	default:
		return 0, strconv.ErrSyntax
	}
	if n > float64(math.MaxInt64)/mul {
		return 0, strconv.ErrRange
	}
	return int64(n * mul), nil
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return n
		}
		n = n*10 + int(c-'0')
	}
	return n
}
