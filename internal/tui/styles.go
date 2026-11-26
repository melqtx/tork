package tui

import (
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"

	"github.com/melqtx/tork/internal/provider"
)

// Palette - a restrained, cozy dark theme: one soft green accent, layered
// grays, and calm semantic colors. Green for the app's own voice; amber/rose
// reserved for caution/alarm so signal never blends into the accent.
var (
	colBrand  = lipgloss.AdaptiveColor{Light: "28", Dark: "114"} // soft green - the accent
	colBrand2 = lipgloss.AdaptiveColor{Light: "29", Dark: "108"} // sage green - secondary
	colFg     = lipgloss.AdaptiveColor{Light: "234", Dark: "253"}
	colText   = lipgloss.AdaptiveColor{Light: "238", Dark: "250"}
	colMuted  = lipgloss.AdaptiveColor{Light: "242", Dark: "245"}
	colFaint  = lipgloss.AdaptiveColor{Light: "240", Dark: "240"}
	colBorder = lipgloss.AdaptiveColor{Light: "244", Dark: "238"}
	colSel    = lipgloss.AdaptiveColor{Light: "151", Dark: "23"}  // sage / teal selection background
	colGreen  = lipgloss.AdaptiveColor{Light: "28", Dark: "114"}  // seeders / healthy
	colAmber  = lipgloss.AdaptiveColor{Light: "130", Dark: "179"} // caution
	colRose   = lipgloss.AdaptiveColor{Light: "124", Dark: "174"}
	colBlue   = lipgloss.AdaptiveColor{Light: "25", Dark: "111"}
	colViolet = lipgloss.AdaptiveColor{Light: "91", Dark: "176"}
)

var (
	styleBrand           = lipgloss.NewStyle().Bold(true).Foreground(colBrand)
	styleTitle           = lipgloss.NewStyle().Bold(true).Foreground(colBrand)
	styleFg              = lipgloss.NewStyle().Foreground(colFg)
	styleFgBold          = lipgloss.NewStyle().Foreground(colFg).Bold(true)
	styleDim             = lipgloss.NewStyle().Foreground(colMuted)
	styleFaint           = lipgloss.NewStyle().Foreground(colFaint)
	styleRule            = lipgloss.NewStyle().Foreground(colBorder)
	styleUnknownProvider = lipgloss.NewStyle().Foreground(colMuted)

	styleSelected = lipgloss.NewStyle().Background(colSel).Foreground(colFg).Bold(true)
	styleSelBar   = lipgloss.NewStyle().Foreground(colBrand)

	styleSeeders  = lipgloss.NewStyle().Foreground(colGreen)
	styleLeechers = lipgloss.NewStyle().Foreground(colRose)
	styleErr      = lipgloss.NewStyle().Foreground(colRose).Bold(true)
	styleOK       = lipgloss.NewStyle().Foreground(colGreen)
	styleMatch    = lipgloss.NewStyle().Foreground(colBrand).Bold(true)
	styleBest     = lipgloss.NewStyle().Foreground(colAmber).Bold(true) // best source - gold, distinct from the green
	styleStateTag = lipgloss.NewStyle().Foreground(colBlue)
	styleHelp     = lipgloss.NewStyle().Foreground(colFaint)

	styleKey   = lipgloss.NewStyle().Foreground(colBrand2)
	styleKeyLb = lipgloss.NewStyle().Foreground(colMuted)

	styleYankBox = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(colBrand).Padding(0, 2)
)

var (
	styleHealthGood = lipgloss.NewStyle().Foreground(colGreen)
	styleHealthMid  = lipgloss.NewStyle().Foreground(colAmber)
	styleHealthBad  = lipgloss.NewStyle().Foreground(colRose)
)

// healthDot returns a swarm-health indicator colored by seeder count.
func healthDot(seeders int) string {
	switch {
	case seeders >= 50:
		return styleHealthGood.Render("●")
	case seeders >= 5:
		return styleHealthMid.Render("●")
	case seeders >= 1:
		return styleHealthBad.Render("●")
	}
	return styleFaint.Render("○")
}

var providerStyles = map[string]lipgloss.Style{
	"knaben":     lipgloss.NewStyle().Foreground(colBrand),
	"yts":        lipgloss.NewStyle().Foreground(colGreen),
	"nyaa":       lipgloss.NewStyle().Foreground(colViolet),
	"tpb-movies": lipgloss.NewStyle().Foreground(colBrand2),
	"tpb-tv":     lipgloss.NewStyle().Foreground(colBrand2),
	"1337x":      lipgloss.NewStyle().Foreground(colRose),
	"eztv":       lipgloss.NewStyle().Foreground(colBlue),
}

