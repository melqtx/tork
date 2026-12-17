package tui

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/melqtx/tork/internal/engine"
	"github.com/melqtx/tork/internal/state"
)

// previewModel is the magnet sandbox: inspect a torrent's files and choose
// which to download before any data transfers.
type previewModel struct {
	hash             metainfo.Hash
	magnet           string
	name             string
	from             screen
	owned            bool
	editing          bool // editing files on an already-active torrent
	files            []engine.FileInfo
	filesByIndex     map[int]engine.FileInfo
	tree             *fileNode
	rows             []*fileNode
	ready            bool
	startedAt        time.Time
	excluded         map[int]bool // keyed by FileInfo.Index
	saveDir          string
	category         string
	categorySource   string
	categories       *categoryMenu
	changingCategory bool
	autoSkipped      int // extras deselected on arrival, reported in the header
	win              listWindow
	statsReady       bool
	totalSize        int64
	selectedSize     int64
	largestSize      int64
	selectedCount    int
	warningCount     int
	dirCount         int
	metaStatus       engine.MetadataStatus
	hasMetaStatus    bool
	metaCtx          context.Context
	metaCancel       context.CancelFunc
}

func newPreviewModel(h metainfo.Hash, magnet, name string, from screen, owned bool) previewModel {
	return previewModel{
		hash: h, magnet: magnet, name: previewName(magnet, name), from: from,
		owned: owned, startedAt: time.Now(), excluded: map[int]bool{},
	}
}

func (p *previewModel) stopMetaWatch() {
	if p.metaCancel != nil {
		p.metaCancel()
		p.metaCancel = nil
	}
	p.metaCtx = nil
}

// refresh polls the engine for file metadata once it arrives and caches
// discovery status so View() never acquires Engine locks.
func (p *previewModel) refresh(eng *engine.Engine) {
	if eng == nil {
		return
	}
	if p.saveDir == "" {
		if snap, ok := eng.Snapshot(p.hash); ok {
			p.saveDir = snap.DownloadDir
		}
	}
	if p.ready {
		return
	}
	if files, ok := eng.Files(p.hash); ok {
		p.files = files
		p.excluded = junkFiles(files)
		p.autoSkipped = len(p.excluded)

		if inferred := inferredNameFromFiles(files); inferred != "" && strings.HasPrefix(p.name, "magnet · ") {
			p.name = inferred
		}
		p.tree = buildPreviewTree(files, p.excluded)
		p.rebuildRows()
		p.rebuildStats()
		p.ready = true
		p.stopMetaWatch()
		return
	}
	p.metaStatus, p.hasMetaStatus = eng.MetadataDiscovery(p.hash)
}

func (p *previewModel) rebuildRows() {
	p.rows = p.rows[:0]
	if p.tree != nil {
		p.tree.flatten(&p.rows)
	}
}

func (p *previewModel) selectedBytes() int64 {
	p.ensureStats()
	return p.selectedSize
}

func (p *previewModel) ensureStats() {
	if !p.statsReady {
		p.rebuildStats()
	}
}

func (p *previewModel) rebuildStats() {
	p.filesByIndex = make(map[int]engine.FileInfo, len(p.files))
	p.totalSize = 0
	p.largestSize = 0
	p.warningCount = 0
	for _, f := range p.files {
		p.filesByIndex[f.Index] = f
		p.totalSize += f.Length
		p.largestSize = max(p.largestSize, f.Length)
		if riskFor(f.Path) != "" {
			p.warningCount++
		}
	}
	p.dirCount = countDirs(p.tree)
	p.statsReady = true
	syncTreeCounts(p.tree, p.excluded)
	p.recomputeSelection()
}

func (p *previewModel) recomputeSelection() {
	p.selectedSize = 0
	p.selectedCount = 0
	for _, f := range p.files {
		if !p.excluded[f.Index] {
			p.selectedSize += f.Length
			p.selectedCount++
		}
	}
}

func (p *previewModel) excludedSlice() []int {
	var out []int
	for idx := range p.excluded {
		out = append(out, idx)
	}
	sort.Ints(out)
	return out
}

