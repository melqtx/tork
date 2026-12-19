package tui

import (
	"context"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/sahilm/fuzzy"

	"github.com/melqtx/tork/internal/aggregator"
	"github.com/melqtx/tork/internal/config"
	"github.com/melqtx/tork/internal/engine"
	"github.com/melqtx/tork/internal/provider"
	"github.com/melqtx/tork/internal/rank"
)

// scoredRow is a search result with its parsed tags, score, and derived view
// strings cached once at ingest/merge time.
type scoredRow struct {
	res                    provider.Result
	hash                   string // cached res.InfoHash(); "" for detail-page rows (see insertRow)
	identity               string // cached rowIdentity
	tags                   rank.Tags
	score                  float64
	noisy                  bool // display-only: dead/cam/off-topic/language-variant, dimmed in the list
	hardFake               bool // obvious fake/malware/password-protected release, hard-sunk
	match                  queryAssessment
	matchQuery, matchTitle string

	computed          bool
	year              string
	trackerCount      int
	browseCat         string
	readableTitle     string
	releaseGroup      string
	groupKey          string
	groupLabel        string
	fingerprint       string
	noiseReasons      []string
	suspiciousReasons []string
}

type sortMode int

const (
	sortScore sortMode = iota
	sortSeeders
	sortSize
)

func (s sortMode) String() string {
	switch s {
	case sortSeeders:
		return "seeders"
	case sortSize:
		return "size"
	}
	return "score"
}

type resultsModel struct {
	browser            bool
	editSearch         bool
	navFocused         bool
	navCursor          int
	category           int
	hideDead           bool
	curated            bool
	picks              []pickItem
	pickWin            listWindow
	pickKey            string
	pickPinned         bool
	pickExpanded       map[rank.Resolution]bool
	pickPrefs          pickPreferences
	pickDraft          pickPreferences
	pickPanel          bool
	sourcePanel        bool
	sourceWin          listWindow
	panelWin           listWindow
	searchID           uint64
	query              string
	preparedQuery      rank.PreparedQuery
	preparedQueryReady bool
	lastSort           sortMode
	lastQuery          string
	lastPref           int
	rows               []scoredRow     // sorted by the active sort mode
	seen               map[string]bool // dedupe across providers/retries
	hashIdx            map[string]int  // infohash -> index in rows, for O(1) cross-provider merging
	merged             int             // duplicate listings folded into an existing row
	visible            []int           // indices into rows after fuzzy filter
	eligible           []int           // reusable buffer for refreshFilter
	titles             []string        // reusable buffer for fuzzy.Find in refreshFilter
	matched            map[int][]int   // row index -> matched rune positions in title
	win                listWindow      // cursor over visible (flat mode)
	selectedKey        string          // stable identity; keeps selection through streamed inserts
	selectionPinned    bool            // false keeps following the best row until the user moves
	filtering          bool
	filterIn           textinput.Model
	filterErr          string
	filterHint         string
	filterCommitted    bool // Enter switches the live editor to strict validation
	status             map[string]aggregator.StatusEvent
	searching          bool
	resolving          bool
	resolveYank        bool
	resolveID          uint64
	resolveCancel      context.CancelFunc
	weights            rank.Weights
	sort               sortMode

	grouped           bool // source-graph view toggle (see graphview.go)
	groups            []group
	navCache          []navItem
	navCacheCollapsed []bool
	navCacheValid     bool
	gwin              listWindow // cursor over the flattened grouped view
	graphSelectedKey  string     // group/result identity; survives regrouping
	bestIdx           int        // r.rows index of the single best pick, or -1 (see recomputeBest)
	meterMax          int        // max seeders among visible rows: one shared meter scale
	resortPending     bool       // insert/merge/sort changed row order; refreshFilter re-sorts

	resultCh      <-chan provider.Result
	statusCh      <-chan aggregator.StatusEvent
	searchCtx     context.Context
	cancel        context.CancelFunc
	scrapeStarted bool
	topPrefetched bool
	hoverSeq      uint64
	prefetched    map[string]bool

	openResults bool // channel-closed bookkeeping
	openStatus  bool
}

func newResultsModel(w rank.Weights) resultsModel {
	fi := textinput.New()
	fi.Prompt = "/"
	fi.Placeholder = "title · res:1080p · seeders:>20 · size:<8gb"
	fi.CharLimit = 100
	return resultsModel{
		seen:        make(map[string]bool),
		hashIdx:     make(map[string]int),
		matched:     make(map[int][]int),
		status:      make(map[string]aggregator.StatusEvent),
		filterIn:    fi,
		weights:     w,
		bestIdx:     -1,
		openResults: true,
		openStatus:  true,
	}
}

func (r *resultsModel) ensurePreparedQuery() rank.PreparedQuery {
	if !r.preparedQueryReady || r.preparedQuery.Raw != r.query {
		r.preparedQuery = rank.PrepareQuery(r.query)
		r.preparedQueryReady = true
	}
	return r.preparedQuery
}

// betterThan reports whether row a should rank above row b under the active
// sort mode (explicit numeric sorts are descending, with relevance as the tie-breaker).
func (r *resultsModel) betterThan(a, b scoredRow) bool {
	switch r.sort {
	case sortSeeders:
		if a.res.KnownSeeders() != b.res.KnownSeeders() {
			return a.res.KnownSeeders()
		}
		if a.res.Seeders != b.res.Seeders {
			return a.res.Seeders > b.res.Seeders
		}
	case sortSize:
		if a.res.SizeBytes != b.res.SizeBytes {
			return a.res.SizeBytes > b.res.SizeBytes
		}
	}
	return r.relevanceBetter(a, b)
}

