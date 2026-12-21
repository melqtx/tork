package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strings"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"

	"github.com/melqtx/tork/internal/aggregator"
	"github.com/melqtx/tork/internal/config"
	"github.com/melqtx/tork/internal/engine"
	"github.com/melqtx/tork/internal/intake"
	"github.com/melqtx/tork/internal/provider"
	"github.com/melqtx/tork/internal/rank"
	"github.com/melqtx/tork/internal/session"
	"github.com/melqtx/tork/internal/stream"
)

func runPlay(args []string) error {
	fs := flag.NewFlagSet("play", flag.ContinueOnError)
	dlDir := fs.String("download-dir", "", "download directory")
	fs.StringVar(dlDir, "d", "", "shorthand for --download-dir")
	cfgDir := fs.String("config-dir", "", "config directory (default ~/.tork)")
	playerPref := fs.String("player", "", "video player to launch (iina, mpv, vlc, or path)")
	asJSON := fs.Bool("json", false, "print stream info as JSON and keep serving without launching a player")
	if err := fs.Parse(args); err != nil {
		return err
	}
	raw := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if raw == "" {
		return errors.New("usage: tork play [--player NAME] [--json] <magnet | infohash | .torrent | query>")
	}

	var cfg *config.Config
	var err error
	if *cfgDir != "" {
		cfg, err = config.LoadFrom(*cfgDir)
	} else {
		cfg, err = config.Load()
	}
	if err != nil {
		return err
	}
	if *dlDir != "" {
		if err := cfg.OverrideDownloadDir(*dlDir); err != nil {
			return err
		}
	}
	if *playerPref != "" {
		cfg.Player = *playerPref
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	// If a background tork session is already running, stream directly from its
	// live engine via api.sock so we never collide on the engine lock!
	api := session.NewAPIClient(cfg.Dir())
	if api.Available(ctx) {
		if !*asJSON {
			fmt.Fprintf(os.Stderr, "tork: requesting stream from running session…\n")
		}
		resp, err := api.Play(ctx, session.APIPlayRequest{Target: raw, DownloadDir: *dlDir})
		if err != nil {
			return err
		}
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetEscapeHTML(false)
			return enc.Encode(resp)
		}
		cmd, playerName, err := stream.LaunchPlayer(cfg.Player, resp.URL, resp.Title, resp.SubtitleURL)
		if err != nil {
			fmt.Fprintf(os.Stderr, "tork: stream ready at %s\n", resp.URL)
			return err
		}
		fmt.Fprintf(os.Stderr, "tork: playing %q in %s (%s)\n", resp.Title, playerName, resp.URL)
		return cmd.Wait()
	}

	eng, err := engine.New(cfg)
	if err != nil {
		return err
	}
	defer eng.Close()

	var h metainfo.Hash
	var displayTitle string

	if target, ok, err := intake.DetectCLI(raw); err == nil && ok {
		displayTitle = target.Name
		switch target.Kind {
		case intake.Magnet, intake.InfoHash:
			h, err = eng.AddWithOptions(target.Value, engine.AddOptions{DownloadDir: cfg.DownloadDir})
		case intake.TorrentFile:
			var name string
			h, name, _, _, err = eng.AddTorrentFileForPreview(target.Value)
			if err == nil {
				if displayTitle == "" {
					displayTitle = name
				}
				eng.StartDownload(h, nil)
			}
		case intake.TorrentURL:
			var name string
			h, name, _, err = eng.AddTorrentURLWithOptions(ctx, target.Value, engine.AddOptions{DownloadDir: cfg.DownloadDir})
			if err == nil && displayTitle == "" {
				displayTitle = name
			}
		default:
			err = errors.New("unsupported torrent input")
		}
		if err != nil {
			return err
		}
	} else {
		// Search enabled providers and pick the best playable video release.
		if !*asJSON {
			fmt.Fprintf(os.Stderr, "tork: searching for %q…\n", raw)
		}
		res, err := pickPlayableResult(ctx, cfg, raw)
		if err != nil {
			return err
		}
		displayTitle = res.Title
		h, err = eng.AddWithOptions(res.Magnet, engine.AddOptions{DownloadDir: cfg.DownloadDir})
		if err != nil {
			return err
		}
	}

	t, ok := eng.Torrent(h)
	if !ok {
		return errors.New("torrent failed to initialize")
	}
	if !*asJSON {
		fmt.Fprintf(os.Stderr, "tork: fetching metadata…\n")
	}
	if err := waitTorrentInfo(ctx, t, 60*time.Second); err != nil {
		return err
	}

	srv, err := stream.Start(t, true)
	if err != nil {
		return err
	}
	defer srv.Close()

	if displayTitle == "" {
		displayTitle = srv.Title()
	}

	if *asJSON {
		payload := map[string]any{
			"url":          srv.URL(),
			"subtitle_url": srv.SubtitleURL(),
			"title":        displayTitle,
			"file":         srv.VideoFile().DisplayPath(),
			"size":         srv.VideoFile().Length(),
			"infohash":     h.HexString(),
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(payload); err != nil {
			return err
		}
		<-ctx.Done()
		return nil
	}

	cmd, playerName, err := stream.LaunchPlayer(cfg.Player, srv.URL(), displayTitle, srv.SubtitleURL())
	if err != nil {
		fmt.Fprintf(os.Stderr, "tork: stream ready at %s\n", srv.URL())
		return err
	}
	fmt.Fprintf(os.Stderr, "tork: playing %q in %s (%s)\n", displayTitle, playerName, srv.URL())

	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()

	select {
	case <-ctx.Done():
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		return nil
	case <-waitDone:
		return nil
	}
}

func waitTorrentInfo(ctx context.Context, t *torrent.Torrent, timeout time.Duration) error {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case <-t.GotInfo():
		return nil
	case <-waitCtx.Done():
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("timed out waiting for torrent metadata from peers")
	}
}