func (a *App) updatePreview(msg tea.Msg) (tea.Model, tea.Cmd) {
	if a.preview.categories != nil && a.preview.categories.editor != nil {
		return a.updateCategoryEditor(msg)
	}
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return a, nil
	}
	p := &a.preview
	if p.changingCategory {
		return a, nil
	}
	if p.categories != nil {
		return a.updatePreviewCategories(key)
	}
	switch key.String() {
	case "c":
		return a, a.openPreviewCategories()
	case "esc":
		p.stopMetaWatch()
		if p.owned {
			a.eng.Remove(p.hash, false) // discard only metadata-only torrents we added
		}
		a.screen = p.from
		return a, nil
	}
	if !p.ready {
		// Metadata can take a while for a bare hash because a peer must supply
		// it. Enter lets the user approve the whole torrent now and watch peer
		// discovery from Downloads; waiting preserves file-by-file selection.
		if key.String() == "enter" && p.hash != (metainfo.Hash{}) {
			return a, a.startPreviewDownload()
		}
		return a, nil
	}
	rows := a.previewRows()
	switch key.String() {
	case "up", "k":
		p.win.move(-1, len(p.rows), rows)
	case "down", "j":
		p.win.move(1, len(p.rows), rows)
	case "pgup":
		p.win.move(-rows, len(p.rows), rows)
	case "pgdown":
		p.win.move(rows, len(p.rows), rows)
	case "g", "home":
		p.win.home()
	case "G", "end":
		p.win.end(len(p.rows), rows)
	case "left", "h":
		if n := p.currentNode(); n != nil && n.fileIdx < 0 {
			n.collapsed = true
			p.rebuildRows()
			p.win.clamp(len(p.rows), rows)
		}
	case "right", "l":
		if n := p.currentNode(); n != nil && n.fileIdx < 0 {
			n.collapsed = false
			p.rebuildRows()
			p.win.clamp(len(p.rows), rows)
		}
	case " ":
		if n := p.currentNode(); n != nil {
			p.toggleNode(n)
		}
	case "a": // include all
		p.excluded = map[int]bool{}
		if p.tree != nil {
			p.tree.setSubtreeIncluded(true)
		}
		p.recomputeSelection()
	case "n": // exclude all
		for _, f := range p.files {
			p.excluded[f.Index] = true
		}
		if p.tree != nil {
			p.tree.setSubtreeIncluded(false)
		}
		p.recomputeSelection()
	case "enter":
		// enter always means "get what is selected", wherever the cursor sits.
		// Folding is ←→ only: enter on a folder used to fold it, which made the
		// common case (everything already selected, cursor on the root folder)
		// need an extra hop onto a file row before the download would start.
		if p.selectedBytes() == 0 {
			return a, a.showError("select at least one file")
		}
		return a, a.startPreviewDownload()
	}
	return a, nil
}

// junkFiles picks out the extras that ride along with a release - the tracker's
// ad image, NFO and checksum files, sample clips - so the common case is one
// keypress instead of hunting down a 52 KiB advert to untick.
//
// The rules are deliberately name-driven and narrow. A cover image, a subtitle
// track, or a torrent that is genuinely a pile of images must never be caught,
// so nothing is skipped on size alone, nothing over a twentieth of the torrent
// is skipped at all, and if every file looks like junk the whole judgement is
// abandoned. `a` re-selects everything either way.
func junkFiles(files []engine.FileInfo) map[int]bool {
	var total int64
	for _, f := range files {
		total += f.Length
	}
	skip := map[int]bool{}
	for _, f := range files {
		if isMalwareLure(f.Path) {
			skip[f.Index] = true
			continue
		}
		if total > 0 && f.Length*20 > total {
			continue // too big a share of the payload to be an extra
		}
		if isJunkPath(f.Path) {
			skip[f.Index] = true
		}
	}
	if len(skip) == len(files) {
		return map[int]bool{} // the "extras" are the whole torrent; leave it alone
	}
	return skip
}

// isMalwareLure identifies high-risk script/shortcut lures and double-extension
// executables disguised as media files (e.g. "Movie.2025.mp4.exe", "Play.lnk").
func isMalwareLure(name string) bool {
	lower := strings.ToLower(pathBase(name))
	ext := pathExt(lower)
	if alwaysLureExt[ext] {
		return true
	}
	return dangerExt[ext] && hasMediaDisguise(lower)
}