func (a *App) updateResults(msg tea.Msg) (tea.Model, tea.Cmd) {
	r := &a.results
	switch msg := msg.(type) {
	case resultMsg:
		if msg.searchID != r.searchID {
			return a, nil
		}
		// Drain whatever else is already buffered on the channel and refresh the
		// view once, so a burst of providers doesn't trigger a full re-sort +
		// re-filter + re-group per result.
		r.insertRow(msg.r)
		for drained := false; !drained; {
			select {
			case res, ok := <-r.resultCh:
				if !ok {
					r.openResults = false
					r.searching = r.openStatus
					r.refreshFilter()
					return a, a.onSearchResultsClosed()
				}
				r.insertRow(res)
			default:
				drained = true
			}
		}
		r.refreshFilter()
		return a, waitForResult(r.searchID, r.resultCh)

	case statusMsg:
		if msg.searchID != r.searchID {
			return a, nil
		}
		r.status[msg.ev.Provider] = msg.ev
		return a, waitForStatus(r.searchID, r.statusCh)

	case resultsClosedMsg:
		if msg.searchID != r.searchID {
			return a, nil
		}
		r.openResults = false
		r.searching = r.openStatus
		return a, a.onSearchResultsClosed()

	case statusClosedMsg:
		if msg.searchID != r.searchID {
			return a, nil
		}
		r.openStatus = false
		r.searching = r.openResults
		return a, nil

	case trackerScrapeMsg:
		if msg.searchID != r.searchID || len(msg.results) == 0 {
			return a, nil
		}
		changed := false
		for i := range r.rows {
			h20, ok := parseInfoHash20(r.rows[i].hash)
			if !ok {
				continue
			}
			sr, hit := msg.results[h20]
			if !hit {
				continue
			}
			res := r.rows[i].res
			// Do not downgrade known positive seeders to 0 or turn unknown-swarm
			// torrents (private/Torznab/Nyaa) into dead 0-seeder rows when the 3
			// default public UDP trackers don't track the hash.
			if sr.Seeders <= 0 && (sr.Leechers <= 0 || !res.KnownSeeders() || res.Seeders > 0) {
				continue
			}
			if res.Seeders != sr.Seeders || res.Leechers != sr.Leechers || !res.KnownSeeders() || !res.KnownLeechers() || !res.SeedersVerified {
				res.Seeders = sr.Seeders
				res.Leechers = sr.Leechers
				res.SeedersUnknown = false
				res.LeechersUnknown = false
				res.SeedersVerified = true
				res.VerifiedSeeders = sr.Seeders
				res.VerifiedLeechers = sr.Leechers
				r.rows[i] = r.newRow(res)
				changed = true
			}
		}
		if changed {
			r.resortPending = true
			r.refreshFilter()
		}
		return a, nil

	case prefetchHoverMsg:
		if msg.searchID != r.searchID || msg.seq != r.hoverSeq || msg.magnet == "" || !a.canPrefetchMetadata() {
			return a, nil
		}
		if r.prefetched == nil {
			r.prefetched = make(map[string]bool)
		}
		if r.prefetched[msg.magnet] {
			return a, nil
		}
		r.prefetched[msg.magnet] = true
		ctx := r.searchCtx
		if ctx == nil {
			ctx = a.lifecycleCtx()
		}
		eng := a.eng
		magnet := msg.magnet
		return a, func() tea.Msg {
			eng.PrefetchMetadata(ctx, magnet)
			return nil
		}

	case magnetResolvedMsg:
		if msg.searchID != r.searchID || msg.resolveID != r.resolveID {
			return a, nil
		}
		r.resolving = false
		r.resolveCancel = nil
		if msg.err != nil {
			return a, a.showError("resolve failed: " + msg.err.Error())
		}
		if msg.yank {
			return a, a.yankDownloadValue("magnet", msg.magnet)
		}
		msg.res.Magnet = msg.magnet
		if msg.play {
			return a, a.startStreamFromResult(msg.res)
		}
		return a, a.launchCmd(msg.res, msg.preview)

	case tea.KeyMsg:
		if r.sourcePanel {
			return a.updateResultSources(msg)
		}
		if r.pickPanel {
			return a.updatePickFilters(msg)
		}
		if r.filtering {
			return a.updateResultsFilter(msg)
		}
		return a.updateResultsKeys(msg)
	}
	if r.browser && r.editSearch {
		return a.updateBrowseSearch(msg)
	}
	return a, nil
}

func (a *App) updateResultsKeys(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	r := &a.results
	// keys common to both flat and grouped views
	switch msg.String() {
	case "q":
		return a, a.quit()
	case "s":
		r.sourcePanel = true
		return a, nil
	case "esc":
		a.cancelResolve()
		return a, a.navigate(screenSearch)
	case "/":
		if r.browser {
			return a, a.editBrowseSearch()
		}
		return a, a.openPickFilters()
	case "c", "left":
		if r.browser {
			r.navFocused = true
			r.navCursor = r.category
			return a, nil
		}
	case "z":
		if r.browser {
			r.hideDead = !r.hideDead
			r.refreshFilter()
			return a, a.savePreferences()
		}
	case "r":
		if r.browser {
			r.hideDead = false
			r.pickPrefs = pickPreferences{}
			r.filterIn.SetValue("")
			r.refreshFilter()
			return a, a.savePreferences()
		}
	case "ctrl+f":
		return a, a.openPickFilters()
	case "f":
		r.filtering = true
		r.filterCommitted = false
		return a, r.filterIn.Focus()
	case "o":
		r.sort = (r.sort + 1) % 3
		r.resort()
		return a, a.savePreferences()
	case "v":
		r.browser = false
		if r.curated {
			r.curated = false
			r.grouped = false
			r.selectedKey = r.pickKey
			r.selectionPinned = true
			r.restoreFlatSelection()
			return a, nil
		}
		r.curated = true
		if r.selectedKey != "" {
			r.pickKey = r.selectedKey
			r.pickPinned = true
		}
		r.rebuildPicks()
		return a, nil
	case "V":
		r.browser = false
		r.curated = false
		r.grouped = !r.grouped
		if r.grouped {
			r.gwin.home()
			r.graphSelectedKey = ""
			r.rebuildGroups()
		} else {
			// A graph header represents its best source. Returning to flat mode
			// should land on that same choice, not the row selected before the
			// user explored the graph.
			r.selectionPinned = true
			r.restoreFlatSelection()
		}
		return a, nil
	}
	if r.curated {
		return a.updatePickKeys(msg)
	}
	if r.grouped {
		return a.updateGraphKeys(msg)
	}

	switch msg.String() {
	case "up", "k":
		r.selectionPinned = true
		r.win.move(-1, len(r.visible), a.listRows())
	case "down", "j":
		r.selectionPinned = true
		r.win.move(1, len(r.visible), a.listRows())
	case "pgup":
		r.selectionPinned = true
		r.win.move(-a.listRows(), len(r.visible), a.listRows())
	case "pgdown":
		r.selectionPinned = true
		r.win.move(a.listRows(), len(r.visible), a.listRows())
	case "g", "home":
		r.selectionPinned = true
		r.win.home()
	case "G", "end":
		r.selectionPinned = true
		r.win.end(len(r.visible), a.listRows())
	case "enter":
		return a, a.selectResult()
	case "D":
		if r.win.cursor >= 0 && r.win.cursor < len(r.visible) {
			return a, a.downloadResultDirect(r.rows[r.visible[r.win.cursor]].res)
		}
	case "Y":
		if r.win.cursor >= 0 && r.win.cursor < len(r.visible) {
			return a, a.yankResult(r.rows[r.visible[r.win.cursor]].res)
		}
	case "w", "P":
		if r.win.cursor >= 0 && r.win.cursor < len(r.visible) {
			return a, a.playResult(r.rows[r.visible[r.win.cursor]].res)
		}
	}
	r.syncFlatSelection()
	return a, a.maybeScheduleHoverPrefetch()
}

