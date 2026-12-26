package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/anacrolix/torrent/metainfo"

	"github.com/melqtx/tork/internal/aggregator"
	"github.com/melqtx/tork/internal/config"
	"github.com/melqtx/tork/internal/engine"
	"github.com/melqtx/tork/internal/filemove"
	"github.com/melqtx/tork/internal/intake"
	"github.com/melqtx/tork/internal/provider"
	"github.com/melqtx/tork/internal/rank"
	"github.com/melqtx/tork/internal/session"
	"github.com/melqtx/tork/internal/state"
	"github.com/melqtx/tork/internal/stream"
	"github.com/melqtx/tork/internal/webui"
)

// buildDaemonAPI wires the running background session's engine and state to
// api.sock so CLI commands (status --json, add, pause, resume, limits, play)
// seamlessly share the single active engine without lock collisions.
func buildDaemonAPI(cfg *config.Config, eng *engine.Engine, st *state.State) (session.APIHandlers, func(), func() bool) {
	type activePlayState struct {
		id         string
		phase      string // finding_files, reading_video, buffering, ready, error
		errMsg     string
		hash       metainfo.Hash
		title      string
		magnet     string
		dlDir      string
		category   string
		streamOnly bool
		srv        *stream.Server
		cancel     context.CancelFunc
	}

	var stateMu sync.Mutex

	var streamMu sync.Mutex
	var playSeq uint64
	var curPlay *activePlayState

	var webMu sync.Mutex
	var webSrv *webui.Server
	var webLAN bool
	var webAddr string

	closeStream := func() {
		webMu.Lock()
		if webSrv != nil {
			_ = webSrv.Close()
			webSrv = nil
		}
		webMu.Unlock()
		streamMu.Lock()
		if curPlay != nil {
			if curPlay.cancel != nil {
				curPlay.cancel()
			}
			if curPlay.srv != nil {
				_ = curPlay.srv.Close()
			}
			curPlay = nil
		}
		streamMu.Unlock()
	}

	buildPlayResponseLocked := func(p *activePlayState) session.APIPlayResponse {
		resp := session.APIPlayResponse{
			ID:        p.id,
			Phase:     p.phase,
			Error:     p.errMsg,
			Title:     p.title,
			HasFFmpeg: stream.FindFFmpeg() != "",
		}
		if !p.hash.IsZero() {
			resp.InfoHash = p.hash.HexString()
			if snap, ok := eng.Snapshot(p.hash); ok {
				if resp.Title == "" || resp.Title == "?" {
					resp.Title = snap.Name
				}
				resp.PeersActive = snap.PeersActive
				resp.PeersTotal = snap.PeersTotal
				resp.SpeedBps = snap.SpeedBps
				resp.BytesCompleted = snap.BytesCompleted
				if resp.Size == 0 {
					resp.Size = snap.Length
				}
			}
		}
		if p.srv != nil {
			resp.URL = p.srv.URL()
			resp.RemuxURL = p.srv.RemuxURL()
			resp.SubtitleURL = p.srv.SubtitleURL()
			resp.VTTURL = p.srv.WebVTTURL()
			resp.File = p.srv.VideoFile().DisplayPath()
			resp.Size = p.srv.VideoFile().Length()
			resp.NeedsRemux = p.srv.NeedsRemux()
			resp.HasFFmpeg = p.srv.HasFFmpeg()
			if resp.Title == "" {
				resp.Title = p.srv.Title()
			}
		}
		return resp
	}

	matchHashes := func(prefix string) []metainfo.Hash {
		prefix = strings.ToLower(strings.TrimSpace(prefix))
		if prefix == "" {
			return nil
		}
		snaps := eng.Snapshots()
		var out []metainfo.Hash
		for _, s := range snaps {
			if prefix == "all" || prefix == "*" || strings.HasPrefix(strings.ToLower(s.Hash.HexString()), prefix) {
				out = append(out, s.Hash)
			}
		}
		return out
	}

	isHexPrefix := func(s string) bool {
		if len(s) < 4 || len(s) > 40 {
			return false
		}
		for i := 0; i < len(s); i++ {
			c := s[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
		return true
	}

	preparePlay := func(pCtx context.Context, p *activePlayState, req session.APIPlayRequest) error {
		raw := strings.TrimSpace(req.Target)
		dlDir := expandCLIPath(req.DownloadDir)
		if dlDir == "" {
			dest, err := cfg.ResolveDownloadDestination(req.Category)
			if err == nil {
				if dest.DownloadDir != cfg.DownloadDir {
					_ = cfg.PrepareDownloadDestination(dest)
				}
				dlDir = dest.DownloadDir
			} else {
				dlDir = cfg.DownloadDir
			}
		}

		var (
			h          metainfo.Hash
			title      = strings.TrimSpace(req.Title)
			magnet     string
			streamOnly = true
			err        error
		)

		if isHexPrefix(raw) {
			if hashes := matchHashes(raw); len(hashes) == 1 {
				h = hashes[0]
				streamOnly = false
				if snap, ok := eng.Snapshot(h); ok {
					if title == "" {
						title = snap.Name
					}
					magnet = snap.Magnet
					if snap.DownloadDir != "" {
						dlDir = snap.DownloadDir
					}
					if snap.State == engine.StatePaused && snap.Progress() < 1 {
						_ = eng.Resume(h)
					}
				}
			}
		}
		if h == (metainfo.Hash{}) {
			if target, ok, detErr := intake.DetectCLI(raw); detErr == nil && ok {
				if title == "" {
					title = target.Name
				}
				switch target.Kind {
				case intake.Magnet, intake.InfoHash:
					magnet = target.Value
					var owned bool
					h, owned, err = eng.AddForPreviewWithOptions(magnet, engine.AddOptions{DownloadDir: dlDir, Preview: true})
					streamOnly = owned
				case intake.TorrentFile:
					var owned bool
					var name string
					h, name, magnet, owned, err = eng.AddTorrentFileForPreview(target.Value)
					if title == "" {
						title = name
					}
					streamOnly = owned
				case intake.TorrentURL:
					var name string
					h, name, magnet, err = eng.AddTorrentURLWithOptions(pCtx, target.Value, engine.AddOptions{DownloadDir: dlDir})
					if title == "" {
						title = name
					}
					streamOnly = false
				}
				if err != nil {
					return err
				}
			} else {
				res, pickErr := pickPlayableResult(pCtx, cfg, raw)
				if pickErr != nil {
					return pickErr
				}
				if title == "" {
					title = res.Title
				}
				magnet = res.Magnet
				var owned bool
				h, owned, err = eng.AddForPreviewWithOptions(magnet, engine.AddOptions{DownloadDir: dlDir, Preview: true})
				streamOnly = owned
				if err != nil {
					return err
				}
			}
		}

		streamMu.Lock()
		p.hash = h
		p.magnet = magnet
		p.dlDir = dlDir
		p.category = req.Category
		p.streamOnly = streamOnly
		if title != "" {
			p.title = title
		}
		streamMu.Unlock()

		t, ok := eng.Torrent(h)
		if !ok {
			return errors.New("torrent not active")
		}
		if err := waitTorrentInfo(pCtx, t, 90*time.Second); err != nil {
			return err
		}

		streamMu.Lock()
		p.phase = "reading_video"
		streamMu.Unlock()

		// Pick video/sub and call StartDownload BEFORE stream.Start so any folder
		// rebind finishes first and stream.Server holds the live *torrent.Torrent.
		if streamOnly {
			files := t.Files()
			vf, vIdx := stream.PickVideoFile(files)
			if vf == nil {
				return errors.New("no playable video file found in torrent")
			}
			_, sIdx := stream.PickSubtitleFile(files, vf)
			eng.StartDownload(h, engine.NonVideoExcluded(t, vIdx, sIdx))
			t, ok = eng.Torrent(h)
			if !ok {
				return errors.New("torrent not active after starting download")
			}
			if err := waitTorrentInfo(pCtx, t, 15*time.Second); err != nil {
				return err
			}
		}

		srv, err := stream.StartWithDir(t, dlDir, streamOnly)
		if err != nil {
			return err
		}

		streamMu.Lock()
		if pCtx.Err() != nil {
			streamMu.Unlock()
			_ = srv.Close()
			return pCtx.Err()
		}
		p.srv = srv
		p.phase = "buffering"
		if p.title == "" {
			p.title = srv.Title()
		}
		streamMu.Unlock()

		if magnet != "" {
			stateMu.Lock()
			if st.Find(magnet) == nil {
				seed := cfg.SeedAfterComplete
				st.Upsert(state.Entry{Magnet: magnet, Name: p.title, Category: req.Category, DownloadDir: dlDir, Seed: &seed})
				_ = st.Save(cfg.StatePath())
			}
			stateMu.Unlock()
		}

		// Wait briefly (up to 4s) for the first video piece to land so playback
		// starts on the very first frame; don't block forever on slow swarms.
		bufDeadline := time.NewTimer(4 * time.Second)
		poll := time.NewTicker(150 * time.Millisecond)
		defer bufDeadline.Stop()
		defer poll.Stop()
		for !srv.HeadReady() {
			select {
			case <-pCtx.Done():
				return pCtx.Err()
			case <-bufDeadline.C:
				goto ready
			case <-poll.C:
			}
		}
	ready:
		streamMu.Lock()
		if pCtx.Err() == nil {
			p.phase = "ready"
		}
		streamMu.Unlock()
		return nil
	}

	handlers := session.APIHandlers{
		Status: func() session.APIStatus {
			dlLim, ulLim := eng.Limits()
			snaps := eng.Snapshots()
			items := make([]session.APIDownload, 0, len(snaps))
			stateMu.Lock()
			for _, s := range snaps {
				cat := ""
				if ent, ok := st.FindCopy(s.Magnet); ok {
					cat = ent.Category
				}
				items = append(items, session.APIDownload{
					Hash:           s.Hash.HexString(),
					Name:           s.Name,
					Magnet:         s.Magnet,
					Category:       cat,
					DownloadDir:    s.DownloadDir,
					DataPath:       s.DataPath,
					State:          s.State.String(),
					Progress:       s.Progress(),
					BytesCompleted: s.BytesCompleted,
					Length:         s.Length,
					SpeedBps:       s.SpeedBps,
					UploadSpeedBps: s.UploadSpeedBps,
					PeersActive:    s.PeersActive,
					PeersTotal:     s.PeersTotal,
					Seeders:        s.Seeders,
					Seed:           s.Seed,
				})
			}
			stateMu.Unlock()
			enabledSources := 0
			for _, p := range cfg.Providers {
				if p.Enabled {
					enabledSources++
				}
			}
			webMu.Lock()
			wURL := ""
			if webSrv != nil {
				wURL = webSrv.URL()
			}
			webMu.Unlock()
			return session.APIStatus{
				PID:            os.Getpid(),
				DownloadDir:    cfg.DownloadDir,
				WebURL:         wURL,
				SourcesEnabled: enabledSources,
				DownloadLimit:  dlLim,
				UploadLimit:    ulLim,
				Downloads:      items,
			}
		},
		Add: func(ctx context.Context, req session.APIAddRequest) (session.APIAddResponse, error) {
			target, ok, err := intake.DetectCLI(strings.TrimSpace(req.Target))
			if err != nil {
				return session.APIAddResponse{}, err
			}
			if !ok {
				return session.APIAddResponse{}, errors.New("expected a magnet link, infohash, torrent URL, or local .torrent file")
			}
			dlDir := expandCLIPath(req.DownloadDir)
			if dlDir == "" {
				dest, err := cfg.ResolveDownloadDestination(req.Category)
				if err != nil {
					return session.APIAddResponse{}, err
				}
				if dest.DownloadDir != cfg.DownloadDir {
					_ = cfg.PrepareDownloadDestination(dest)
				}
				dlDir = dest.DownloadDir
			}
			var (
				h      metainfo.Hash
				name   string
				magnet string
			)
			switch target.Kind {
			case intake.Magnet, intake.InfoHash:
				magnet = target.Value
				name = target.Name
				h, err = eng.AddWithOptions(magnet, engine.AddOptions{DownloadDir: dlDir})
			case intake.TorrentFile:
				h, name, magnet, _, err = eng.AddTorrentFileForPreview(target.Value)
				if err == nil {
					eng.StartDownload(h, nil)
				}
			case intake.TorrentURL:
				h, name, magnet, err = eng.AddTorrentURLWithOptions(ctx, target.Value, engine.AddOptions{DownloadDir: dlDir})
			default:
				return session.APIAddResponse{}, errors.New("unsupported torrent input")
			}
			if err != nil {
				return session.APIAddResponse{}, err
			}
			if name == "" {
				if snap, ok := eng.Snapshot(h); ok {
					name = snap.Name
				}
			}
			if magnet != "" {
				seed := cfg.SeedAfterComplete
				stateMu.Lock()
				st.Upsert(state.Entry{
					Magnet:      magnet,
					Name:        name,
					Category:    req.Category,
					DownloadDir: dlDir,
					Seed:        &seed,
				})
				_ = st.Save(cfg.StatePath())
				stateMu.Unlock()
			}
			return session.APIAddResponse{Hash: h.HexString(), Name: name}, nil
		},
		Pause: func(req session.APIActionRequest) (session.APIActionResponse, error) {
			hashes := matchHashes(req.Hash)
			if len(hashes) == 0 {
				return session.APIActionResponse{}, fmt.Errorf("no download matches %q", req.Hash)
			}
			count := 0
			for _, h := range hashes {
				if err := eng.Pause(h); err == nil {
					count++
				}
			}
			return session.APIActionResponse{Affected: count}, nil
		},
		Resume: func(req session.APIActionRequest) (session.APIActionResponse, error) {
			hashes := matchHashes(req.Hash)
			if len(hashes) == 0 {
				return session.APIActionResponse{}, fmt.Errorf("no download matches %q", req.Hash)
			}
			count := 0
			for _, h := range hashes {
				if err := eng.Resume(h); err == nil {
					count++
				}
			}
			return session.APIActionResponse{Affected: count}, nil
		},
		Remove: func(req session.APIActionRequest) (session.APIActionResponse, error) {
			hashes := matchHashes(req.Hash)
			if err := validateRemoval(req.Hash, len(hashes)); err != nil {
				return session.APIActionResponse{}, err
			}
			count := 0
			for _, h := range hashes {
				snap, ok := eng.Snapshot(h)
				if !ok {
					continue
				}
				if err := eng.Remove(h, false); err != nil {
					return session.APIActionResponse{Affected: count}, err
				}
				// Stop active stream server if its backing torrent was just removed.
				streamMu.Lock()
				if curPlay != nil && curPlay.hash == h {
					if curPlay.cancel != nil {
						curPlay.cancel()
					}
					if curPlay.srv != nil {
						_ = curPlay.srv.Close()
						curPlay.srv = nil
					}
					curPlay = nil
				}
				streamMu.Unlock()
				if req.DeleteData && snap.DataPath != "" {
					_, _ = filemove.MoveToTrash(snap.DataPath)
				}
				if snap.Magnet != "" {
					stateMu.Lock()
					st.Remove(snap.Magnet)
					stateMu.Unlock()
				}
				count++
			}
			stateMu.Lock()
			_ = st.Save(cfg.StatePath())
			stateMu.Unlock()
			return session.APIActionResponse{Affected: count}, nil
		},
		Limits: func(req session.APILimitsRequest) (session.APILimitsResponse, error) {
			dl, ul := eng.Limits()
			if req.DownloadBps != nil {
				dl = *req.DownloadBps
			}
			if req.UploadBps != nil {
				ul = *req.UploadBps
			}
			eng.SetLimits(dl, ul)
			dl, ul = eng.Limits()
			return session.APILimitsResponse{DownloadBps: dl, UploadBps: ul}, nil
		},
		Play: func(ctx context.Context, req session.APIPlayRequest) (session.APIPlayResponse, error) {
			pCtx, cancel := context.WithCancel(context.Background())

			streamMu.Lock()
			if curPlay != nil {
				if curPlay.cancel != nil {
					curPlay.cancel()
				}
				if curPlay.srv != nil {
					_ = curPlay.srv.Close()
				}
			}
			playSeq++
			p := &activePlayState{
				id:     fmt.Sprintf("p%d", playSeq),
				phase:  "finding_files",
				title:  strings.TrimSpace(req.Title),
				cancel: cancel,
			}
			curPlay = p
			initial := buildPlayResponseLocked(p)
			streamMu.Unlock()

			if req.Async {
				done := make(chan error, 1)
				go func() {
					err := preparePlay(pCtx, p, req)
					if err != nil && pCtx.Err() == nil {
						streamMu.Lock()
						p.phase = "error"
						p.errMsg = err.Error()
						streamMu.Unlock()
					}
					done <- err
				}()
				// Fast path: if the torrent is already on disk / ready within
				// 120ms, return phase="ready" immediately with zero poll delay.
				select {
				case <-done:
					streamMu.Lock()
					resp := buildPlayResponseLocked(p)
					streamMu.Unlock()
					return resp, nil
				case <-time.After(120 * time.Millisecond):
					return initial, nil
				}
			}

			// Synchronous path (used by `tork play` CLI).
			done := make(chan error, 1)
			go func() { done <- preparePlay(pCtx, p, req) }()
			select {
			case <-ctx.Done():
				cancel()
				return session.APIPlayResponse{}, ctx.Err()
			case err := <-done:
				if err != nil {
					streamMu.Lock()
					p.phase = "error"
					p.errMsg = err.Error()
					streamMu.Unlock()
					return session.APIPlayResponse{}, err
				}
				streamMu.Lock()
				resp := buildPlayResponseLocked(p)
				streamMu.Unlock()
				return resp, nil
			}
		},
		PlayStatus: func(id string) (session.APIPlayResponse, error) {
			streamMu.Lock()
			defer streamMu.Unlock()
			if curPlay == nil {
				return session.APIPlayResponse{}, errors.New("no active stream")
			}
			if id != "" && curPlay.id != id {
				return session.APIPlayResponse{}, errors.New("stream replaced")
			}
			return buildPlayResponseLocked(curPlay), nil
		},
		OpenPlayer: func() (session.APIOpenPlayerResponse, error) {
			streamMu.Lock()
			p := curPlay
			var srv *stream.Server
			var title string
			if p != nil {
				srv = p.srv
				title = p.title
			}
			streamMu.Unlock()
			if srv == nil {
				return session.APIOpenPlayerResponse{}, errors.New("stream is not ready yet")
			}
			cmd, playerName, err := stream.LaunchPlayer(cfg.Player, srv.URL(), title, srv.SubtitleURL())
			if err != nil {
				return session.APIOpenPlayerResponse{}, err
			}
			go func() { _ = cmd.Wait() }()
			return session.APIOpenPlayerResponse{Player: playerName}, nil
		},
	}

	handlers.EnsureWeb = func(req session.APIWebRequest) (session.APIWebResponse, error) {
		webMu.Lock()
		defer webMu.Unlock()
		reqAddr := strings.TrimSpace(req.Addr)
		if webSrv != nil && webLAN == req.LAN && (reqAddr == "" || reqAddr == webAddr) {
			return session.APIWebResponse{URL: webSrv.URL(), Token: webSrv.Token(), LAN: webLAN}, nil
		}
		if webSrv != nil {
			_ = webSrv.Close()
			webSrv = nil
		}
		srv, err := startDaemonWebServer(cfg, handlers, reqAddr, req.LAN)
		if err != nil {
			return session.APIWebResponse{}, err
		}
		webSrv = srv
		webLAN = req.LAN
		webAddr = reqAddr
		return session.APIWebResponse{URL: srv.URL(), Token: srv.Token(), LAN: req.LAN}, nil
	}

	isPlaying := func() bool {
		streamMu.Lock()
		defer streamMu.Unlock()
		return curPlay != nil && curPlay.phase != "error"
	}

	return handlers, closeStream, isPlaying
}

// runSearchCLI performs a fast multi-indexer search directly from the CLI.
func runSearchCLI(args []string) error {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	limit := fs.Int("n", 20, "maximum results to print")
	asJSON := fs.Bool("json", false, "output results as JSON")
	cfgDir := fs.String("config-dir", "", "config directory (default ~/.tork)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	query := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if query == "" {
		return errors.New("usage: tork search [-n N] [--json] <query>")
	}
	cfg, err := loadConfigOpt(*cfgDir)
	if err != nil {
		return err
	}
	provs := enabledProviders(cfg)
	if len(provs) == 0 {
		return errors.New("no search sources enabled")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	searchCtx, cancel := context.WithTimeout(ctx, cfg.SearchTimeout())
	defer cancel()

	agg := aggregator.New(provs, cfg.SearchTimeout(), 2).WithFilter(provider.ContentFilter{HideNSFW: cfg.HideNSFW})
	resCh, statusCh := agg.Search(searchCtx, query)
	go func() {
		for range statusCh {
		}
	}()

	var raw []provider.Result
	for r := range resCh {
		raw = append(raw, r)
	}
	merged := provider.MergeAll(raw)
	pq := rank.PrepareQuery(query)
	type scored struct {
		res   provider.Result
		score float64
	}
	ranked := make([]scored, 0, len(merged))
	for _, r := range merged {
		tags := rank.Parse(r.Title)
		s, _ := rank.ScoreQuery(pq, r, tags, cfg.Ranking)
		ranked = append(ranked, scored{res: r, score: s})
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].score > ranked[j].score })
	if *limit > 0 && len(ranked) > *limit {
		ranked = ranked[:*limit]
	}

	if *asJSON {
		out := make([]provider.Result, len(ranked))
		for i, r := range ranked {
			out[i] = r.res
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		return enc.Encode(out)
	}
	if len(ranked) == 0 {
		fmt.Println("No results found.")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "#\tSEED\tSIZE\tSOURCE\tTITLE")
	for i, item := range ranked {
		r := item.res
		size := r.Size
		if size == "" && r.SizeBytes > 0 {
			size = formatBytesCLI(r.SizeBytes)
		}
		if size == "" {
			size = "?"
		}
		fmt.Fprintf(tw, "%d\t%d\t%s\t%s\t%s\n", i+1, r.Seeders, size, r.Provider, r.Title)
	}
	return tw.Flush()
}

func runAddCLI(args []string) error {
	fs := flag.NewFlagSet("add", flag.ContinueOnError)
	dlDir := fs.String("download-dir", "", "download directory")
	fs.StringVar(dlDir, "d", "", "shorthand for --download-dir")
	category := fs.String("category", "", "download category")
	cfgDir := fs.String("config-dir", "", "config directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	target := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if target == "" {
		return errors.New("usage: tork add [-d DIR] [--category CAT] <magnet | infohash | file | url>")
	}
	cfg, err := loadConfigOpt(*cfgDir)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	api := session.NewAPIClient(cfg.Dir())
	if !api.Available(ctx) {
		if err := startSessionDaemon(cfg, false); err != nil {
			return err
		}
		// Wait briefly for api.sock to bind.
		for i := 0; i < 40 && !api.Available(ctx); i++ {
			time.Sleep(25 * time.Millisecond)
		}
	}
	resp, err := api.Add(ctx, session.APIAddRequest{
		Target:      target,
		DownloadDir: expandCLIPath(*dlDir),
		Category:    *category,
	})
	if err != nil {
		return err
	}
	fmt.Printf("Queued %s (%s)\n", resp.Name, resp.Hash[:min(12, len(resp.Hash))])
	return nil
}

func validateRemoval(target string, matches int) error {
	if matches == 0 {
		return fmt.Errorf("no download matches %q", target)
	}
	if matches > 1 && !strings.EqualFold(strings.TrimSpace(target), "all") {
		return fmt.Errorf("%q matches %d downloads, use a longer hash or 'all'", target, matches)
	}
	return nil
}

func runActionCLI(op string, args []string) error {
	fs := flag.NewFlagSet(op, flag.ContinueOnError)
	cfgDir := fs.String("config-dir", "", "config directory")
	deleteData := fs.Bool("delete", false, "delete files (permanent if Trash is unavailable, rm only)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	target := strings.TrimSpace(fs.Arg(0))
	if target == "" {
		return fmt.Errorf("usage: tork %s <hash-prefix | all>", op)
	}
	cfg, err := loadConfigOpt(*cfgDir)
	if err != nil {
		return err
	}
	ctx := context.Background()
	api := session.NewAPIClient(cfg.Dir())
	if !api.Available(ctx) {
		return errors.New("no background session running")
	}
	req := session.APIActionRequest{Hash: target, DeleteData: *deleteData}
	var resp session.APIActionResponse
	switch op {
	case "pause":
		resp, err = api.Pause(ctx, req)
	case "resume":
		resp, err = api.Resume(ctx, req)
	case "rm":
		resp, err = api.Remove(ctx, req)
	}
	if err != nil {
		return err
	}
	fmt.Printf("%s: %d transfer(s) updated\n", op, resp.Affected)
	return nil
}

func runLimitsCLI(args []string) error {
	fs := flag.NewFlagSet("limits", flag.ContinueOnError)
	down := fs.String("down", "", "download speed limit (e.g. 10MB, 500KB, 0 for unlimited)")
	up := fs.String("up", "", "upload speed limit (e.g. 2MB, 0 for unlimited)")
	cfgDir := fs.String("config-dir", "", "config directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadConfigOpt(*cfgDir)
	if err != nil {
		return err
	}
	ctx := context.Background()
	api := session.NewAPIClient(cfg.Dir())
	if !api.Available(ctx) {
		return errors.New("no background session running")
	}
	var req session.APILimitsRequest
	if *down != "" {
		v, err := parseRateSpec(*down)
		if err != nil {
			return fmt.Errorf("--down: %w", err)
		}
		req.DownloadBps = &v
	}
	if *up != "" {
		v, err := parseRateSpec(*up)
		if err != nil {
			return fmt.Errorf("--up: %w", err)
		}
		req.UploadBps = &v
	}
	resp, err := api.Limits(ctx, req)
	if err != nil {
		return err
	}
	fmt.Printf("Download limit: %s · Upload limit: %s\n", formatRateCLI(resp.DownloadBps), formatRateCLI(resp.UploadBps))
	return nil
}

func expandCLIPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			if p == "~" {
				p = home
			} else {
				p = filepath.Join(home, p[2:])
			}
		}
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

func parseRateSpec(raw string) (int64, error) {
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
		return 0, fmt.Errorf("invalid rate %q (examples: 10MB, 500KB, 0)", raw)
	}
	val := n * mult
	if val > float64(math.MaxInt64/2) {
		return 0, fmt.Errorf("rate %q is too large", raw)
	}
	return int64(val), nil
}

func formatRateCLI(bps int64) string {
	if bps <= 0 {
		return "unlimited"
	}
	return formatBytesCLI(bps) + "/s"
}

func formatBytesCLI(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