var alwaysLureExt = map[string]bool{
	".lnk": true, ".scr": true, ".pif": true, ".hta": true,
	".vbs": true, ".vbe": true, ".jse": true, ".wsf": true,
	".reg": true, ".cpl": true,
}

// junkExt are formats that only ever describe a release, never contain it.
var junkExt = map[string]bool{
	".nfo": true, ".sfv": true, ".srr": true, ".md5": true, ".url": true,
}

// adNames are the substrings tracker advert files are built from.
var adNames = []string{"rarbg", "yts.mx", "yts.am", "1337x", "torrent downloaded from", "downloaded from"}

func isJunkPath(p string) bool {
	lower := strings.ToLower(strings.ReplaceAll(p, "\\", "/"))
	base := pathBase(lower)
	if junkExt[pathExt(base)] {
		return true
	}
	for _, segment := range strings.Split(lower, "/") {
		if segment == "sample" || segment == "samples" || segment == "screens" || segment == "proof" {
			return true
		}
	}
	if strings.HasPrefix(base, "sample") || strings.Contains(base, "-sample.") {
		return true
	}
	if strings.HasPrefix(base, "www.") {
		return true
	}
	for _, ad := range adNames {
		if strings.Contains(base, ad) {
			return true
		}
	}
	return false
}

func (p *previewModel) toggleNode(n *fileNode) {
	defer p.recomputeSelection()
	if n.fileIdx >= 0 {
		if p.excluded[n.fileIdx] {
			delete(p.excluded, n.fileIdx)
			if n.countsValid {
				n.adjustIncludedUp(1)
			}
		} else {
			p.excluded[n.fileIdx] = true
			if n.countsValid {
				n.adjustIncludedUp(-1)
			}
		}
		return
	}
	var leaves []int
	n.leafIndices(&leaves)
	var st checkState
	if n.countsValid {
		st = n.cachedCheckState()
	} else {
		st = nodeCheck(n, p.excluded)
	}
	if st != checkNone {
		for _, idx := range leaves {
			p.excluded[idx] = true
		}
		if n.countsValid {
			delta := -n.includedCount
			n.setSubtreeIncluded(false)
			if n.parent != nil {
				n.parent.adjustIncludedUp(delta)
			}
		}
		return
	}
	for _, idx := range leaves {
		delete(p.excluded, idx)
	}
	if n.countsValid {
		delta := len(n.leaves) - n.includedCount
		n.setSubtreeIncluded(true)
		if n.parent != nil {
			n.parent.adjustIncludedUp(delta)
		}
	}
}

func (p *previewModel) currentNode() *fileNode {
	if p.win.cursor < 0 || p.win.cursor >= len(p.rows) {
		return nil
	}
	return p.rows[p.win.cursor]
}

func inferredNameFromFiles(files []engine.FileInfo) string {
	if len(files) == 0 {
		return ""
	}
	var single string
	singleIsDir := false
	for i, f := range files {
		parts := splitTorrentPath(f.Path)
		if len(parts) == 0 {
			parts = []string{"?"}
		}
		top := parts[0]
		isDir := len(parts) > 1
		if i == 0 {
			single = top
			singleIsDir = isDir
			continue
		}
		if top != single || isDir != singleIsDir {
			return ""
		}
	}
	return single
}

func previewName(magnet, name string) string {
	if strings.TrimSpace(name) != "" {
		return name
	}
	hash := magnetHashPrefix(magnet)
	if hash == "" {
		return "magnet"
	}
	return "magnet · " + hash
}

func magnetHashPrefix(magnet string) string {
	const key = "btih:"
	lower := strings.ToLower(magnet)
	i := strings.Index(lower, key)
	if i < 0 {
		return ""
	}
	start := i + len(key)
	end := start
	for end < len(magnet) && magnet[end] != '&' {
		end++
	}
	hash := magnet[start:end]
	if len(hash) > 12 {
		hash = hash[:12]
	}
	return hash
}

