// Package tui is the Bubble Tea front end: search input, live results list,
// and downloads dashboard.
package tui

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/melqtx/tork/internal/aggregator"
	"github.com/melqtx/tork/internal/config"
	"github.com/melqtx/tork/internal/engine"
	"github.com/melqtx/tork/internal/health"
	"github.com/melqtx/tork/internal/provider"
	"github.com/melqtx/tork/internal/state"
	"github.com/melqtx/tork/internal/stream"
)

type screen int

const (
	screenSearch screen = iota
	screenISOs
	screenResults
	screenPreview
	screenDownloads
	screenHealth
	screenSources
)

type App struct {
	cfg     *config.Config
	eng     *engine.Engine
	agg     *aggregator.Aggregator
	nextAgg *aggregator.Aggregator // saved source choices for the next search
	st      *state.State
	saver   *state.AsyncSaver
	health  *health.Store

	appCtx    context.Context
	appCancel context.CancelFunc
	detached  bool

	screen        screen
	downloadsFrom screen
	width         int
	height        int

	search     searchModel
	isos       isosModel
	results    resultsModel
	preview    previewModel
	downloads  downloadsModel
	compass    compassModel
	sources    sourcesModel
	proxy      proxyBadge
	proxyCheck proxyChecker
	startup    tea.Cmd // optional one-shot action requested on the command line

	errText         string
	errGen          uint64
	toast           toastState
	helpOffset      int
	showHelp        bool      // the `?` key card, drawn over whichever screen is active
	lastTickSave    time.Time // throttles progress-only state.json writes on the tick
	searchSeq       uint64    // generation for streamed searches; rejects late messages
	background      bool      // UI is attached to a persistent local session
	pendingAdds     int       // approved add commands not yet recorded in state
	clipboardOutput io.Writer // shared with the foreground renderer
	activeStream    *stream.Server
}

func New(cfg *config.Config, eng *engine.Engine, agg *aggregator.Aggregator, st *state.State, hs *health.Store) *App {
	appCtx, appCancel := context.WithCancel(context.Background())
	a := &App{
		cfg:       cfg,
		eng:       eng,
		agg:       agg,
		st:        st,
		health:    hs,
		appCtx:    appCtx,
		appCancel: appCancel,
		search:    newSearchModel(),
		isos:      newISOsModel(),
		results:   newResultsModel(cfg.Ranking),
		downloads: newDownloadsModel(),
	}
	if cfg != nil && !testing.Testing() {
		a.saver = state.NewAsyncSaver(cfg.StatePath(), 250*time.Millisecond)
	}
	if runtime := cfg.ProxyRuntime(); runtime != nil && runtime.Enabled() {
		a.proxy.state = proxyBadgeUnverified
	}
	a.results.curated = true
	a.restorePreferences()
	a.refreshDownloadItems()
	return a
}

func (a *App) proxyEnabled() bool {
	if a.cfg == nil {
		return false
	}
	rt := a.cfg.ProxyRuntime()
	return rt != nil && rt.Enabled()
}

func (a *App) quit() tea.Cmd {
	a.shutdown()
	return tea.Quit
}

func (a *App) lifecycleCtx() context.Context {
	if a.appCtx != nil {
		return a.appCtx
	}
	return context.Background()
}

// SetAttached implements session.AttachmentAware so detached background
// sessions drop idle polling and skip view projections.
func (a *App) SetAttached(attached bool) {
	wasDetached := a.detached
	a.detached = !attached
	if attached && wasDetached {
		a.downloads.itemsReady = false
	}
}

func (a *App) shutdown() {
	a.closeSourceEditor()
	a.preview.stopMetaWatch()
	if a.results.cancel != nil {
		a.results.cancel()
		a.results.cancel = nil
	}
	a.cancelResolve()
	if a.activeStream != nil {
		_ = a.activeStream.Close()
		a.activeStream = nil
	}
	if a.appCancel != nil {
		a.appCancel()
	}
	if a.saver != nil {
		_ = a.saver.Close()
	}
}

