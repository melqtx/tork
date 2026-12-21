package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/melqtx/tork/internal/aggregator"
	"github.com/melqtx/tork/internal/config"
	"github.com/melqtx/tork/internal/intake"
	"github.com/melqtx/tork/internal/provider"
	"github.com/melqtx/tork/internal/rank"
	"github.com/melqtx/tork/internal/session"
	"github.com/melqtx/tork/internal/webui"
)

type webSearchEngine struct {
	mu  sync.Mutex
	cfg *config.Config
	agg *aggregator.Aggregator
}

func newWebSearchEngine(cfg *config.Config) *webSearchEngine {
	return &webSearchEngine{cfg: cfg}
}

// aggregator returns a persistent Aggregator so HTTP keep-alive TLS pools,
// dead-mirror circuit breakers, and the <1ms SWR search cache survive across
// requests instead of being recreated on every query.
func (w *webSearchEngine) aggregator() *aggregator.Aggregator {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.agg != nil {
		return w.agg
	}
	provs := enabledProviders(w.cfg)
	if len(provs) == 0 {
		return nil
	}
	w.agg = aggregator.New(provs, w.cfg.SearchTimeout(), 1).
		WithFilter(provider.ContentFilter{HideNSFW: w.cfg.HideNSFW})
	return w.agg
}

func (w *webSearchEngine) rankResults(query string, raw []provider.Result) []provider.Result {
	if len(raw) == 0 {
		return nil
	}
	merged := provider.MergeAll(raw)
	pq := rank.PrepareQuery(query)
	type scored struct {
		res   provider.Result
		score float64
	}
	ranked := make([]scored, 0, len(merged))
	for _, r := range merged {
		s, _ := rank.ScoreQuery(pq, r, rank.Parse(r.Title), w.cfg.Ranking)
		ranked = append(ranked, scored{res: r, score: s})
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].score > ranked[j].score })
	out := make([]provider.Result, len(ranked))
	for i, item := range ranked {
		out[i] = item.res
	}
	return out
}

func (w *webSearchEngine) Search(sCtx context.Context, query string) ([]provider.Result, error) {
	agg := w.aggregator()
	if agg == nil {
		return nil, nil
	}
	searchCtx, cancel := context.WithTimeout(sCtx, w.cfg.SearchTimeout())
	defer cancel()
	resCh, statusCh := agg.Search(searchCtx, query)
	go func() {
		for range statusCh {
		}
	}()
	var raw []provider.Result
	for r := range resCh {
		raw = append(raw, r)
	}
	return w.rankResults(query, raw), nil
}

// SearchStream emits merged+ranked snapshots progressively as fast indexers
// respond (~150-400ms first paint) rather than blocking on the slowest mirror.
func (w *webSearchEngine) SearchStream(sCtx context.Context, query string, emit func(webui.SearchBatch)) error {
	agg := w.aggregator()
	if agg == nil {
		emit(webui.SearchBatch{Done: true})
		return nil
	}
	total := len(agg.Providers())
	searchCtx, cancel := context.WithTimeout(sCtx, w.cfg.SearchTimeout())
	defer cancel()

	resCh, statusCh := agg.Search(searchCtx, query)
	var (
		raw        []provider.Result
		doneCount  int
		dirty      bool
		emittedAny bool
	)
	flush := func(final bool) {
		if !dirty && !final {
			return
		}
		dirty = false
		emittedAny = true
		emit(webui.SearchBatch{
			Results:      w.rankResults(query, raw),
			SourcesDone:  doneCount,
			SourcesTotal: total,
			Done:         final,
		})
	}

	ticker := time.NewTicker(140 * time.Millisecond)
	defer ticker.Stop()

	for resCh != nil || statusCh != nil {
		select {
		case <-searchCtx.Done():
			flush(true)
			return nil
		case r, ok := <-resCh:
			if !ok {
				resCh = nil
				continue
			}
			raw = append(raw, r)
			dirty = true
			// Emit the very first batch quickly once a handful of rows arrive.
			if !emittedAny && len(raw) >= 12 {
				flush(false)
			}
		case st, ok := <-statusCh:
			if !ok {
				statusCh = nil
				continue
			}
			if st.State == aggregator.StateDone || st.State == aggregator.StateFailed {
				doneCount++
				if dirty {
					flush(false)
				}
			}
		case <-ticker.C:
			if dirty {
				flush(false)
			}
		}
	}
	flush(true)
	return nil
}