// startPreviewDownload commits the file selection and jumps to downloads.
func (a *App) startPreviewDownload() tea.Cmd {
	p := &a.preview
	p.stopMetaWatch()
	if p.editing {
		excluded := p.excludedSlice()
		if err := a.eng.UpdateFileSelection(p.hash, excluded); err != nil {
			a.screen = screenDownloads
			return a.showError(err.Error())
		}
		if existing := a.findDownloadEntry(p.magnet); existing != nil {
			entry := *existing
			entry.Excluded = excluded
			if snap, ok := a.eng.Snapshot(p.hash); ok && snap.State != engine.StateDone && snap.State != engine.StateSeeding {
				entry.Done = false
				entry.CompletedAt = nil
			}
			a.st.Upsert(entry)
		}
		a.downloads.snaps = a.eng.Snapshots()
		a.refreshDownloadItems()
		a.screen = screenDownloads
		return tea.Batch(a.saveState(), a.ensureTick(), a.showToast("updated file selection", toastOK, toastQuick))
	}
	if !p.owned {
		a.screen = screenDownloads
		return a.showToast("already in downloads", toastOK, toastQuick)
	}
	excluded := p.excludedSlice()
	a.eng.StartDownload(p.hash, excluded)
	entry := state.Entry{
		Magnet:         p.magnet,
		Name:           p.name,
		Category:       p.category,
		CategorySource: p.categorySource,
		AddedAt:        time.Now().UTC(),
		Excluded:       excluded,
		DownloadDir:    a.cfg.DownloadDir,
		Seed:           state.Bool(a.cfg.SeedAfterComplete),
	}
	if existing := a.findDownloadEntry(p.magnet); existing != nil {
		entry = *existing
		entry.Excluded = excluded
		entry.Paused = false
	}
	if snap, ok := a.eng.Snapshot(p.hash); ok {
		applySnapshotToEntry(&entry, snap)
	}
	a.st.Upsert(entry)
	a.downloads.snaps = a.eng.Snapshots()
	a.refreshDownloadItems()
	// Hand the user back to whatever they were browsing, so queuing several
	// torrents out of one search costs one keypress each. A preview opened from
	// home (or from the command line) has no list to return to, so the downloads
	// screen is the only useful destination there.
	if p.from == screenSearch {
		a.downloadsFrom = screenSearch
		a.screen = screenDownloads
	} else {
		a.screen = p.from
	}
	return tea.Batch(a.saveState(), a.ensureTick(), a.showToast(queuedToast(p.name), toastOK, toastQuick))
}

func (a *App) viewPreview() string {
	p := &a.preview
	if p.categories != nil {
		return a.viewCategoryMenu(p.categories)
	}
	width := a.contentWidth()

	if !p.ready {
		waited := time.Since(p.startedAt).Round(time.Second)
		status, hasStatus := p.metaStatus, p.hasMetaStatus
		if hasStatus && status.Waiting > 0 {
			waited = status.Waiting.Round(time.Second)
		}
		if waited < 0 {
			waited = 0
		}
		discovery := waited.String()
		if hasStatus && status.Summary() != "" {
			discovery = status.Summary()
		}
		detail := styleFaint.Render("needs a peer with metadata; may take a moment")
		if waited >= 10*time.Second {
			detail = styleFaint.Render("still looking; press enter to queue the whole torrent now")
		}
		msg := lipgloss.JoinVertical(lipgloss.Center,
			styleFg.Render(truncate(p.name, width-4)),
			"",
			styleDim.Render("finding metadata peers…"),
			styleFaint.Render(discovery),
			detail,
			styleDim.Render("Save to "+a.previewDestinationLabel()),
		)
		body := lipgloss.Place(width, a.bodyHeight(), lipgloss.Center, lipgloss.Center, msg)
		return a.chrome("preview", body, hints(hint("enter", "queue all now"), hint("c", "category"), hint("esc", "cancel")))
	}

	var b strings.Builder
	b.WriteString(styleFg.Bold(true).Render(truncate(p.name, width)) + "\n")
	b.WriteString(styleOK.Render("Selected "+humanBytes(p.selectedBytes())) + styleDim.Render(fmt.Sprintf(" · %d of %d files", p.selectedFiles(), len(p.files))) + "\n")
	b.WriteString(styleDim.Render("Save to  ") + styleFg.Render(a.previewDestinationLabel()) + "\n")
	action := styleBrand.Render("enter download") + styleDim.Render(" · space choose files")
	if p.selectedBytes() == 0 {
		action = styleDim.Render("space select a file to download")
	}
	b.WriteString(action + "\n\n")
	info := "Files"
	if p.autoSkipped > 0 {
		info += fmt.Sprintf(" · %d extras grouped (→ expand)", p.autoSkipped)
	}
	if n := p.flaggedCount(); n > 0 {
		info += fmt.Sprintf(" · %d flagged", n)
	}
	b.WriteString(styleDim.Render(info) + "\n")

	lay := newPreviewLayout(width)
	maxFile := p.largestFile()
	b.WriteString(renderWindow(&p.win, len(p.rows), a.previewRows(), width, func(i int, selected bool) string {
		return p.renderNode(p.rows[i], lay, maxFile)
	}))

	return a.chrome("preview", b.String(), a.keyStrip(a.helpBudget(width)))
}