func prewarmProviderURLs(cfg *config.Config) []string {
	if cfg == nil {
		return nil
	}
	defaults := map[string]string{
		"knaben":           "https://api.knaben.org/v1",
		"yts":              "https://yts.mx",
		"nyaa":             "https://nyaa.si",
		"eztv":             "https://eztvx.to",
		"1337x":            "https://1337x.to",
		"x1337":            "https://1337x.to",
		"piratebay":        "https://apibay.org",
		"piratebay-movies": "https://apibay.org",
		"piratebay-tv":     "https://apibay.org",
		"rarbg":            "https://therarbg.to",
		"limetorrents":     "https://www.limetorrents.fun",
	}
	urls := make([]string, 0, len(cfg.Providers))
	for id, p := range cfg.Providers {
		if !p.Enabled {
			continue
		}
		if bases := p.BaseURLs(); len(bases) > 0 {
			urls = append(urls, bases[0])
			if id == "knaben" && (strings.Contains(bases[0], "knaben.org") || strings.Contains(bases[0], "knaben.eu")) {
				urls = append(urls, "https://api.knaben.org/v1")
			}
			if id == "eztv" && strings.Contains(bases[0], "eztv") {
				urls = append(urls, "https://api.tvmaze.com")
			}
		} else if p.SearchURL != "" {
			raw := strings.ReplaceAll(strings.ReplaceAll(p.SearchURL, "{query}", "test"), "%s", "test")
			urls = append(urls, raw)
		} else if u, ok := defaults[id]; ok {
			urls = append(urls, u)
		}
	}
	return urls
}

// ShowDownloads opens the app on the downloads screen (used after autopilot
// queues torrents so the user lands straight on progress).
func (a *App) ShowDownloads() { a.screen = screenDownloads }

func (a *App) SetClipboardOutput(out io.Writer) { a.clipboardOutput = out }

func (a *App) Init() tea.Cmd {
	// pick up torrents resumed from state.json at startup
	cmds := []tea.Cmd{a.search.input.Focus(), a.startDownloadPathCheck(true)}
	if a.eng != nil {
		if snaps := a.eng.Snapshots(); len(snaps) > 0 {
			a.downloads.snaps = snaps
			a.downloads.ticking = true
			cmds = append(cmds, tickCmd(a.tickInterval()))
		}
	}
	a.refreshDownloadItems()
	if proxyCmd := a.startProxyCheck(time.Now()); proxyCmd != nil {
		cmds = append(cmds, proxyCmd)
	}
	if !testing.Testing() && a.cfg != nil && !a.proxyEnabled() {
		if urls := prewarmProviderURLs(a.cfg); len(urls) > 0 {
			ctx := a.lifecycleCtx()
			cmds = append(cmds, func() tea.Msg {
				provider.PrewarmConnections(ctx, urls, nil)
				return nil
			})
		}
	}
	if a.startup != nil {
		cmds = append(cmds, a.startup)
		a.startup = nil
	}
	return tea.Batch(cmds...)
}