func providerTag(name string) string {
	if s, ok := providerStyles[name]; ok {
		return s.Render(name)
	}
	return styleUnknownProvider.Render(name)
}

// providerBracket renders a provider as a small tag: [knaben].
func providerBracket(name string) string {
	return styleFaint.Render("[") + providerTag(name) + styleFaint.Render("]")
}

// sourceTag names the index a row came from, with a faint "+N" when other
// indexes listed the same infohash. The count reads as corroboration rather
// than clutter: a release three indexes agree on is rarely the risky pick, and
// its magnet is carrying all three tracker sets.
func sourceTag(res provider.Result, plain bool) string {
	tag := providerTag(res.Provider)
	if plain {
		tag = res.Provider
	}
	return tag + mergeSuffix(res, plain)
}

// sourceCol is sourceTag in the graph view's bracketed form: [knaben]+2.
func sourceCol(res provider.Result, plain bool) string {
	return providerCol(res.Provider, plain) + mergeSuffix(res, plain)
}

func mergeSuffix(res provider.Result, plain bool) string {
	if len(res.AlsoOn) == 0 {
		return ""
	}
	return colorize(plain, styleFaint, fmt.Sprintf("+%d", len(res.AlsoOn)))
}

// torkLogo is a clean, flat half-block wordmark - minimal and calm, in the
// spirit of a modern CLI rather than a heavy retro marquee.
var torkLogo = []string{
	`▀█▀ █▀█ █▀█ █▄▀`,
	` █  █▄█ █▀▄ █▀▄`,
}

// logoGradient tints the wordmark top-to-bottom: a soft wash from pale mint
// down through sage to a deep forest green, so the banner glows rather than
// shouts - minimal, but cozy.
var logoGradient = []lipgloss.TerminalColor{
	lipgloss.AdaptiveColor{Light: "22", Dark: "157"},
	lipgloss.AdaptiveColor{Light: "28", Dark: "151"},
	lipgloss.AdaptiveColor{Light: "29", Dark: "114"},
	lipgloss.AdaptiveColor{Light: "35", Dark: "108"},
	lipgloss.AdaptiveColor{Light: "64", Dark: "72"},
	lipgloss.AdaptiveColor{Light: "65", Dark: "65"},
}

type logoCacheEntry struct {
	profile termenv.Profile
	dark    bool
	out     string
}

var cachedLogo atomic.Pointer[logoCacheEntry]

