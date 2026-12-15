package tui

import (
	"strings"
)

// maxContentWidth caps the centered column so wide terminals get real margins
// (the opencode look) instead of edge-to-edge text.
const maxContentWidth = 118

func (a *App) termWidth() int {
	if a.width <= 0 {
		return 100
	}
	return a.width
}

func (a *App) termHeight() int {
	if a.height <= 0 {
		return 30
	}
	return a.height
}

// contentWidth is the width of the centered column.
func (a *App) contentWidth() int {
	tw := a.termWidth()
	w := tw - 8
	// Below 48 columns, margins cost more than they help. Never claim a content
	// width wider than the terminal: doing so makes the terminal wrap lines behind
	// Bubble Tea's back and breaks the row accounting for every screen.
	if tw < 48 {
		w = tw
	}
	if w > maxContentWidth {
		w = maxContentWidth
	}
	if w < 1 {
		w = 1
	}
	return w
}

// bodyHeight reserves navigation and footer rows. Home only has a footer.
func (a *App) bodyHeight() int {
	h := a.termHeight() - 4
	if a.screen == screenSearch {
		h += 2 // home already has its own wordmark; no duplicate header
	}
	if h < 1 {
		h = 1
	}
	return h
}

// center left-pads every line so the fixed-width column sits centered.
func (a *App) center(block string) string {
	pad := (a.termWidth() - a.contentWidth()) / 2
	if pad <= 0 {
		return block
	}
	prefix := repeatSpace(pad)
	lineCount := strings.Count(block, "\n") + 1
	var b strings.Builder
	b.Grow(len(block) + lineCount*pad)
	start := 0
	for {
		idx := strings.IndexByte(block[start:], '\n')
		b.WriteString(prefix)
		if idx < 0 {
			b.WriteString(block[start:])
			break
		}
		b.WriteString(block[start : start+idx+1])
		start += idx + 1
	}
	return b.String()
}

func rule(w int) string {
	if w < 1 {
		return ""
	}
	return styleRule.Render(repeatRule(w))
}

// padRight pads s (which may contain ANSI) with spaces to visible width w.
func padRight(s string, w int) string {
	if gap := w - fastWidth(s); gap > 0 {
		return s + repeatSpace(gap)
	}
	return s
}

// padLeft right-aligns s (which may contain ANSI) within visible width w.
func padLeft(s string, w int) string {
	if gap := w - fastWidth(s); gap > 0 {
		return repeatSpace(gap) + s
	}
	return s
}

// padLines forces s to exactly n lines (truncating or padding with blanks).
func padLines(s string, n int) string {
	if n <= 0 {
		return ""
	}
	newlines := strings.Count(s, "\n")
	lines := newlines + 1
	if lines == n {
		return s
	}
	if lines < n {
		var b strings.Builder
		b.Grow(len(s) + (n - lines))
		b.WriteString(s)
		for i := lines; i < n; i++ {
			b.WriteByte('\n')
		}
		return b.String()
	}
	// Truncate to first n lines without splitting into a slice.
	pos := 0
	for seen := 0; seen < n; seen++ {
		idx := strings.IndexByte(s[pos:], '\n')
		if idx < 0 {
			return s
		}
		if seen == n-1 {
			return s[:pos+idx]
		}
		pos += idx + 1
	}
	return s
}