func (a *App) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		// viewDownloads re-derives the bar width from contentWidth every render
		a.width, a.height = msg.Width, msg.Height
		return a, nil

	case tea.KeyMsg:
		if a.downloads.bulk != nil {
			if msg.String() == "esc" {
				a.downloads.bulk.cancelled = true
			}
			return a, nil
		}
		if a.downloads.moving || a.downloads.bulk != nil {
			return a, nil
		}
		if msg.String() == "ctrl+c" {
			a.shutdown()
			return a, tea.Quit
		}
		if !a.navigationLocked() && !a.showHelp {
			switch msg.String() {
			case "f1":
				return a, a.navigate(screenSearch)
			case "f2":
				if a.results.query != "" {
					return a, a.navigate(screenResults)
				}
				return a, a.showToast("Search first to see results", toastOK, toastQuick)
			case "f3":
				return a, a.navigate(screenDownloads)
			case "f4":
				return a, a.navigate(screenSources)
			}
		}
		if a.screen == screenResults && a.results.pickPanel {
			return a.updatePickFilters(msg)
		}
		if msg.String() == "ctrl+d" && !a.navigationLocked() {
			return a, a.navigate(screenDownloads)
		}
		if a.showHelp {
			switch msg.String() {
			case "up", "down", "pgup", "pgdown":
				delta := 1
				if msg.String() == "pgup" || msg.String() == "pgdown" {
					delta = a.bodyHeight()
				}
				if msg.String() == "up" || msg.String() == "pgup" {
					delta = -delta
				}
				a.helpOffset = max(0, min(a.helpOffset+delta, max(0, len(a.helpLines())-a.bodyHeight())))
				return a, nil
			}
			// The card is a reference, not a mode: any key puts it away, so
			// there is no wrong guess at how to get out of it.
			a.showHelp = false
			return a, nil
		}
		if a.screen == screenResults && a.results.browser && !a.results.sourcePanel && !a.results.pickPanel && !a.results.filtering {
			if a.results.editSearch {
				return a.updateBrowseSearch(msg)
			}
			if msg.String() == "tab" || msg.String() == "shift+tab" {
				a.results.navFocused = !a.results.navFocused
				a.results.navCursor = a.results.category
				return a, nil
			}
			if a.results.navFocused && msg.String() != "?" {
				return a.updateBrowseNav(msg)
			}
		}
		switch msg.String() {
		case "?":
			if a.helpKeyAvailable() {
				a.showHelp = true
				a.helpOffset = 0
				return a, nil
			}
		case "tab", "shift+tab":
			if !a.navigationLocked() {
				if a.screen == screenSearch {
					return a, a.cycleHomeFocus(msg.String() == "shift+tab")
				}
				if a.screen == screenDownloads {
					return a, a.navigate(a.downloadsFrom)
				}
				return a, a.navigate(screenDownloads)
			}
		case "H":
			// The health screen is reachable from anywhere a capital letter is
			// not being typed, and is deliberately outside the tab cycle.
			if a.health != nil && !a.typing() && !a.navigationLocked() && a.screen != screenHealth {
				a.cancelResolve()
				return a, a.openHealth()
			}
		}

	case tickMsg:
		if a.eng != nil {
			a.downloads.snaps = a.eng.Snapshots()
		}
		saveCmd := a.syncCompletedToState()
		var pathCmd tea.Cmd
		if !a.detached {
			a.refreshDownloadItems()
			pathCmd = a.startDownloadPathCheck(false)
		}
		proxyCmd := a.startProxyCheck(time.Time(msg))
		if a.screen == screenPreview && !a.preview.ready {
			a.preview.refresh(a.eng)
		}
		if a.tickShouldContinue() {
			return a, tea.Batch(saveCmd, proxyCmd, pathCmd, tickCmd(a.tickInterval()))
		}
		a.downloads.ticking = false
		return a, tea.Batch(saveCmd, proxyCmd, pathCmd)

	case metaReadyMsg:
		if a.screen == screenPreview && !a.preview.ready {
			if msg.hash == a.preview.hash {
				a.preview.refresh(a.eng)
				if a.preview.ready {
					a.preview.stopMetaWatch()
					return a, nil
				}
			}
			if a.preview.metaCtx != nil && a.preview.metaCtx.Err() == nil && a.eng != nil {
				return a, waitForMetaReady(a.preview.metaCtx, a.eng.MetaReadyNotify())
			}
		}
		return a, nil

	case deleteDataDoneMsg:
		if msg.err != nil {
			return a, a.showError("delete data failed: " + msg.err.Error())
		}
		return a, nil

	case pathActionDoneMsg:
		return a, a.onPathActionDone(msg)

	case bulkTransferMsg:
		return a, a.onBulkTransfer(msg)

	case categoryMovedMsg:
		return a, a.onCategoryMoved(msg)

	case torrentAddedMsg:
		return a, a.onTorrentAdded(msg)

	case previewReadyMsg:
		return a, a.onPreviewReady(msg)
	case previewCategoryChangedMsg:
		return a, a.onPreviewCategoryChanged(msg)
	case categorySavedMsg:
		return a, a.onCategorySaved(msg)

	case organizationSavedMsg:
		return a, a.onOrganizationSaved(msg)

	case resultMsg, resultsClosedMsg, statusMsg, statusClosedMsg, magnetResolvedMsg, trackerScrapeMsg, prefetchHoverMsg:
		// Search streams keep progressing even while the user checks downloads or
		// the ISO shelf. updateResults only changes the visible screen when a
		// selected action completes, so processing these globally is safe.
		return a.updateResults(msg)

	case clearErrMsg:
		if msg.gen == a.errGen {
			a.errText = ""
		}
		return a, nil

	case downloadPathsMsg:
		a.onDownloadPaths(msg)
		return a, nil

	case revealDownloadMsg:
		if msg.err != nil {
			return a, a.showError(msg.err.Error())
		}
		return a, nil

	case yankDoneMsg:
		if msg.err != nil {
			return a, a.showError(msg.err.Error())
		}
		return a, a.showToast("yanked "+msg.what, toastOK, toastQuick)

	case clearToastMsg:
		if msg.gen == a.toast.gen {
			a.toast.text = ""
		}
		return a, nil

	case sourceDraftCheckedMsg:
		return a, a.onSourceDraftChecked(msg)
	case sourceConfigSavedMsg:
		return a, a.onSourceConfigSaved(msg)
	case sourceSavedMsg:
		return a, a.onSourceSaved(msg)
	case sourceCheckedMsg:
		a.onSourceChecked(msg)
		return a, nil

	case healthDoneMsg:
		return a, a.onHealthDone(msg)

	case verifyDoneMsg:
		return a, a.onVerifyDone(msg)

	case streamStartedMsg:
		return a, a.onStreamStarted(msg)

	case proxyCheckMsg:
		a.onProxyCheck(msg)
		return a, nil
	}

	switch a.screen {
	case screenSearch:
		return a.updateSearch(msg)
	case screenISOs:
		return a.updateISOs(msg)
	case screenResults:
		return a.updateResults(msg)
	case screenPreview:
		return a.updatePreview(msg)
	case screenSources:
		return a.updateSources(msg)
	case screenHealth:
		return a.updateHealth(msg)
	default:
		return a.updateDownloads(msg)
	}
}

