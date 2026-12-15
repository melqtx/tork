package tui

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// Keep spelling, year and episode markers; only trim recognized release
// metadata. The untouched provider title remains in the detail panel.
var releaseTech = regexp.MustCompile(`(?i)\b(?:2160p|1080[pi]|720p|576p|480p|web[ .-]?dl|webrip|blu[ .-]?ray|bdrip|brrip|hdtv|remux|x26[45]|h[ .]?26[45]|hevc|av1)\b`)
var releaseExtension = regexp.MustCompile(`(?i)\.(mkv|mp4|avi|torrent)$`)

func readableReleaseTitle(raw string) string {
	runes := []rune(releaseExtension.ReplaceAllString(raw, ""))
	for i, c := range runes {
		if c == '_' || c == '.' && !(i > 0 && i+1 < len(runes) && unicode.IsDigit(runes[i-1]) && unicode.IsDigit(runes[i+1])) {
			runes[i] = ' '
		}
	}
	title := string(runes)
	if loc := releaseTech.FindStringIndex(title); loc != nil && strings.TrimSpace(title[:loc[0]]) != "" {
		title = title[:loc[0]]
	}
	title = strings.TrimRight(strings.TrimSpace(title), " .-([")
	title = strings.Join(strings.Fields(title), " ")
	if title == "" {
		return raw
	}
	return title
}
func releaseQuality(row scoredRow) string {
	var b strings.Builder
	add := func(s string) {
		if s == "" {
			return
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(s)
	}
	add(row.tags.Resolution.String())
	add(row.tags.Source.String())
	add(row.tags.Codec)
	if row.tags.DV {
		add("DV")
	} else if row.tags.HDR {
		add("HDR")
	}
	if b.Len() == 0 {
		if row.res.Category != "" {
			return row.res.Category
		}
		return sourceTag(row.res, true)
	}
	return b.String()
}

func rowReadableTitle(row scoredRow) string {
	if row.computed {
		return row.readableTitle
	}
	return readableReleaseTitle(row.res.Title)
}

func renderReleaseRow(row scoredRow, width int) string {
	return renderReleaseRowWith(newReleaseLayout(width), row, false)
}

func renderReleaseRowWith(l releaseLayout, row scoredRow, plain bool) string {
	size := "size ?"
	if row.res.SizeBytes > 0 {
		size = humanBytes(row.res.SizeBytes)
	}
	var availability string
	if !row.res.KnownSeeders() {
		availability = "seeds ?"
	} else if row.res.Seeders <= 0 {
		availability = "no seeds"
	} else {
		availability = strconv.Itoa(row.res.Seeders) + " seeds"
	}
	quality := releaseQuality(row)
	if quality == "source unknown" {
		quality = "—"
	}
	return l.renderStyled(rowReadableTitle(row), quality, size, availability, false, plain)
}

func reportedCount(n int, known bool) string {
	if !known {
		return "?"
	}
	if n < 0 {
		return "0"
	}
	return strconv.Itoa(n)
}

// The header and every release use the same grid. Drop optional columns on
// small terminals instead of letting a large swarm count move the title.
type releaseLayout struct{ title, quality, size, seeds int }

func newReleaseLayout(width int) releaseLayout {
	l := releaseLayout{title: width}
	if width >= 20 {
		l.size = 9
		l.title -= l.size + 2
	}
	if width >= 44 {
		l.seeds = 12
		l.title -= l.seeds + 2
	}
	if width >= 76 {
		l.quality = 24
		l.title -= l.quality + 2
	}
	return l
}

func (l releaseLayout) render(title, quality, size, seeds string, header bool) string {
	return l.renderStyled(title, quality, size, seeds, header, false)
}

func (l releaseLayout) renderStyled(title, quality, size, seeds string, header, plain bool) string {
	col0 := fitPadRight(title, l.title)
	var rest strings.Builder
	addRest := func(cell string) {
		if rest.Len() > 0 {
			rest.WriteString("  ")
		}
		rest.WriteString(cell)
	}
	if l.quality > 0 {
		addRest(fitPadRight(quality, l.quality))
	}
	if l.size > 0 {
		addRest(fitPadLeft(size, l.size))
	}
	if l.seeds > 0 {
		addRest(fitPadLeft(seeds, l.seeds))
	}
	if header {
		if rest.Len() == 0 {
			return styleFaint.Render(col0)
		}
		return styleFaint.Render(col0 + "  " + rest.String())
	}
	if plain {
		if rest.Len() == 0 {
			return col0
		}
		return col0 + "  " + rest.String()
	}
	// Keep titles bright while the supporting columns recede.
	line := styleFg.Render(col0)
	if rest.Len() > 0 {
		line += "  " + styleDim.Render(rest.String())
	}
	return line
}

func releaseHeader(width int) string {
	return newReleaseLayout(width).render("Release", "Details", "Size", "Availability", true)
}
