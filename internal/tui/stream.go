package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/melqtx/tork/internal/engine"
	"github.com/melqtx/tork/internal/provider"
	"github.com/melqtx/tork/internal/state"
	"github.com/melqtx/tork/internal/stream"
)

type streamStartedMsg struct {
	server      *stream.Server
	hash        metainfo.Hash
	magnet      string
	name        string
	downloadDir string
	category    string
	excluded    []int
	player      string
	url         string
	err         error
}

// playResult starts streaming the chosen search result in a local video player
// (IINA, mpv, or VLC), resolving its magnet first when needed.
func (a *App) playResult(res provider.Result) tea.Cmd {
	if a.results.resolving {
		return nil
	}
	if res.Magnet != "" {
		return a.startStreamFromResult(res)
	}
	return a.startResolvePlay(res)
}

func (a *App) startResolvePlay(res provider.Result) tea.Cmd {
	resolver := a.findResolver(res.Provider)
	if resolver == nil {
		return a.showError(res.Provider + ": cannot resolve magnet")
	}
	a.results.resolving = true
	a.results.resolveYank = false
	a.results.resolveID++
	searchID := a.results.searchID
	resolveID := a.results.resolveID
	ctx, cancel := context.WithTimeout(a.lifecycleCtx(), a.cfg.SearchTimeout())
	a.results.resolveCancel = cancel
	return func() (msg tea.Msg) {
		defer cancel()
		defer guard(&msg, func(r any) tea.Msg {
			return magnetResolvedMsg{searchID: searchID, resolveID: resolveID, res: res, play: true, err: fmt.Errorf("resolve panicked: %v", r)}
		})
		magnet, err := resolver.ResolveMagnet(ctx, res)
		return magnetResolvedMsg{searchID: searchID, resolveID: resolveID, res: res, magnet: magnet, play: true, err: err}
	}
}

func (a *App) startStreamFromResult(res provider.Result) tea.Cmd {
	if a.eng == nil {
		return a.showError("torrent engine is not ready")
	}
	destination, err := a.cfg.ResolveDownloadDestination(res.Category)
	if err != nil {
		return a.showError(err.Error())
	}
	cfg := a.cfg
	eng := a.eng
	ctx := a.lifecycleCtx()
	magnet := res.Magnet
	title := res.Title
	prepareFolder := destination.DownloadDir != cfg.DownloadDir

	toastCmd := a.showToast("preparing stream…", toastOK, toastLong)
	streamCmd := func() (msg tea.Msg) {
		defer guard(&msg, func(r any) tea.Msg {
			return streamStartedMsg{name: title, err: fmt.Errorf("stream panicked: %v", r)}
		})
		if prepareFolder {
			if err := cfg.PrepareDownloadDestination(destination); err != nil {
				return streamStartedMsg{name: title, err: err}
			}
		}
		// Start in preview mode first so non-video files never grab pieces
		// before metadata arrives and we pick the target video + subtitle.
		h, owned, err := eng.AddForPreviewWithOptions(magnet, engine.AddOptions{
			DownloadDir: destination.DownloadDir,
			Preview:     true,
		})
		if err != nil {
			return streamStartedMsg{name: title, err: err}
		}
		resMsg := startStreamForHash(ctx, eng, cfg.Player, h, magnet, title, destination.DownloadDir, owned)
		resMsg.downloadDir = destination.DownloadDir
		resMsg.category = destination.Category
		return resMsg
	}
	return tea.Batch(toastCmd, streamCmd)
}

func (a *App) playDownload(it downloadItem) tea.Cmd {
	if a.eng == nil {
		return a.showError("torrent engine is not ready")
	}
	if it.State == engine.StateMissing {
		return a.showError("files missing — press r to relink before playing")
	}
	if strings.HasPrefix(it.Magnet, "http://") || strings.HasPrefix(it.Magnet, "https://") {
		return openDownload(it)
	}
	eng := a.eng
	cfg := a.cfg
	ctx := a.lifecycleCtx()
	var savedExcluded []int
	var savedSeed *bool
	if a.st != nil {
		if ent, ok := a.st.FindCopy(it.Magnet); ok {
			savedExcluded = ent.Excluded
			savedSeed = ent.Seed
		}
	}
	toastCmd := a.showToast("preparing stream…", toastOK, toastLong)
	streamCmd := func() (msg tea.Msg) {
		defer guard(&msg, func(r any) tea.Msg {
			return streamStartedMsg{name: it.Name, err: fmt.Errorf("stream panicked: %v", r)}
		})
		h := it.Hash
		if !it.Live {
			if it.Magnet == "" {
				return streamStartedMsg{name: it.Name, err: fmt.Errorf("download has no magnet link")}
			}
			var err error
			h, err = eng.AddWithOptions(it.Magnet, engine.AddOptions{
				DownloadDir: it.DownloadDir,
				Excluded:    savedExcluded,
				Seed:        savedSeed,
			})
			if err != nil {
				return streamStartedMsg{name: it.Name, err: err}
			}
		} else if it.State == engine.StatePaused && it.Progress() < 1 {
			_ = eng.Resume(h)
		}
		resMsg := startStreamForHash(ctx, eng, cfg.Player, h, it.Magnet, it.Name, it.DownloadDir, false)
		resMsg.downloadDir = it.DownloadDir
		resMsg.category = it.Category
		return resMsg
	}
	return tea.Batch(toastCmd, streamCmd)
}