func (a *App) View() string {
	if a.showHelp {
		return a.viewHelp()
	}
	switch a.screen {
	case screenSearch:
		return a.viewSearch()
	case screenISOs:
		return a.viewISOs()
	case screenResults:
		return a.viewResults()
	case screenPreview:
		return a.viewPreview()
	case screenSources:
		return a.viewSources()
	case screenHealth:
		return a.viewHealth()
	default:
		return a.viewDownloads()
	}
}

// tickShouldContinue keeps the stats tick armed while there is something to
// watch: active downloads or a preview still awaiting metadata.
func (a *App) tickShouldContinue() bool {
	if a.screen == screenPreview && !a.preview.ready {
		return true
	}
	for _, s := range a.downloads.snaps {
		switch s.State {
		case engine.StateFetchingMeta, engine.StatePreviewing, engine.StateDownloading, engine.StateSeeding, engine.StateVerifying:
			return true
		}
	}
	return false
}

// ensureTick starts the tick loop if it isn't already running.
func (a *App) ensureTick() tea.Cmd {
	if a.downloads.ticking {
		return nil
	}
	a.downloads.ticking = true
	return tickCmd(a.tickInterval())
}

// tickInterval keeps the dashboard fluid without sampling every torrent four
// times a second. Detached sessions drop to 10s, seeding-only sessions drop to
// 5s, and active downloads render at 500ms while visible.
func (a *App) tickInterval() time.Duration {
	if a.detached {
		return 10 * time.Second
	}
	if a.screen == screenPreview && !a.preview.ready {
		return 500 * time.Millisecond
	}
	hasActive := false
	hasSeeding := false
	for _, s := range a.downloads.snaps {
		switch s.State {
		case engine.StateFetchingMeta, engine.StatePreviewing, engine.StateDownloading, engine.StateVerifying:
			hasActive = true
		case engine.StateSeeding:
			hasSeeding = true
		}
	}
	if !hasActive && hasSeeding {
		return 5 * time.Second
	}
	if a.screen == screenDownloads {
		return 500 * time.Millisecond
	}
	return 1500 * time.Millisecond
}