func (a *App) updateResultsFilter(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	r := &a.results
	switch msg.String() {
	case "esc":
		r.filtering = false
		r.filterCommitted = false
		r.filterIn.SetValue("")
		r.filterIn.Blur()
		r.refreshFilter()
		return a, nil
	case "enter":
		r.filterCommitted = true
		r.refreshFilter()
		if r.filterErr != "" {
			return a, nil
		}
		r.filtering = false
		r.filterIn.Blur()
		return a, nil
	}
	var cmd tea.Cmd
	r.filterIn, cmd = r.filterIn.Update(msg)
	r.filterCommitted = false
	r.refreshFilter()
	return a, cmd
}

// selectResult downloads the row under the flat-view cursor.
func (a *App) selectResult() tea.Cmd {
	r := &a.results
	if r.win.cursor < 0 || r.win.cursor >= len(r.visible) {
		return nil
	}
	return a.downloadResult(r.rows[r.visible[r.win.cursor]].res)
}

// downloadResult acts on a row: opens the preview sandbox when configured,
// otherwise downloads directly. Shared by the flat list and the graph view.
func (a *App) downloadResult(res provider.Result) tea.Cmd {
	return a.actOnResult(res, a.cfg.PreviewBeforeDownload)
}

// downloadResultDirect always skips the preview (the `D` shortcut).
func (a *App) downloadResultDirect(res provider.Result) tea.Cmd {
	return a.actOnResult(res, false)
}

func (a *App) actOnResult(res provider.Result, preview bool) tea.Cmd {
	if a.results.resolving {
		return nil
	}
	if res.Magnet != "" {
		return a.launchCmd(res, preview)
	}
	return a.startResolve(res, preview, false)
}

// yankResult copies the row's magnet, resolving it first when the provider's
// listing only carries a details-page link (the `Y` shortcut).
func (a *App) yankResult(res provider.Result) tea.Cmd {
	if res.Magnet != "" {
		return a.yankDownloadValue("magnet", res.Magnet)
	}
	if a.results.resolving {
		return nil
	}
	return a.startResolve(res, false, true)
}

// startResolve fetches the magnet behind a details-page row; the resolved
// magnet is routed by magnetResolvedMsg (yank to clipboard vs launch).
func (a *App) startResolve(res provider.Result, preview, yank bool) tea.Cmd {
	resolver := a.findResolver(res.Provider)
	if resolver == nil {
		return a.showError(res.Provider + ": cannot resolve magnet")
	}
	a.results.resolving = true
	a.results.resolveYank = yank
	a.results.resolveID++
	searchID := a.results.searchID
	resolveID := a.results.resolveID
	ctx, cancel := context.WithTimeout(a.lifecycleCtx(), a.cfg.SearchTimeout())
	a.results.resolveCancel = cancel
	return func() (msg tea.Msg) {
		defer cancel()
		defer guard(&msg, func(r any) tea.Msg {
			return magnetResolvedMsg{searchID: searchID, resolveID: resolveID, res: res, yank: yank, err: fmt.Errorf("resolve panicked: %v", r)}
		})
		magnet, err := resolver.ResolveMagnet(ctx, res)
		return magnetResolvedMsg{searchID: searchID, resolveID: resolveID, res: res, magnet: magnet, preview: preview, yank: yank, err: err}
	}
}

// cancelResolve invalidates the in-flight selected-row action without stopping
// the background search stream. Leaving Results should not later open a preview
// or copy a magnet the user no longer expects.
func (a *App) cancelResolve() {
	r := &a.results
	if r.resolveCancel != nil {
		r.resolveCancel()
		r.resolveCancel = nil
	}
	if r.resolving {
		r.resolveID++
	}
	r.resolving = false
}