func (p *previewModel) flaggedCount() int {
	p.ensureStats()
	return p.warningCount
}

func (p *previewModel) largestFile() int64 {
	p.ensureStats()
	return p.largestSize
}

func (p *previewModel) fileByIndex(idx int) (engine.FileInfo, bool) {
	p.ensureStats()
	f, ok := p.filesByIndex[idx]
	return f, ok
}

func (p *previewModel) selectedFiles() int {
	p.ensureStats()
	return p.selectedCount
}

func (p *previewModel) checkbox(n *fileNode) string {
	p.ensureStats()
	var st checkState
	if n.countsValid {
		st = n.cachedCheckState()
	} else {
		st = nodeCheck(n, p.excluded)
	}
	switch st {
	case checkAll:
		return styleOK.Render("[✓]")
	case checkMixed:
		return styleHealthMid.Render("[-]")
	default:
		return styleFaint.Render("[ ]")
	}
}

func (p *previewModel) renderNode(n *fileNode, lay previewLayout, maxFile int64) string {
	icon := n.icon
	if icon == "" && n.fileIdx >= 0 {
		icon, _ = fileKind(n.name)
	}
	size := n.length
	bar := ""
	risk := ""
	if n.fileIdx >= 0 {
		if f, ok := p.fileByIndex(n.fileIdx); ok {
			size = f.Length
			bar = fileSizeBar(size, maxFile, lay.barW)
			r := n.risk
			if !n.countsValid && r == "" {
				r = riskFor(f.Path)
			}
			if r != "" {
				risk = styleHealthMid.Render("⚠")
			}
		}
	} else {
		// Fold arrows are tinted and folder names carry a trailing slash: the
		// video icon is also a right-pointing triangle, so an unmarked ▸ next to
		// a file name reads as "a folder you have not opened yet".
		if n.collapsed {
			icon = styleKey.Render("▸")
		} else {
			icon = styleKey.Render("▾")
		}
		bar = styleFaint.Render(repeatSizeEmpty(lay.barW))
	}
	nameW := lay.nameW - n.depth*2 - 2
	if nameW < 8 {
		nameW = 8
	}
	label := truncate(n.name, nameW)
	if n.fileIdx < 0 {
		label = truncate(n.name, nameW-1) + styleKey.Render("/")
	}
	name := repeatSpace(n.depth*2) + icon + " " + label
	line := p.checkbox(n) + "  " + padRight(name, lay.nameW) + " " + padRight(risk, 1) + " " + bar + " " + padLeft(humanBytes(size), lay.sizeW)
	if n.fileIdx >= 0 && p.excluded[n.fileIdx] {
		line = styleFaint.Render(line)
	}
	return line
}

// previewRows reserves the confirmation summary above the file tree.
func (a *App) previewRows() int {
	return max(1, a.bodyHeight()-6)
}

func fileSizeBar(size, maxSize int64, cells int) string {
	if cells < 1 {
		return ""
	}
	if maxSize <= 0 || size <= 0 {
		return styleFaint.Render(repeatSizeEmpty(cells))
	}
	filled := int((size*int64(cells) + maxSize - 1) / maxSize)
	filled = max(1, min(cells, filled))
	return styleSeeders.Render(repeatSizeFill(filled)) +
		styleFaint.Render(repeatSizeEmpty(cells-filled))
}