func startDaemonWebServer(cfg *config.Config, handlers session.APIHandlers, addr string, lan bool) (*webui.Server, error) {
	searchEng := newWebSearchEngine(cfg)
	safeWebTarget := func(target string) error {
		if det, ok, err := intake.DetectCLI(strings.TrimSpace(target)); err == nil && ok && det.Kind == intake.TorrentFile {
			return errors.New("local filesystem .torrent paths are not permitted over the Web UI")
		}
		return nil
	}
	backend := webui.Backend{
		OutboundHTTP: cfg.ProxyHTTPClient(),
		Status: func(context.Context) (session.APIStatus, error) {
			return handlers.Status(), nil
		},
		Search:       searchEng.Search,
		SearchStream: searchEng.SearchStream,
		Add: func(ctx context.Context, req session.APIAddRequest) (session.APIAddResponse, error) {
			if err := safeWebTarget(req.Target); err != nil {
				return session.APIAddResponse{}, err
			}
			// Never allow HTTP/LAN clients to override the server's download directory.
			req.DownloadDir = ""
			return handlers.Add(ctx, req)
		},
		Pause: func(_ context.Context, req session.APIActionRequest) (session.APIActionResponse, error) {
			return handlers.Pause(req)
		},
		Resume: func(_ context.Context, req session.APIActionRequest) (session.APIActionResponse, error) {
			return handlers.Resume(req)
		},
		Remove: func(_ context.Context, req session.APIActionRequest) (session.APIActionResponse, error) {
			return handlers.Remove(req)
		},
		Limits: func(_ context.Context, req session.APILimitsRequest) (session.APILimitsResponse, error) {
			return handlers.Limits(req)
		},
		Play: func(ctx context.Context, req session.APIPlayRequest) (session.APIPlayResponse, error) {
			if err := safeWebTarget(req.Target); err != nil {
				return session.APIPlayResponse{}, err
			}
			req.DownloadDir = ""
			return handlers.Play(ctx, req)
		},
		PlayStatus: func(_ context.Context, id string) (session.APIPlayResponse, error) {
			return handlers.PlayStatus(id)
		},
		OpenPlayer: func(context.Context) (session.APIOpenPlayerResponse, error) {
			return handlers.OpenPlayer()
		},
	}

	srv, err := webui.Start(addr, lan, backend)
	if err != nil && strings.TrimSpace(addr) == "" {
		// Default port busy (e.g. second config dir): fall back to ephemeral port.
		fallback := "127.0.0.1:0"
		if lan {
			fallback = ":0"
		}
		srv, err = webui.Start(fallback, lan, backend)
	}
	return srv, err
}

// runWebUI ensures the background tork daemon is running with its embedded Web
// UI active, opens it in the browser, prints the URL, and returns immediately
// so you can close the terminal while the web app keeps serving.
func runWebUI(args []string) error {
	fs := flag.NewFlagSet("web", flag.ContinueOnError)
	addr := fs.String("addr", "", "listen address (default 127.0.0.1:47919, or :47919 with --lan)")
	lan := fs.Bool("lan", false, "listen on all interfaces with token authentication for phones/TVs")
	noOpen := fs.Bool("no-open", false, "do not automatically open the web app in your browser")
	cfgDir := fs.String("config-dir", "", "config directory (default ~/.tork)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := loadConfigOpt(*cfgDir)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	api := session.NewAPIClient(cfg.Dir())
	if !api.Available(ctx) {
		if err := startSessionDaemon(cfg, false); err != nil {
			return err
		}
		for i := 0; i < 60 && !api.Available(ctx); i++ {
			time.Sleep(25 * time.Millisecond)
		}
	}

	resp, err := api.EnsureWeb(ctx, session.APIWebRequest{
		Addr: strings.TrimSpace(*addr),
		LAN:  *lan,
	})
	if err != nil {
		return err
	}

	fmt.Printf("url:   %s\n", resp.URL)
	if resp.LAN && resp.Token != "" {
		fmt.Printf("token: %s\n", resp.Token)
	}
	if !*noOpen {
		if openBrowserURL(resp.URL) == nil {
			fmt.Println("state: opened in your browser")
		}
	}
	fmt.Println("the web app works while the engine runs (use `tork stop` to stop)")
	return nil
}

func openBrowserURL(rawURL string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", rawURL).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL).Start()
	default:
		return exec.Command("xdg-open", rawURL).Start()
	}
}