// launchCmd either enters the preview screen or downloads immediately.
func (a *App) launchCmd(res provider.Result, preview bool) tea.Cmd {
	destination, err := a.cfg.ResolveDownloadDestination(res.Category)
	if err != nil {
		return a.showError(err.Error())
	}
	categorySource := res.Provider
	if res.CategoryConflict {
		categorySource = "conflicting sources"
	}
	prepareFolder := true
	if entry := a.findDownloadEntry(res.Magnet); entry != nil {
		if entry.NeedsRelink {
			return a.showError("relink this download to its saved files before adding it again")
		}
		if entry.DownloadDir != "" {
			destination = config.DownloadDestination{Category: entry.Category, DownloadDir: entry.DownloadDir}
			res.Magnet = entry.Magnet
			categorySource = entry.CategorySource
			prepareFolder = false
		}
	}
	// Pin the destination before the background command starts.
	cfg := *a.cfg
	magnet, name := res.Magnet, res.Title
	from := a.screen
	if preview {
		return func() (msg tea.Msg) {
			defer guard(&msg, func(r any) tea.Msg {
				return previewReadyMsg{magnet: magnet, name: name, from: from, err: fmt.Errorf("add panicked: %v", r)}
			})
			if prepareFolder {
				if err := cfg.PrepareDownloadDestination(destination); err != nil {
					return previewReadyMsg{err: err}
				}
			}
			h, owned, err := a.eng.AddForPreviewWithOptions(magnet, engine.AddOptions{DownloadDir: destination.DownloadDir})
			return previewReadyMsg{
				hash: h, magnet: magnet, name: name, category: destination.Category, categorySource: categorySource,
				from: from, owned: owned, err: err,
			}
		}
	}
	return a.addTorrentCmd(
		res, destination, prepareFolder, categorySource,
	)
}

func (a *App) launchTorrentURLPreviewCmd(rawURL, name string) tea.Cmd {
	from := a.screen
	baseCtx := a.lifecycleCtx()
	return func() (msg tea.Msg) {
		defer guard(&msg, func(r any) tea.Msg {
			return previewReadyMsg{magnet: rawURL, name: name, from: from, err: fmt.Errorf("add panicked: %v", r)}
		})
		ctx, cancel := context.WithTimeout(baseCtx, 30*time.Second)
		defer cancel()
		h, metaName, magnet, owned, err := a.eng.AddTorrentURLForPreview(ctx, rawURL)
		if metaName != "" {
			name = metaName
		}
		return previewReadyMsg{hash: h, magnet: magnet, name: name, from: from, owned: owned, err: err}
	}
}

func (a *App) launchTorrentFilePreviewCmd(path, name string) tea.Cmd {
	from := a.screen
	return func() (msg tea.Msg) {
		defer guard(&msg, func(r any) tea.Msg {
			return previewReadyMsg{magnet: path, name: name, from: from, err: fmt.Errorf("add panicked: %v", r)}
		})
		h, metaName, magnet, owned, err := a.eng.AddTorrentFileForPreview(path)
		if metaName != "" {
			name = metaName
		}
		return previewReadyMsg{hash: h, magnet: magnet, name: name, from: from, owned: owned, err: err}
	}
}

func (a *App) findResolver(name string) provider.MagnetResolver {
	for _, p := range a.agg.Providers() {
		if p.Name() == name || provider.DisplayName(p) == name {
			if mr, ok := p.(provider.MagnetResolver); ok {
				return mr
			}
		}
	}
	return nil
}

func (a *App) addTorrentCmd(
	res provider.Result,
	destination config.DownloadDestination,
	prepareFolder bool,
	categorySource string,
) tea.Cmd {
	a.pendingAdds++
	cfg := *a.cfg
	magnet, name := res.Magnet, res.Title
	return func() (msg tea.Msg) {
		defer guard(&msg, func(r any) tea.Msg {
			return torrentAddedMsg{magnet: magnet, name: name, err: fmt.Errorf("add panicked: %v", r)}
		})
		if prepareFolder {
			if err := cfg.PrepareDownloadDestination(destination); err != nil {
				return torrentAddedMsg{err: err}
			}
		}
		h, err := a.eng.AddWithOptions(magnet, engine.AddOptions{DownloadDir: destination.DownloadDir})
		return torrentAddedMsg{hash: h, magnet: magnet, name: name, category: destination.Category, categorySource: categorySource, err: err}
	}
}

// insertRow appends a result in O(1) and merges cross-provider infohash
// duplicates in O(1) via hashIdx. Sorting is deferred to refreshFilter so a
// burst of streamed results pays one sort instead of O(N²) slice shifts.
func (r *resultsModel) insertRow(res provider.Result) {
	if r.seen == nil {
		r.seen = make(map[string]bool)
	}
	if r.hashIdx == nil {
		r.hashIdx = make(map[string]int)
	}
	key := res.Key()
	if r.seen[key] {
		return
	}
	r.seen[key] = true
	if hash := res.InfoHash(); hash != "" {
		if idx, exists := r.hashIdx[hash]; exists && idx >= 0 && idx < len(r.rows) && r.rows[idx].hash == hash {
			// Compare release metadata richness without paying for full scoring,
			// noise detection, or view formatting on the discarded duplicate.
			_, yr := rank.SplitTitle(res.Title)
			incomingLite := scoredRow{res: res, tags: rank.Parse(res.Title), year: yr, computed: true}
			keepRes, otherRes := r.rows[idx].res, res
			if richerRelease(incomingLite, r.rows[idx]) {
				keepRes, otherRes = otherRes, keepRes
			}
			r.rows[idx] = r.newRow(provider.Merge(keepRes, otherRes))
			r.merged++
			r.resortPending = true
			return
		}
	}
	row := r.newRow(res)
	if row.hash != "" {
		if _, exists := r.hashIdx[row.hash]; exists && r.mergeRow(row) {
			return
		}
		r.hashIdx[row.hash] = len(r.rows)
	}
	r.rows = append(r.rows, row)
	r.resortPending = true
}