// renderLogo paints torkLogo top-to-bottom, spreading the gradient evenly
// across however many rows the wordmark has. Cached per terminal color profile.
func renderLogo() string {
	profile := lipgloss.ColorProfile()
	dark := lipgloss.HasDarkBackground()
	if c := cachedLogo.Load(); c != nil && c.profile == profile && c.dark == dark {
		return c.out
	}
	n := len(torkLogo)
	lines := make([]string, n)
	for i, l := range torkLogo {
		idx := 0
		if n > 1 {
			idx = i * (len(logoGradient) - 1) / (n - 1)
		}
		lines[i] = lipgloss.NewStyle().Bold(true).Foreground(logoGradient[idx]).Render(l)
	}
	out := strings.Join(lines, "\n")
	cachedLogo.Store(&logoCacheEntry{profile: profile, dark: dark, out: out})
	return out
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func humanSpeed(bps float64) string {
	if bps <= 0 {
		return "0 B/s"
	}
	return humanBytes(int64(bps)) + "/s"
}

func fmtETA(d time.Duration) string {
	if d <= 0 {
		return "-"
	}
	d = d.Round(time.Second)
	if d > 99*time.Hour {
		return "∞"
	}
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	s := int(d.Seconds()) % 60
	if h > 0 {
		return fmt.Sprintf("%dh%02dm", h, m)
	}
	if m > 0 {
		return fmt.Sprintf("%dm%02ds", m, s)
	}
	return fmt.Sprintf("%ds", s)
}

// Pre-allocated constant buffers for zero-alloc slicing of repeated glyphs.
var (
	spacesBuf     = strings.Repeat(" ", 256)
	ruleBuf       = strings.Repeat("─", 256) // 3 UTF-8 bytes per rune
	railFillBuf   = strings.Repeat("━", 256) // 3 UTF-8 bytes per rune
	meterFillBuf  = strings.Repeat("▮", 64)  // 3 UTF-8 bytes per rune
	meterEmptyBuf = strings.Repeat("▯", 64)  // 3 UTF-8 bytes per rune
	sizeFillBuf   = strings.Repeat("▓", 64)  // 3 UTF-8 bytes per rune
	sizeEmptyBuf  = strings.Repeat("░", 64)  // 3 UTF-8 bytes per rune
)

func repeatSpace(n int) string {
	if n <= 0 {
		return ""
	}
	if n <= len(spacesBuf) {
		return spacesBuf[:n]
	}
	return strings.Repeat(" ", n)
}

func repeatRule(n int) string {
	if n <= 0 {
		return ""
	}
	if n*3 <= len(ruleBuf) {
		return ruleBuf[:n*3]
	}
	return strings.Repeat("─", n)
}

func repeatRailFill(n int) string {
	if n <= 0 {
		return ""
	}
	if n*3 <= len(railFillBuf) {
		return railFillBuf[:n*3]
	}
	return strings.Repeat("━", n)
}

func repeatMeterFill(n int) string {
	if n <= 0 {
		return ""
	}
	if n*3 <= len(meterFillBuf) {
		return meterFillBuf[:n*3]
	}
	return strings.Repeat("▮", n)
}

func repeatMeterEmpty(n int) string {
	if n <= 0 {
		return ""
	}
	if n*3 <= len(meterEmptyBuf) {
		return meterEmptyBuf[:n*3]
	}
	return strings.Repeat("▯", n)
}

func repeatSizeFill(n int) string {
	if n <= 0 {
		return ""
	}
	if n*3 <= len(sizeFillBuf) {
		return sizeFillBuf[:n*3]
	}
	return strings.Repeat("▓", n)
}

func repeatSizeEmpty(n int) string {
	if n <= 0 {
		return ""
	}
	if n*3 <= len(sizeEmptyBuf) {
		return sizeEmptyBuf[:n*3]
	}
	return strings.Repeat("░", n)
}

// asciiWidth returns (len(s), true) when every byte is printable 7-bit ASCII
// (0x20..0x7e), guaranteeing display width == len(s) with no ANSI escapes or
// multi-cell graphemes.
func asciiWidth(s string) (int, bool) {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b < 0x20 || b >= 0x7f {
			return 0, false
		}
	}
	return len(s), true
}

// fastWidth computes terminal display width using an O(n) zero-alloc ASCII fast
// path before falling back to lipgloss.Width for ANSI or non-ASCII strings.
func fastWidth(s string) int {
	if n, ok := asciiWidth(s); ok {
		return n
	}
	return lipgloss.Width(s)
}

// truncate shortens s to at most w display cells (ANSI- and wide-rune-aware),
// ending with an ellipsis when anything was cut.
func truncate(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if n, ok := asciiWidth(s); ok {
		if n <= w {
			return s
		}
		if w == 1 {
			return s[:1]
		}
		return s[:w-1] + "…"
	}
	if lipgloss.Width(s) <= w {
		return s
	}
	if w == 1 {
		return ansi.Truncate(s, 1, "")
	}
	return ansi.Truncate(s, w, "…")
}

// fitPadRight fits s into exactly w display cells (truncating with ellipsis if
// wider, right-padding with spaces if narrower) in a single width scan.
func fitPadRight(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if n, ok := asciiWidth(s); ok {
		if n == w {
			return s
		}
		if n < w {
			return s + repeatSpace(w-n)
		}
		if w == 1 {
			return s[:1]
		}
		return s[:w-1] + "…"
	}
	cw := lipgloss.Width(s)
	if cw == w {
		return s
	}
	if cw < w {
		return s + repeatSpace(w-cw)
	}
	if w == 1 {
		s = ansi.Truncate(s, 1, "")
	} else {
		s = ansi.Truncate(s, w, "…")
	}
	if gap := w - lipgloss.Width(s); gap > 0 {
		return s + repeatSpace(gap)
	}
	return s
}

// fitPadLeft fits s into exactly w display cells (truncating with ellipsis if
// wider, left-padding with spaces if narrower) in a single width scan.
func fitPadLeft(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if n, ok := asciiWidth(s); ok {
		if n == w {
			return s
		}
		if n < w {
			return repeatSpace(w-n) + s
		}
		if w == 1 {
			return s[:1]
		}
		return s[:w-1] + "…"
	}
	cw := lipgloss.Width(s)
	if cw == w {
		return s
	}
	if cw < w {
		return repeatSpace(w-cw) + s
	}
	if w == 1 {
		s = ansi.Truncate(s, 1, "")
	} else {
		s = ansi.Truncate(s, w, "…")
	}
	if gap := w - lipgloss.Width(s); gap > 0 {
		return repeatSpace(gap) + s
	}
	return s
}
