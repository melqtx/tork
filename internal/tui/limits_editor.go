package tui

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

func formatLimitInput(bps int64) string {
	if bps <= 0 {
		return "0"
	}
	switch {
	case bps >= 1<<30 && bps%(1<<30) == 0:
		return fmt.Sprintf("%dGB", bps/(1<<30))
	case bps >= 1<<20:
		return fmt.Sprintf("%.1fMB", float64(bps)/(1<<20))
	case bps >= 1<<10:
		return fmt.Sprintf("%.0fKB", float64(bps)/(1<<10))
	default:
		return fmt.Sprintf("%dB", bps)
	}
}

func parseLimitInput(raw string) (int64, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || s == "0" || s == "unlimited" || s == "off" || s == "none" {
		return 0, nil
	}
	s = strings.TrimSpace(strings.TrimSuffix(s, "/s"))
	mult := float64(1)
	switch {
	case strings.HasSuffix(s, "gib"):
		mult = 1 << 30
		s = strings.TrimSuffix(s, "gib")
	case strings.HasSuffix(s, "gb"):
		mult = 1 << 30
		s = strings.TrimSuffix(s, "gb")
	case strings.HasSuffix(s, "g"):
		mult = 1 << 30
		s = strings.TrimSuffix(s, "g")
	case strings.HasSuffix(s, "mib"):
		mult = 1 << 20
		s = strings.TrimSuffix(s, "mib")
	case strings.HasSuffix(s, "mb"):
		mult = 1 << 20
		s = strings.TrimSuffix(s, "mb")
	case strings.HasSuffix(s, "m"):
		mult = 1 << 20
		s = strings.TrimSuffix(s, "m")
	case strings.HasSuffix(s, "kib"):
		mult = 1 << 10
		s = strings.TrimSuffix(s, "kib")
	case strings.HasSuffix(s, "kb"):
		mult = 1 << 10
		s = strings.TrimSuffix(s, "kb")
	case strings.HasSuffix(s, "k"):
		mult = 1 << 10
		s = strings.TrimSuffix(s, "k")
	case strings.HasSuffix(s, "b"):
		s = strings.TrimSuffix(s, "b")
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 {
		return 0, fmt.Errorf("invalid speed limit %q (try 10MB / 2MB or 0)", raw)
	}
	val := n * mult
	if val > float64(math.MaxInt64/2) {
		return 0, fmt.Errorf("speed limit %q is too large", raw)
	}
	return int64(val), nil
}

// splitLimitPair splits "down / up" without breaking "/s" rate suffixes like
// "10MB/s" or "10MB/s / 2MB/s".
func splitLimitPair(raw string) []string {
	// Normalize "/s" rate markers temporarily so only the pair separator "/" remains.
	s := strings.TrimSpace(raw)
	low := strings.ToLower(s)
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if i+2 <= len(s) && low[i:i+2] == "/s" && (i+2 == len(s) || low[i+2] == ' ' || low[i+2] == '\t' || low[i+2] == '/') {
			i += 2
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return strings.Split(b.String(), "/")
}

func (a *App) applyLimitsPrompt(raw string) tea.Cmd {
	if a.eng == nil {
		return a.showError("torrent engine is not ready")
	}
	parts := splitLimitPair(raw)
	if len(parts) > 2 {
		return a.showError("use `down / up` (e.g. 10MB / 2MB or 0 / 0)")
	}
	dl, err := parseLimitInput(parts[0])
	if err != nil {
		return a.showError(err.Error())
	}
	_, curUL := a.eng.Limits()
	ul := curUL
	if len(parts) == 2 {
		ul, err = parseLimitInput(parts[1])
		if err != nil {
			return a.showError(err.Error())
		}
	}
	a.eng.SetLimits(dl, ul)
	msg := fmt.Sprintf("limits: ↓%s · ↑%s", formatLimitToast(dl), formatLimitToast(ul))
	return a.showToast(msg, toastOK, toastLong)
}

func formatLimitToast(bps int64) string {
	if bps <= 0 {
		return "unlimited"
	}
	return humanBytes(bps) + "/s"
}

// openLiveFileEditor opens the preview file tree for an already-running torrent
// so the user can toggle files on/off without restarting the transfer.
func (a *App) openLiveFileEditor(it downloadItem) tea.Cmd {
	if a.eng == nil || !it.Live {
		return a.showError("file editing requires an active torrent")
	}
	files, ready := a.eng.Files(it.Hash)
	if !ready || len(files) == 0 {
		return a.showError("waiting for torrent metadata before editing files")
	}
	pm := newPreviewModel(it.Hash, it.Magnet, it.Name, screenDownloads, false)
	pm.editing = true
	pm.ready = true
	pm.files = files
	pm.saveDir = it.DownloadDir
	pm.category = it.Category
	pm.categorySource = it.CategorySource
	for _, idx := range a.eng.ExcludedFiles(it.Hash) {
		pm.excluded[idx] = true
	}
	pm.tree = buildFileTree(files)
	pm.tree.flatten(&pm.rows)
	pm.rebuildStats()
	a.preview = pm
	a.screen = screenPreview
	return nil
}