// newRow caches everything derived from a result: its infohash identity, parsed
// tags, query-aware score, noise/suspicious verdicts, and view strings. Called
// again after a merge or live scrape because seeder counts and titles can change.
func (r *resultsModel) newRow(res provider.Result) scoredRow {
	pq := r.ensurePreparedQuery()
	tags := rank.Parse(res.Title)
	score, qm := rank.ScoreQuery(pq, res, tags, r.weights)
	hash := res.InfoHash()
	identity := "row:" + res.Key()
	if hash != "" {
		identity = "hash:" + hash
	}
	content, year := rank.SplitTitle(res.Title)
	groupKeyPart, groupLabel := rank.GroupKeyAndLabel(content, year, tags)
	browseCat := browseCategoryFor(res.Category)
	releaseGroup := tags.Group
	if releaseGroup == "" {
		releaseGroup = rank.ReleaseGroup(res.Title)
	}
	noiseQuery := pq.CleanQuery
	if noiseQuery == "" {
		noiseQuery = r.query
	}
	if len(pq.Langs) > 0 {
		noiseQuery = noiseQuery + " " + strings.Join(pq.Langs, " ")
	}
	noiseReasons := rank.NoiseReasons(noiseQuery, res.Title, tags, res.Seeders, res.KnownSeeders())
	suspReasons := rank.SuspiciousReasons(res, tags)
	hardFake := rank.IsHardFake(suspReasons)
	return scoredRow{
		res:               res,
		hash:              hash,
		identity:          identity,
		tags:              tags,
		score:             score,
		noisy:             len(noiseReasons) > 0 || hardFake,
		hardFake:          hardFake,
		match:             queryMatchToAssessment(pq, qm),
		matchQuery:        r.query,
		matchTitle:        res.Title,
		computed:          true,
		year:              year,
		trackerCount:      res.TrackerCountFast(),
		browseCat:         browseCat,
		releaseGroup:      releaseGroup,
		groupKey:          browseCat + "|" + groupKeyPart,
		groupLabel:        groupLabel,
		noiseReasons:      noiseReasons,
		suspiciousReasons: suspReasons,
	}
}

// mergeRow folds a second index's listing of a torrent already on the list into
// the existing row in O(1) via hashIdx, so one torrent occupies one line however
// many indexes carry it and the merged magnet carries the union of trackers.
func (r *resultsModel) mergeRow(incoming scoredRow) bool {
	idx, ok := r.hashIdx[incoming.hash]
	if !ok || idx < 0 || idx >= len(r.rows) || r.rows[idx].hash != incoming.hash {
		// Defensive fallback if rows were mutated outside insertRow/refreshFilter.
		idx = -1
		for i := range r.rows {
			if r.rows[i].hash == incoming.hash {
				idx = i
				r.hashIdx[incoming.hash] = i
				break
			}
		}
		if idx < 0 {
			return false
		}
	}
	keep, other := r.rows[idx], incoming
	if richerRelease(other, keep) {
		keep, other = other, keep
	}
	r.rows[idx] = r.newRow(provider.Merge(keep.res, other.res))
	r.merged++
	r.resortPending = true // a higher seeder count can outrank the row above
	return true
}

func (r *resultsModel) rebuildHashIdx() {
	if r.hashIdx == nil {
		r.hashIdx = make(map[string]int, len(r.rows))
	} else {
		clear(r.hashIdx)
	}
	for i := range r.rows {
		if h := r.rows[i].hash; h != "" {
			r.hashIdx[h] = i
		}
	}
}

// resort re-orders all rows after a sort-mode change and rebuilds the view.
func (r *resultsModel) resort() {
	r.resortPending = true
	r.refreshFilter()
}

// refreshFilter recomputes visible rows and match highlights, only re-sorting
// rows when an insert, merge, sort-mode change, or query change invalidated order.
func (r *resultsModel) refreshFilter() {
	if r.resortPending || r.sort != r.lastSort || r.query != r.lastQuery || r.pickPrefs.preference != r.lastPref {
		r.resortPending = false
		r.lastSort = r.sort
		r.lastQuery = r.query
		r.lastPref = r.pickPrefs.preference
		sort.SliceStable(r.rows, func(i, j int) bool { return r.betterThan(r.rows[i], r.rows[j]) })
		r.rebuildHashIdx()
	}
	term := strings.TrimSpace(r.filterIn.Value())
	var filter parsedResultFilter
	if term != "" {
		if r.filtering && !r.filterCommitted {
			filter = parseLiveResultFilter(term)
		} else {
			filter = parseResultFilter(term)
		}
	}
	r.filterErr = ""
	if filter.err != nil {
		r.filterErr = filter.err.Error()
		// A syntax correction belongs in the footer, not in the list. Keep all
		// valid text/facets applied and omit only invalid facets so a typo never
		// replaces useful results with a giant empty-state panel.
		filter = parseLiveResultFilter(term)
		filter.hint = ""
	}
	r.filterHint = filter.hint
	if len(r.matched) > 0 {
		clear(r.matched)
	}
	r.visible = r.visible[:0]
	catName := ""
	if r.category > 0 && r.category < len(browseCategories) {
		catName = browseCategories[r.category]
	}
	rowAllowed := func(row scoredRow) bool {
		if !r.pickPrefs.allows(row) {
			return false
		}
		if r.hideDead && row.res.KnownSeeders() && row.res.Seeders <= 0 {
			return false
		}
		if catName != "" && browseCategory(row) != catName {
			return false
		}
		return true
	}
	if term == "" {
		for i := range r.rows {
			if rowAllowed(r.rows[i]) {
				r.visible = append(r.visible, i)
			}
		}
	} else if filter.text == "" {
		for i := range r.rows {
			row := r.rows[i]
			if rowAllowed(row) && filter.matches(row) {
				r.visible = append(r.visible, i)
			}
		}
	} else {
		r.eligible = r.eligible[:0]
		r.titles = r.titles[:0]
		for i := range r.rows {
			row := r.rows[i]
			if rowAllowed(row) && filter.matches(row) {
				r.eligible = append(r.eligible, i)
				r.titles = append(r.titles, row.res.Title)
			}
		}
		if len(r.eligible) > 0 {
			if r.matched == nil {
				r.matched = make(map[int][]int, len(r.eligible))
			}
			for _, match := range fuzzy.Find(filter.text, r.titles) {
				idx := r.eligible[match.Index]
				r.matched[idx] = match.MatchedIndexes
			}
			// Filtering narrows the list; it must not replace the chosen sort
			// with the fuzzy matcher's independent relevance order.
			for _, idx := range r.eligible {
				if _, ok := r.matched[idx]; ok {
					r.visible = append(r.visible, idx)
				}
			}
		}
	}
	r.restoreFlatSelection()
	r.recomputeBest()
	if r.curated {
		r.rebuildPicks()
	}
	if r.grouped {
		r.rebuildGroups()
	}
}