// onPreviewReady opens the preview screen once the metadata torrent is added.
func (a *App) onPreviewReady(msg previewReadyMsg) tea.Cmd {
	if msg.err != nil {
		return a.showError("preview failed: " + msg.err.Error())
	}
	a.preview.stopMetaWatch()
	a.preview = newPreviewModel(msg.hash, msg.magnet, msg.name, msg.from, msg.owned)
	a.preview.category, a.preview.categorySource = msg.category, msg.categorySource
	if !msg.owned && a.st != nil && a.eng != nil {
		if snap, ok := a.eng.Snapshot(msg.hash); ok {
			if entry := a.findDownloadEntry(snap.Magnet); entry != nil {
				a.preview.category, a.preview.categorySource = entry.Category, entry.CategorySource
			}
		}
	}
	a.screen = screenPreview
	a.preview.refresh(a.eng) // metadata may already be cached
	if !a.preview.ready && a.eng != nil {
		ctx, cancel := context.WithCancel(a.lifecycleCtx())
		a.preview.metaCtx = ctx
		a.preview.metaCancel = cancel
		return tea.Batch(a.ensureTick(), waitForMetaReady(ctx, a.eng.MetaReadyNotify()))
	}
	if a.tickShouldContinue() {
		return a.ensureTick()
	}
	return nil
}

// typing reports whether a text input currently owns the keyboard, so global
// single-letter shortcuts must stay inert.
func (a *App) typing() bool {
	return (a.screen == screenSources && (a.sources.editor != nil || a.sources.catalog != nil)) ||
		(a.screen == screenPreview && a.preview.categories != nil && a.preview.categories.editor != nil) ||
		(a.screen == screenSearch && !a.search.menuFocused) ||
		(a.screen == screenResults && (a.results.filtering || a.results.editSearch)) ||
		a.downloads.prompt.action != pathActionNone
}

func (a *App) navigationLocked() bool {
	return (a.screen == screenSources && (a.sources.editor != nil || a.sources.catalog != nil || a.sources.removing != "")) ||
		(a.screen == screenResults && a.results.pickPanel) || a.screen == screenPreview || (a.screen == screenDownloads &&
		(a.downloads.prompt.action != pathActionNone || a.downloads.confirmRemove != nil ||
			a.downloads.categoryMenu != nil || a.downloads.categoryMove != nil || a.downloads.organizationPlan != nil || a.downloads.bulk != nil))
}

func (a *App) focusSearch() tea.Cmd {
	a.search.menuFocused = false
	return a.search.input.Focus()
}

func (a *App) navigate(target screen) tea.Cmd {
	a.results.editSearch = false
	a.cancelResolve()
	a.showHelp = false
	a.search.input.Blur()
	if target == screenDownloads && a.screen != screenDownloads {
		a.downloadsFrom = a.screen
	}
	a.screen = target
	if target == screenSearch {
		return a.focusSearch()
	}
	if target == screenDownloads {
		return a.startDownloadPathCheck(false)
	}
	if target == screenSources {
		a.invalidateSourceCache()
		return a.checkEnabledSources(false)
	}
	return nil
}

// onTorrentAdded records the new download in state.json and confirms it with a
// toast, starting the stats tick if idle. It deliberately stays on the current
// screen: queuing used to jump to the downloads list, which made grabbing three
// things off one search a round trip through three screens. The header's
// activity chip is what keeps the new download visible from wherever you are.
func (a *App) onTorrentAdded(msg torrentAddedMsg) tea.Cmd {
	if a.pendingAdds > 0 {
		a.pendingAdds--
	}
	a.isos.resolving = false
	if msg.err != nil {
		return a.showError("add failed: " + msg.err.Error())
	}
	entry := state.Entry{
		Magnet:            msg.magnet,
		Name:              msg.name,
		Category:          msg.category,
		CategorySource:    msg.categorySource,
		SHA256:            msg.sha256,
		ChecksumAlgorithm: string(msg.checksum.Algorithm),
		Checksum:          msg.checksum.Hex,
		ExpectedSize:      msg.expectedSize,
		LockToOrigin:      msg.lockToOrigin,
		AddedAt:           time.Now().UTC(),
		DownloadDir:       a.cfg.DownloadDir,
		Seed:              state.Bool(a.cfg.SeedAfterComplete),
	}
	if strings.HasPrefix(msg.magnet, "http://") || strings.HasPrefix(msg.magnet, "https://") {
		entry.Seed = state.Bool(false)
	}
	if snap, ok := a.eng.Snapshot(msg.hash); ok {
		if existing := a.findDownloadEntry(snap.Magnet); existing != nil {
			entry = *existing
		}
		entry.Paused = snap.State == engine.StatePaused
		applySnapshotToEntry(&entry, snap)
	}
	a.st.Upsert(entry)
	a.downloads.snaps = a.eng.Snapshots()
	a.refreshDownloadItems()
	return tea.Batch(
		a.saveState(),
		a.ensureTick(),
		a.startProxyCheck(time.Now()),
		a.showToast(queuedToast(entry.Name), toastOK, toastQuick),
	)
}