func pickPlayableResult(ctx context.Context, cfg *config.Config, query string) (provider.Result, error) {
	provs := enabledProviders(cfg)
	if len(provs) == 0 {
		return provider.Result{}, errors.New("no search sources enabled")
	}
	agg := aggregator.New(provs, cfg.SearchTimeout(), 2).WithFilter(provider.ContentFilter{HideNSFW: cfg.HideNSFW})

	searchCtx, cancel := context.WithTimeout(ctx, cfg.SearchTimeout())
	defer cancel()

	resCh, statusCh := agg.Search(searchCtx, query)
	go func() {
		for range statusCh {
		}
	}()

	var rawResults []provider.Result
	for r := range resCh {
		rawResults = append(rawResults, r)
	}
	if len(rawResults) == 0 {
		return provider.Result{}, fmt.Errorf("no results found for %q", query)
	}

	merged := provider.MergeAll(rawResults)
	pq := rank.PrepareQuery(query)
	type scored struct {
		res   provider.Result
		score float64
	}
	ranked := make([]scored, 0, len(merged))
	for _, r := range merged {
		tags := rank.Parse(r.Title)
		s, _ := rank.ScoreQuery(pq, r, tags, cfg.Ranking)
		if r.KnownSeeders() && r.Seeders <= 0 {
			s -= 500
		}
		ranked = append(ranked, scored{res: r, score: s})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		return ranked[i].score > ranked[j].score
	})

	for _, cand := range ranked {
		r := cand.res
		if r.Magnet != "" {
			return r, nil
		}
		if r.DetailURL != "" {
			for _, p := range provs {
				if p.Name() != r.Provider {
					continue
				}
				if res, ok := p.(provider.MagnetResolver); ok {
					m, err := res.ResolveMagnet(ctx, r)
					if err == nil && m != "" {
						r.Magnet = m
						return r, nil
					}
				}
			}
		}
	}
	return provider.Result{}, fmt.Errorf("no playable magnet found for %q", query)
}