// rowIdentity is stable across sorting, filtering and cross-provider merging.
// A known infohash is the strongest identity; detail-page-only rows fall back
// to the provider result key until a magnet is resolved.
func rowIdentity(row scoredRow) string {
	if row.identity != "" {
		return row.identity
	}
	if row.hash != "" {
		return "hash:" + row.hash
	}
	return "row:" + row.res.Key()
}

func (r *resultsModel) syncFlatSelection() {
	if r.win.cursor < 0 || r.win.cursor >= len(r.visible) {
		r.selectedKey = ""
		return
	}
	idx := r.visible[r.win.cursor]
	if idx < 0 || idx >= len(r.rows) {
		r.selectedKey = ""
		return
	}
	r.selectedKey = rowIdentity(r.rows[idx])
}

func (r *resultsModel) restoreFlatSelection() {
	if r.selectionPinned && r.selectedKey != "" {
		for vi, idx := range r.visible {
			if rowIdentity(r.rows[idx]) == r.selectedKey {
				r.win.cursor = vi
				return
			}
		}
	}
	if !r.selectionPinned {
		r.win.home()
	}
	if r.win.cursor >= len(r.visible) {
		r.win.cursor = max(0, len(r.visible)-1)
	}
	r.syncFlatSelection()
}

// recomputeBest finds the single best pick among visible rows: the highest-
// ranked non-noisy result. Because r.rows is sorted best-first, the smallest
// visible non-noisy index wins. -1 when every visible row is noisy. This is the
// only row that earns the gold "best" badge, so it stays meaningful. It also
// refreshes meterMax, the shared scale every swarm meter is drawn against.
func (r *resultsModel) recomputeBest() {
	r.bestIdx = -1
	r.meterMax = 0
	for _, idx := range r.visible {
		r.meterMax = max(r.meterMax, r.rows[idx].res.Seeders)
		if r.rows[idx].noisy {
			continue
		}
		if r.bestIdx == -1 || idx < r.bestIdx {
			r.bestIdx = idx
		}
	}
}

func (a *App) resultsDetailVisible() bool { return a.bodyHeight() >= 14 }

// listRows is the number of visible flat-result rows. On a tall terminal the
// selected result gets a six-line decision panel, so the list pays that space
// up front and paging stays aligned with what is actually visible.
func (a *App) listRows() int {
	if a.results.browser {
		return a.browseRows()
	}
	rows := max(1, a.bodyHeight()-2)
	if a.resultsDetailVisible() {
		rows = max(1, rows-7)
	}
	return rows
}

// graphRows is the window height of the grouped list: listRows minus the
// detail panel (6 lines) when the terminal is tall enough to show one. Key
// handling and rendering must agree on this so paging moves by a real page.
func (a *App) graphRows() int {
	rows := max(1, a.bodyHeight()-2)
	if a.resultsDetailVisible() {
		return max(1, rows-7)
	}
	return rows
}

func (a *App) viewResults() string {
	if a.results.sourcePanel {
		return a.viewResultSources()
	}
	r := &a.results
	if r.pickPanel {
		return a.viewPickFilters()
	}
	if r.browser {
		return a.viewBrowse()
	}
	if r.curated && !r.filtering {
		return a.viewPicks()
	}
	width := a.contentWidth()
	listH := a.listRows()

	var b strings.Builder
	if r.query != "" || r.searching || len(r.rows) > 0 {
		b.WriteString(r.statusLine(a.agg) + "\n")
	}

	if len(r.visible) == 0 {
		title, detail := "No search yet", "esc back · type a title or paste a torrent link to begin"
		switch {
		case r.searching && len(r.rows) == 0:
			title, detail = "Searching your sources…", "Results appear as each source responds. You can switch screens while waiting."
		case len(r.rows) > 0:
			title, detail = "No results match these filters", "/ edit filters · clear the filter to show all results"
		case r.query != "":
			title, detail = "No results for this search", "Check the source status above, or press esc to edit your search."
		}
		if !r.filtering {
			b.WriteString("\n" + styleFg.Bold(true).Render(title) + "\n" + styleDim.Render(detail))
			return a.chrome("results", b.String(), hints(hint("esc", "search"), hint("/", "filters"), hint("?", "keys")))
		}
	}

	if r.grouped {
		b.WriteString(a.graphColumns(width) + "\n")
		graphH := a.graphRows()
		detail := a.bodyHeight() >= 14
		// Shrink the window to the rows that exist so the detail panel sits
		// right under the list instead of drifting to the bottom of a tall
		// terminal with a void in between.
		if n := len(r.navItems()); n < graphH {
			graphH = max(1, n)
		}
		b.WriteString(a.viewGraph(width, graphH))
		if detail {
			b.WriteString("\n")
			b.WriteString(a.graphDetail(width))
		}
		b.WriteString("\n")
	} else {
		lay := newResultsLayout(width)
		b.WriteString(styleFaint.Render(fmt.Sprintf("   %-*s %*s %*s %*s %*s  %s",
			lay.titleW, "title", lay.sizeW, "size", lay.seedW, "S", lay.leechW, "L", lay.resW, "res", "prov")) + "\n")

		b.WriteString(renderWindow(&r.win, len(r.visible), listH, width, func(vi int, selected bool) string {
			idx := r.visible[vi]
			row := r.rows[idx]
			sizeStr := fitPadLeft(row.res.Size, lay.sizeW)
			seedStr := padLeft(reportedCount(row.res.Seeders, row.res.KnownSeeders()), lay.seedW)
			leechStr := padLeft(reportedCount(row.res.Leechers, row.res.KnownLeechers()), lay.leechW)
			resStr := padLeft(row.tags.Resolution.String(), lay.resW)
			if selected {
				dot := "●"
				if row.res.Seeders == 0 {
					dot = "○"
				}
				return dot + " " + fitPadRight(row.res.Title, lay.titleW) + " " +
					sizeStr + " " + seedStr + " " + leechStr + " " + resStr + "  " +
					sourceTag(row.res, true)
			}
			line := healthDot(row.res.Seeders) + " " +
				r.renderTitle(idx, lay.titleW) + " " +
				sizeStr + " " +
				styleSeeders.Render(seedStr) + " " +
				styleLeechers.Render(leechStr) + " " +
				styleFaint.Render(resStr) + "  " +
				sourceTag(row.res, false)
			if row.noisy {
				line = styleFaint.Render(line)
			}
			return line
		}))
		b.WriteString("\n")
		if a.resultsDetailVisible() {
			b.WriteString(a.resultDetail(width))
			b.WriteString("\n")
		}
	}

	var help string
	switch {
	case r.filtering:
		help = r.filterIn.View()
		if r.filterErr != "" {
			help += "  " + styleErr.Render(r.filterErr)
		} else if r.filterHint != "" {
			help += "  " + styleFaint.Render(r.filterHint)
		} else {
			help += "  " + styleFaint.Render("try res:1080p  seeders:>20  size:<8gb  is:trusted")
		}
	case r.resolving:
		help = styleDim.Render("resolving magnet…")
	default:
		// Both hand-written hint rows are gone: the strip is generated from the
		// one keymap table now, so the grouped/flat split lives there. The
		// "smart filter" rename that landed with the filter syntax moved into
		// that table with them.
		help = a.keyStrip(a.helpBudget(width))
	}

	ctx := "results"
	if r.query != "" {
		ctx = "results · " + r.query
	}
	return a.chrome(ctx, b.String(), help)
}