// helpKeyAvailable keeps `?` inert while a text field owns the keyboard, with
// one exception: an empty home search box, because the front page is exactly
// where someone goes looking for the key list. Type anything and `?` is a
// literal question mark again.
func (a *App) helpKeyAvailable() bool {
	if a.screen == screenSearch {
		return a.search.menuFocused || strings.TrimSpace(a.search.input.Value()) == ""
	}
	return !a.typing()
}

// syncCompletedToState marks finished torrents done in state.json and keeps
// progress bookkeeping current. Transitions (name/path/seed/done) are persisted
// immediately; progress-only churn (bytes ticking up) is written at most once
// every 5s so a busy download doesn't hammer the disk from inside Update.
func (a *App) syncCompletedToState() tea.Cmd {
	if a.downloads.moving || a.downloads.bulk != nil {
		return nil
	}
	saveNow, progressed := false, false
	for _, s := range a.downloads.snaps {
		if e := a.st.Find(s.Magnet); e != nil {
			meta, prog := applySnapshotToEntry(e, s)
			saveNow = saveNow || meta
			progressed = progressed || prog
		}
		if s.State == engine.StateSeeding || s.State == engine.StateDone {
			if e := a.st.Find(s.Magnet); e != nil && !e.Done {
				e.Done = true
				now := time.Now().UTC()
				e.CompletedAt = &now
				saveNow = true
			}
		}
	}
	switch {
	case saveNow:
	case progressed && time.Since(a.lastTickSave) >= 5*time.Second:
	default:
		return nil
	}
	a.lastTickSave = time.Now()
	return a.saveState()
}

// applySnapshotToEntry copies live snapshot fields onto a state entry, reporting
// whether a meta field (name/dir/path/seed) or only progress bytes changed.
func applySnapshotToEntry(e *state.Entry, s engine.Snapshot) (meta, progress bool) {
	if s.Name != "" && s.Name != "?" && e.Name != s.Name {
		e.Name = s.Name
		meta = true
	}
	if s.DownloadDir != "" && e.DownloadDir != s.DownloadDir {
		e.DownloadDir = s.DownloadDir
		meta = true
	}
	if s.DataPath != "" && e.DataPath != s.DataPath {
		e.DataPath = s.DataPath
		meta = true
	}
	if e.NeedsRelink && s.DataPath != "" {
		e.NeedsRelink = false
		meta = true
	}
	if e.Seed == nil || *e.Seed != s.Seed {
		e.Seed = state.Bool(s.Seed)
		meta = true
	}
	if e.BytesCompleted != s.BytesCompleted {
		e.BytesCompleted = s.BytesCompleted
		progress = true
	}
	if e.Length != s.Length {
		e.Length = s.Length
		progress = true
	}
	return meta, progress
}

func (a *App) saveState() tea.Cmd {
	return a.saveStateAsync()
}

func (a *App) saveStateAsync() tea.Cmd {
	if a.downloads.moving || a.downloads.bulk != nil {
		return nil
	}
	if a.st == nil || a.cfg == nil {
		return nil
	}
	if a.saver != nil {
		a.saver.Schedule(a.st)
		if err := a.saver.LastError(); err != nil {
			return a.showError("save failed: " + err.Error())
		}
		return nil
	}
	return a.saveStateSync()
}

func (a *App) saveStateSync() tea.Cmd {
	if a.downloads.moving || a.downloads.bulk != nil {
		return nil
	}
	if a.st == nil || a.cfg == nil {
		return nil
	}
	if a.saver != nil {
		if err := a.saver.SaveNow(a.st); err != nil {
			return a.showError("save failed: " + err.Error())
		}
		return nil
	}
	if err := a.st.Save(a.cfg.StatePath()); err != nil {
		return a.showError("save failed: " + err.Error())
	}
	return nil
}

// showError replaces the footer error and returns a generation-aware timer.
// Without the generation, a timer belonging to an older error can erase a new
// failure almost immediately.
func (a *App) showError(text string) tea.Cmd {
	a.errText = text
	a.errGen++
	return clearErrCmd(a.errGen)
}