func startStreamForHash(ctx context.Context, eng *engine.Engine, playerPref string, h metainfo.Hash, magnet, fallbackName, downloadDir string, streamOnly bool) streamStartedMsg {
	cleanupOwned := func() {
		if streamOnly {
			_ = eng.Remove(h, false)
		}
	}
	t, ok := eng.Torrent(h)
	if !ok {
		cleanupOwned()
		return streamStartedMsg{hash: h, magnet: magnet, name: fallbackName, err: fmt.Errorf("torrent not active")}
	}
	waitCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	select {
	case <-t.GotInfo():
	case <-waitCtx.Done():
		cleanupOwned()
		return streamStartedMsg{hash: h, magnet: magnet, name: fallbackName, err: fmt.Errorf("timed out waiting for torrent metadata")}
	}

	var excluded []int
	// If streaming only the video+sub, commit StartDownload FIRST so any folder
	// rebind finishes before stream.Start binds to the live *torrent.Torrent.
	if streamOnly {
		files := t.Files()
		vf, videoIdx := stream.PickVideoFile(files)
		if vf == nil {
			cleanupOwned()
			return streamStartedMsg{hash: h, magnet: magnet, name: fallbackName, err: fmt.Errorf("no playable video file found in torrent")}
		}
		_, subIdx := stream.PickSubtitleFile(files, vf)
		excluded = engine.NonVideoExcluded(t, videoIdx, subIdx)
		eng.StartDownload(h, excluded)
		// Re-fetch live handle in case StartDownload rebound storage dir.
		t, ok = eng.Torrent(h)
		if !ok {
			cleanupOwned()
			return streamStartedMsg{hash: h, magnet: magnet, name: fallbackName, err: fmt.Errorf("torrent not active after start")}
		}
		select {
		case <-t.GotInfo():
		case <-waitCtx.Done():
			cleanupOwned()
			return streamStartedMsg{hash: h, magnet: magnet, name: fallbackName, err: fmt.Errorf("timed out waiting for torrent metadata")}
		}
	}

	srv, err := stream.StartWithDir(t, downloadDir, streamOnly)
	if err != nil {
		cleanupOwned()
		return streamStartedMsg{hash: h, magnet: magnet, name: fallbackName, err: err}
	}

	title := srv.Title()
	if title == "" {
		title = fallbackName
	}
	cmd, playerName, launchErr := stream.LaunchPlayer(playerPref, srv.URL(), title, srv.SubtitleURL())
	if launchErr != nil {
		_ = srv.Close()
		cleanupOwned()
		return streamStartedMsg{hash: h, magnet: magnet, name: title, err: launchErr}
	}
	// Reap the player process asynchronously so it never becomes a zombie.
	go func() { _ = cmd.Wait() }()

	return streamStartedMsg{
		server:   srv,
		hash:     h,
		magnet:   magnet,
		name:     title,
		excluded: excluded,
		player:   playerName,
		url:      srv.URL(),
	}
}

func (a *App) onStreamStarted(msg streamStartedMsg) tea.Cmd {
	if msg.err != nil {
		return a.showError("play failed: " + msg.err.Error())
	}
	if a.activeStream != nil {
		_ = a.activeStream.Close()
	}
	a.activeStream = msg.server
	cmds := []tea.Cmd{
		a.showToast(fmt.Sprintf("playing in %s", msg.player), toastOK, toastLong),
	}
	if msg.magnet != "" && a.st != nil {
		if a.st.Find(msg.magnet) == nil {
			seed := a.cfg.SeedAfterComplete
			dlDir := msg.downloadDir
			if dlDir == "" {
				dlDir = a.cfg.DownloadDir
			}
			a.st.Upsert(state.Entry{
				Magnet:      msg.magnet,
				Name:        msg.name,
				Category:    msg.category,
				DownloadDir: dlDir,
				AddedAt:     time.Now().UTC(),
				Seed:        &seed,
				Excluded:    msg.excluded,
			})
			if saveCmd := a.saveStateAsync(); saveCmd != nil {
				cmds = append(cmds, saveCmd)
			}
		}
	}
	if a.eng != nil {
		a.downloads.snaps = a.eng.Snapshots()
	}
	a.refreshDownloadItems()
	if tick := a.ensureTick(); tick != nil {
		cmds = append(cmds, tick)
	}
	return tea.Batch(cmds...)
}