// resultDetail turns the flat live list into a decision view: the highlighted
// row remains compact above, while the facts needed before Enter stay readable
// as providers continue to stream results around it.
func (a *App) resultDetail(width int) string {
	r := &a.results
	lines := []string{rule(width)}
	if r.win.cursor < 0 || r.win.cursor >= len(r.visible) {
		return strings.Join(append(lines, styleDim.Render("no result selected"), "", "", ""), "\n")
	}
	idx := r.visible[r.win.cursor]
	if idx < 0 || idx >= len(r.rows) {
		return strings.Join(append(lines, styleDim.Render("no result selected"), "", "", ""), "\n")
	}
	row := r.rows[idx]
	trust := styleFaint.Render("untrusted")
	if row.res.Trusted {
		trust = styleOK.Render("trusted")
	}
	quality := []string{}
	if resolution := row.tags.Resolution.String(); resolution != "" {
		quality = append(quality, resolution)
	}
	if source := row.tags.Source.String(); source != "" {
		quality = append(quality, source)
	}
	if row.tags.Codec != "" {
		quality = append(quality, row.tags.Codec)
	}
	noise := styleOK.Render("looks clean")
	reasons := row.noiseReasons
	if !row.computed {
		reasons = rank.NoiseReasons(r.query, row.res.Title, row.tags, row.res.Seeders, row.res.KnownSeeders())
	}
	if len(reasons) > 0 {
		noise = styleHealthMid.Render("check: " + strings.Join(reasons, ", "))
	}
	size := strings.TrimSpace(row.res.Size)
	if row.res.SizeBytes > 0 {
		size = humanBytes(row.res.SizeBytes)
	} else if size == "" {
		size = "size unknown"
	}
	tc := row.trackerCount
	if !row.computed {
		tc = row.res.TrackerCountFast()
	}
	lines = append(lines,
		styleFg.Render(truncate(row.res.Title, width)),
		truncate(fmt.Sprintf("%s  %s  %s  score %.1f", sourceCol(row.res, false), trust, strings.Join(quality, " · "), row.score), width),
		truncate(fmt.Sprintf("S %s   L %s   %s   %s", reportedCount(row.res.Seeders, row.res.KnownSeeders()), reportedCount(row.res.Leechers, row.res.KnownLeechers()), size, magnetCellCount(row.res, tc)), width),
		truncate(noise+styleFaint.Render(" · "+plural(tc, "tracker")), width),
		truncate(r.rankingReason(row), width),
	)
	return strings.Join(lines, "\n")
}

// renderTitle pads/truncates and highlights contiguous fuzzy-matched runes in
// a single pass without per-rune style allocations.
func (r *resultsModel) renderTitle(idx, width int) string {
	positions := r.matched[idx]
	if len(positions) == 0 {
		return fitPadRight(r.rows[idx].res.Title, width)
	}
	title := truncate(r.rows[idx].res.Title, width)
	pad := max(0, width-fastWidth(title))
	var b strings.Builder
	b.Grow(len(title) + pad + len(positions)*4)
	pi := 0
	runeIdx := 0
	inMatch := false
	segStart := 0
	for byteOff := range title {
		for pi < len(positions) && positions[pi] < runeIdx {
			pi++
		}
		isMatch := pi < len(positions) && positions[pi] == runeIdx
		if byteOff == 0 {
			inMatch = isMatch
		} else if isMatch != inMatch {
			if inMatch {
				b.WriteString(styleMatch.Render(title[segStart:byteOff]))
			} else {
				b.WriteString(title[segStart:byteOff])
			}
			segStart = byteOff
			inMatch = isMatch
		}
		runeIdx++
	}
	if segStart < len(title) {
		if inMatch {
			b.WriteString(styleMatch.Render(title[segStart:]))
		} else {
			b.WriteString(title[segStart:])
		}
	}
	if pad > 0 {
		b.WriteString(repeatSpace(pad))
	}
	return b.String()
}

func parseInfoHash20(hexHash string) ([20]byte, bool) {
	var out [20]byte
	if len(hexHash) != 40 {
		return out, false
	}
	n, err := hex.Decode(out[:], []byte(hexHash))
	return out, err == nil && n == 20
}

func (a *App) onSearchResultsClosed() tea.Cmd {
	return tea.Batch(a.startTrackerScrapeCmd(), a.prefetchTopResultsCmd(3))
}