// fitBlockWidth truncates every rendered line to the available display cells.
// It is the final guard for long provider errors, user queries, paths and custom
// feed names that individual screens cannot reasonably predict.
func fitBlockWidth(s string, w int) string {
	// Fast check: if every line already fits, avoid allocating a rebuilt string.
	allFit := true
	for start := 0; ; {
		idx := strings.IndexByte(s[start:], '\n')
		var line string
		if idx < 0 {
			line = s[start:]
		} else {
			line = s[start : start+idx]
		}
		if fastWidth(line) > w {
			allFit = false
			break
		}
		if idx < 0 {
			break
		}
		start += idx + 1
	}
	if allFit {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for start := 0; ; {
		idx := strings.IndexByte(s[start:], '\n')
		if idx < 0 {
			b.WriteString(truncate(s[start:], w))
			break
		}
		b.WriteString(truncate(s[start:start+idx], w))
		b.WriteByte('\n')
		start += idx + 1
	}
	return b.String()
}

// headerBar shows search context and live transfers without a shortcut toolbar.
func (a *App) headerBar(context string) string {
	w := a.contentWidth()
	left := styleDim.Render(context)
	right := a.activityChip()
	if right == "" || w < 10 {
		return fitPadRight(left, w) + "\n" + rule(w)
	}
	// Bound activity on cramped screens, keeping the current context visible.
	right = truncate(right, max(1, w-7))
	rw := fastWidth(right)
	left = truncate(left, max(1, w-rw-2))
	lw := fastWidth(left)
	gap := max(2, w-lw-rw)
	return left + repeatSpace(gap) + right + "\n" + rule(w)
}

// footerLine renders one status row: help text (an error, when present, takes
// over) padded to width, with an optional right-aligned tail.
func (a *App) footerLine(width int, help, right string) string {
	if width < 1 {
		return ""
	}
	line := help
	if a.errText != "" {
		line = styleErr.Render(a.errText)
		// The actionable failure is more important than a proxy/status tail and
		// gets the whole line while it is present.
		right = ""
	}
	if right == "" {
		return fitPadRight(line, width)
	}
	right = truncate(right, max(1, width/2))
	rw := fastWidth(right)
	line = truncate(line, max(0, width-rw-1))
	lw := fastWidth(line)
	gap := max(1, width-lw-rw)
	return truncate(line+repeatSpace(gap)+right, width)
}

// footerBar is a rule plus a help/status line (errors take over when present).
func (a *App) footerBar(help string) string {
	w := a.contentWidth()
	return rule(w) + "\n" + a.footerLine(w, help, a.footerTail())
}

func (a *App) footerTail() string {
	tail := a.proxyStatusTail()
	if a.screen == screenSearch {
		if activity := a.activityChip(); activity != "" {
			if tail != "" {
				tail += " · "
			}
			tail += activity
		}
	}
	return tail
}

// chrome composes a full screen: centered column, header on top, body filling
// the middle, footer pinned to the bottom. Any pending toast is spliced into
// the body's bottom-right corner here, so every screen confirms actions the
// same way instead of each view remembering to do it.
func (a *App) chrome(context, body, help string) string {
	body = fitBlockWidth(body, a.contentWidth())
	body = padLines(body, a.bodyHeight())
	if a.toast.text != "" {
		body = overlayBottomRight(body, toastBox(a.toast), a.contentWidth())
		body = fitBlockWidth(body, a.contentWidth())
	}
	col := body + "\n" + a.footerBar(help)
	if a.screen != screenSearch {
		col = a.headerBar(context) + "\n" + col
	}
	return a.center(col)
}

// flexW returns the width left for a flexible column after the fixed columns
// (and separators) are taken out, floored so narrow terminals never produce
// unusable columns.
func flexW(total, floor int, fixed ...int) int {
	w := total
	for _, f := range fixed {
		w -= f
	}
	return max(floor, w)
}

// Per-view column layouts: the fixed widths are named once so header and row
// rendering can't drift apart, with one flexible column absorbing the rest.

// resultsLayout: gutter dot title · size · S · L · res · provider.
type resultsLayout struct {
	titleW, sizeW, seedW, leechW, resW int
}

func newResultsLayout(width int) resultsLayout {
	l := resultsLayout{sizeW: 11, seedW: 5, leechW: 5, resW: 5}
	l.titleW = flexW(width, 20, 40)
	return l
}

// previewLayout: gutter checkbox icon name · risk · bar · size.
type previewLayout struct {
	nameW, barW, sizeW int
}

func newPreviewLayout(width int) previewLayout {
	l := previewLayout{barW: 8, sizeW: 10}
	l.nameW = flexW(width, 16, 3+2+2+2+l.barW+1+l.sizeW)
	return l
}

// graphLayout is one shared column grid for every graph row: an arrow/guide,
// a flexing title (badges like the gold "best" trail inside it), then fixed
// decision columns. Headers, expanded leaves, and single-source rows all
// render through cols() so their columns line up.
//
//	 arrow  title…                        src  provider  seeds  meter  size
//	▾ interstellar 2014 · 1080p  best     ×4   [yts]     S208   ▮▮▮▯▯  2.1 GiB
type graphLayout struct {
	titleW, srcW, provW, seedW, meterW, sizeW int
}

func newGraphLayout(width int) graphLayout {
	// provW holds a bracketed tag [tpb-movies] (10 + 2 brackets) plus room for
	// the "+N" merge suffix when other indexes carried the same infohash.
	l := graphLayout{srcW: 3, provW: 14, seedW: 6, sizeW: 9}
	l.meterW = graphBarCells(width) // 5, or 0 on narrow terminals
	// Each row is drawn after renderWindow's 1-col selection gutter, so reserve
	// it here: gutter ' ' arrow ' ' title ' ' cols; cols joins cells with spaces.
	fixed := 1 + 1 + 1 + 1 + l.srcW + 1 + l.provW + 1 + l.seedW + 1 + l.sizeW
	if l.meterW > 0 {
		fixed += l.meterW + 1
	}
	l.titleW = flexW(width, 20, fixed)
	return l
}

// cols pads the fixed decision columns into one aligned block. Empty strings
// render as blank cells so headers and flat rows still line up with the
// expanded leaves that fill every column.
func (l graphLayout) cols(src, prov, seed, meter, size string) string {
	var b strings.Builder
	b.Grow(l.srcW + l.provW + l.seedW + l.meterW + l.sizeW + 32)
	b.WriteString(padRight(src, l.srcW))
	b.WriteByte(' ')
	b.WriteString(padRight(prov, l.provW))
	b.WriteByte(' ')
	b.WriteString(padRight(seed, l.seedW))
	if l.meterW > 0 {
		b.WriteByte(' ')
		b.WriteString(padRight(meter, l.meterW))
	}
	b.WriteByte(' ')
	b.WriteString(padLeft(size, l.sizeW))
	return b.String()
}

// isosLayout: gutter tag name · edition · blurb.
type isosLayout struct {
	nameW, edW, blurbW int
}

func newISOsLayout(width int) isosLayout {
	l := isosLayout{nameW: 15, edW: 26}
	l.blurbW = flexW(width, 10, 1+2+l.nameW+l.edW)
	return l
}

// hint renders one "key label" pair; hints joins several.
func hint(key, label string) string {
	return styleKey.Render(key) + " " + styleKeyLb.Render(label)
}

func hints(parts ...string) string {
	return strings.Join(parts, styleFaint.Render("   "))
}