func fileKind(name string) (icon, label string) {
	ext := strings.ToLower(pathExt(name))
	switch ext {
	case ".mkv", ".mp4", ".avi", ".mov", ".webm", ".wmv", ".flv", ".m4v":
		return "▶", "video"
	case ".mp3", ".flac", ".m4a", ".aac", ".ogg", ".wav":
		return "♪", "audio"
	case ".zip", ".rar", ".7z", ".tar", ".gz", ".xz", ".bz2":
		return "▤", "archive"
	case ".srt", ".ass", ".ssa", ".vtt":
		return "✉", "subs"
	case ".iso", ".img":
		return "◉", "disc"
	case ".exe", ".bat", ".cmd", ".scr", ".msi", ".vbs", ".ps1", ".js", ".jse", ".wsf", ".jar", ".apk", ".lnk", ".dmg", ".pkg", ".sh":
		return "⚙", "exec"
	default:
		return "·", "file"
	}
}

func riskFor(name string) string {
	lower := strings.ToLower(pathBase(name))
	ext := pathExt(lower)
	if !dangerExt[ext] {
		return ""
	}
	if hasMediaDisguise(lower) {
		return "double-extension executable"
	}
	return "executable or installer"
}

var dangerExt = map[string]bool{
	".exe": true, ".bat": true, ".cmd": true, ".scr": true, ".msi": true,
	".vbs": true, ".vbe": true, ".ps1": true, ".js": true, ".jse": true,
	".wsf": true, ".jar": true, ".apk": true, ".lnk": true, ".dmg": true,
	".pkg": true, ".sh": true, ".hta": true, ".pif": true, ".reg": true,
	".cpl": true, ".com": true,
}

var mediaExt = map[string]bool{
	".mkv": true, ".mp4": true, ".avi": true, ".mov": true, ".webm": true,
	".mp3": true, ".flac": true, ".m4a": true, ".srt": true, ".ass": true,
}

func hasMediaDisguise(name string) bool {
	trimmed := strings.TrimSuffix(name, pathExt(name))
	for {
		ext := pathExt(trimmed)
		if ext == "" {
			return false
		}
		if mediaExt[ext] {
			return true
		}
		trimmed = strings.TrimSuffix(trimmed, ext)
	}
}

func pathBase(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		return name[i+1:]
	}
	return name
}

func pathExt(name string) string {
	base := pathBase(name)
	if i := strings.LastIndex(base, "."); i >= 0 {
		return base[i:]
	}
	return ""
}

func (a *App) previewDestination() string {
	if a.preview.saveDir != "" {
		return a.preview.saveDir
	}
	if a.cfg != nil && a.cfg.DownloadDir != "" {
		return a.cfg.DownloadDir
	}
	return "default download folder"
}

func (a *App) previewDestinationLabel() string {
	path := a.previewDestination()
	if a.cfg != nil {
		if rel, err := filepath.Rel(a.cfg.DownloadDir, path); err == nil && (rel == "." || filepath.IsLocal(rel)) {
			return filepath.ToSlash(filepath.Join(filepath.Base(a.cfg.DownloadDir), rel)) + "/"
		}
	}
	return path
}

// Extras are grouped only for display. Original paths, indices and selection
// remain intact; selecting the collapsed group includes all its files.
func buildPreviewTree(files []engine.FileInfo, excluded map[int]bool) *fileNode {
	var main, extras []engine.FileInfo
	for _, f := range files {
		if excluded[f.Index] {
			extras = append(extras, f)
		} else {
			main = append(main, f)
		}
	}
	if len(extras) == 0 || len(main) == 0 {
		return buildFileTree(files)
	}
	root := buildFileTree(main)
	extra := buildFileTree(extras)
	extra.name = "Extras"
	extra.collapsed = true
	extra.parent = root
	sortFileTree(extra, 0)
	root.children = append(root.children, extra)
	root.length += extra.length
	cacheLeaves(root)
	return root
}