func (a *App) startTrackerScrapeCmd() tea.Cmd {
	r := &a.results
	if testing.Testing() || a.cfg == nil || a.proxyEnabled() || r.scrapeStarted || len(r.rows) == 0 {
		return nil
	}
	hashes := make([][20]byte, 0, min(74, len(r.rows)))
	for i := range r.rows {
		if h, ok := parseInfoHash20(r.rows[i].hash); ok {
			hashes = append(hashes, h)
			if len(hashes) >= 74 {
				break
			}
		}
	}
	if len(hashes) == 0 {
		return nil
	}
	r.scrapeStarted = true
	searchID := r.searchID
	ctx := r.searchCtx
	if ctx == nil {
		ctx = a.lifecycleCtx()
	}
	return func() tea.Msg {
		res := provider.ScrapeTrackers(ctx, hashes, provider.DefaultScrapeTrackers)
		return trackerScrapeMsg{searchID: searchID, results: res}
	}
}

func (a *App) canPrefetchMetadata() bool {
	return !testing.Testing() && a.eng != nil && a.cfg != nil && !a.proxyEnabled() && a.cfg.MetadataCache.Enabled
}

func (a *App) selectedMagnet() string {
	r := &a.results
	if r.curated {
		if r.pickWin.cursor >= 0 && r.pickWin.cursor < len(r.picks) {
			it := r.picks[r.pickWin.cursor]
			if it.row >= 0 && it.row < len(r.rows) {
				return r.rows[it.row].res.Magnet
			}
		}
		return ""
	}
	if r.grouped {
		items := r.navItems()
		if it, ok := currentItem(items, r.gwin.cursor); ok {
			if res, ok := r.graphResultForItem(it); ok {
				return res.Magnet
			}
		}
		return ""
	}
	if r.win.cursor >= 0 && r.win.cursor < len(r.visible) {
		return r.rows[r.visible[r.win.cursor]].res.Magnet
	}
	return ""
}

func (a *App) maybeScheduleHoverPrefetch() tea.Cmd {
	if !a.canPrefetchMetadata() {
		return nil
	}
	magnet := a.selectedMagnet()
	if magnet == "" {
		return nil
	}
	r := &a.results
	if r.prefetched != nil && r.prefetched[magnet] {
		return nil
	}
	r.hoverSeq++
	seq := r.hoverSeq
	searchID := r.searchID
	return tea.Tick(200*time.Millisecond, func(time.Time) tea.Msg {
		return prefetchHoverMsg{searchID: searchID, seq: seq, magnet: magnet}
	})
}

func (a *App) prefetchTopResultsCmd(limit int) tea.Cmd {
	r := &a.results
	if !a.canPrefetchMetadata() || r.topPrefetched || limit <= 0 || len(r.visible) == 0 {
		return nil
	}
	if r.prefetched == nil {
		r.prefetched = make(map[string]bool)
	}
	magnets := make([]string, 0, limit)
	for _, idx := range r.visible {
		m := r.rows[idx].res.Magnet
		if m == "" || r.prefetched[m] {
			continue
		}
		r.prefetched[m] = true
		magnets = append(magnets, m)
		if len(magnets) >= limit {
			break
		}
	}
	if len(magnets) == 0 {
		return nil
	}
	r.topPrefetched = true
	ctx := r.searchCtx
	if ctx == nil {
		ctx = a.lifecycleCtx()
	}
	eng := a.eng
	return func() tea.Msg {
		for _, m := range magnets {
			if ctx.Err() != nil {
				break
			}
			eng.PrefetchMetadata(ctx, m)
		}
		return nil
	}
}

// statusLine leads with a clear result count, then per-provider chips. A
// provider that failed or is simply the wrong category is shown muted, not in
// alarming red - a search "works" as long as any source answered.
func (r *resultsModel) statusLine(agg *aggregator.Aggregator) string {
	providers := agg.Providers()
	chips := make([]string, 0, len(providers))
	failed := 0
	hidden := 0
	for _, p := range providers {
		name := provider.DisplayName(p)
		ev, ok := r.status[name]
		hidden += ev.Hidden
		var chip string
		switch {
		case !ok, ev.State == aggregator.StateSearching:
			chip = providerTag(name) + " " + styleDim.Render("…")
		case ev.State == aggregator.StateDone && ev.Count > 0:
			chip = providerTag(name) + " " + styleOK.Render(fmt.Sprintf("✓%d", ev.Count))
		case ev.State == aggregator.StateDone:
			chip = styleDim.Render(name + " ·0") // reachable, no matches - not an error
		case ev.State == aggregator.StateFailed && ev.Count > 0:
			chip = styleDim.Render(name + " partial")
		default:
			chip = styleDim.Render(name + " " + searchSourceFailure(ev.Err))
			failed++
		}
		chips = append(chips, chip)
	}

	// leading summary - make success obvious, only alarm on a true zero
	var head string
	switch n := len(r.rows); {
	case n > 0:
		if strings.TrimSpace(r.filterIn.Value()) != "" || r.pickPrefs.resolutions != 0 || r.pickPrefs.size != 0 {
			head = styleOK.Render(fmt.Sprintf("%d/%d results", len(r.visible), n))
		} else {
			head = styleOK.Render(fmt.Sprintf("%d results", n))
		}
	case r.searching:
		head = styleDim.Render("searching live…")
	case hidden > 0:
		head = styleDim.Render("no visible results")
	case failed > 0:
		head = styleErr.Render("no results - sources unavailable, try again")
	default:
		head = styleDim.Render("no results")
	}

	line := head
	if r.grouped && len(r.groups) > 0 {
		line += styleFaint.Render(fmt.Sprintf("  · %d groups", len(r.groups)))
	}
	if r.merged > 0 {
		line += styleFaint.Render(fmt.Sprintf("  · %d merged", r.merged))
	}
	if hidden > 0 {
		line += styleFaint.Render(fmt.Sprintf("  · %d hidden", hidden))
	}
	line += styleDim.Render("   ") + strings.Join(chips, styleDim.Render(" · "))
	if r.searching && len(r.rows) > 0 {
		line += styleBrand.Render("  · live")
	}
	return line
}
