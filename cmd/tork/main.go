package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/term"

	"github.com/melqtx/tork/internal/aggregator"
	"github.com/melqtx/tork/internal/autopilot"
	"github.com/melqtx/tork/internal/clipboard"
	"github.com/melqtx/tork/internal/config"
	"github.com/melqtx/tork/internal/engine"
	"github.com/melqtx/tork/internal/health"
	"github.com/melqtx/tork/internal/intake"
	"github.com/melqtx/tork/internal/provider"
	"github.com/melqtx/tork/internal/proxy"
	"github.com/melqtx/tork/internal/session"
	"github.com/melqtx/tork/internal/sources"
	"github.com/melqtx/tork/internal/state"
	"github.com/melqtx/tork/internal/tui"
)

// version is set at release time via -ldflags "-X main.version=vX.Y.Z".
var version = "dev"

// resolveVersion prefers the linker-injected version, then Go's embedded
// module version (so `go install …@vX.Y.Z` reports it correctly), then "dev".
func resolveVersion() string {
	if version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := info.Main.Version; v != "" && v != "(devel)" {
			return v
		}
	}
	return version
}

func main() {
	// last-resort net: a panic that escaped every inner recover still exits
	// cleanly with a message instead of dumping a stack trace on the user.
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "tork: fatal: %v\n", r)
			os.Exit(1)
		}
	}()

	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "_session":
			if err := runSessionDaemon(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, "tork:", err)
				os.Exit(1)
			}
			return
		case "status", "stop":
			if err := runSessionControl(os.Args[1], os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, "tork:", err)
				os.Exit(1)
			}
			return
		case "search":
			if err := runSearchCLI(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, "tork:", err)
				os.Exit(1)
			}
			return
		case "add":
			if err := runAddCLI(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, "tork:", err)
				os.Exit(1)
			}
			return
		case "pause", "resume", "rm":
			if err := runActionCLI(os.Args[1], os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, "tork:", err)
				os.Exit(1)
			}
			return
		case "limits":
			if err := runLimitsCLI(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, "tork:", err)
				os.Exit(1)
			}
			return
		case "web":
			if err := runWebUI(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, "tork:", err)
				os.Exit(1)
			}
			return
		case "update":
			if err := runUpdate(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, "tork:", err)
				os.Exit(1)
			}
			return
		case "-h", "--help", "help":
			printHelp()
			return
		case "-v", "--version", "version":
			fmt.Println("tork " + resolveVersion())
			return
		}
	}
	if len(os.Args) > 1 && os.Args[1] == "sources" {
		if err := runSources(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "tork:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "play" {
		if err := runPlay(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "tork:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "autopilot" {
		if err := runAutopilot(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "tork:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "doctor" {
		failed, err := runDoctor(os.Args[2:])
		if err != nil {
			fmt.Fprintln(os.Stderr, "tork:", err)
			os.Exit(1)
		}
		if failed {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "proxy" {
		if err := runProxy(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "tork:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "tork:", err)
		os.Exit(1)
	}
}

func printHelp() {
	fmt.Print(`tork - terminal torrent search and download

Usage:
  tork [--evil] [-d DIR] [MAGNET | INFOHASH | TORRENT_URL | TORRENT_FILE]
  tork [--evil] [-d DIR] --torrent-url URL
  tork play [--player NAME] [--json] [-d DIR] <MAGNET | FILE | QUERY>
  tork search [-n N] [--json] <QUERY>
  tork add [-d DIR] [--category NAME] <MAGNET | INFOHASH | FILE | URL>
  tork pause | resume | rm [--delete] <HASH | all>
  tork limits [--down RATE] [--up RATE]
  tork web [--addr 127.0.0.1:47919] [--lan]
  tork sources [add <PROWLARR|JACKETT|TORZNAB_URL> --key <API_KEY>]
  tork autopilot [--dry-run] [--headless] [--yes] [--evil] [-n N] [-d DIR] "query"
  tork doctor [--record] [--engine] [--proxy-check] [-d DIR]
  tork proxy tor|set [SOCKS5_URL]|off|status
  tork update [--check] [--version vX.Y.Z] [--rollback] [--mode auto|notify|off]
  tork status [--json] | stop
  tork --version

Commands:
  play        stream a video while it downloads in IINA, mpv, or VLC
  search      search all enabled sources from the CLI
  add         queue a torrent in the background session
  pause       pause one or all transfers in the background session
  resume      resume one or all transfers in the background session
  rm          remove a transfer (--delete may permanently delete files)
  limits      set live download/upload speed limits (e.g. --down 10MB --up 2MB)
  web         start the embedded local Web UI (--lan for phone/TV with token)
  sources     list sources or auto-import from Prowlarr / Jackett
  autopilot   search, explain the best choices, then queue them
  doctor      read-only config, disk, state, and provider diagnostic
  proxy       configure or inspect strict SOCKS5 routing
  update      update tork to the latest release (or rollback / set auto-update mode)
  status      show the background transfer session (macOS/Linux; supports --json)
  stop        save and stop the background transfer session

Flags:
  -d, --download-dir DIR   where to save downloads (default: your OS
                           Downloads folder, ~/Downloads/tork)
      --torrent-url URL    explicit torrent endpoint when its path does not
                           end in .torrent
      --evil               evil mode: downloads never seed after they finish
                           (applies to new downloads this session only)
      --foreground         stop transfers when the UI quits
      --config-dir DIR     use a separate config and transfer session

The interactive UI stores config and state under ~/.tork and downloads into
your OS Downloads folder by default. On macOS/Linux, closing the UI leaves
downloads and seeding running. Reopen tork to reconnect; use tork stop to stop.
F1 home · F2 results · F3 downloads · F4 sources. Press H for health history.
`)
}

// runDoctor prints a read-only diagnostic of the local setup and the provider
// fleet. It reports whether any check hard-failed so main can exit non-zero,
// which makes `tork doctor` usable as a cron canary.
func runDoctor(args []string) (failed bool, err error) {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	dlDir := fs.String("download-dir", "", "download directory to check (default: the configured one)")
	fs.StringVar(dlDir, "d", "", "shorthand for --download-dir")
	record := fs.Bool("record", false, "record this provider check in health history")
	deepEngine := fs.Bool("engine", false, "start the torrent engine to verify its listener")
	proxyCheck := fs.Bool("proxy-check", false, "verify proxy egress through the Tor Project check service")
	if err := fs.Parse(args); err != nil {
		return false, err
	}

	cfg, err := config.LoadReadOnly()
	if err != nil {
		return false, err
	}
	if *dlDir != "" {
		// Deliberately not OverrideDownloadDir: a diagnostic reports on the
		// directory you named, it does not create it.
		cfg.SetDownloadDir(*dlDir)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	store := health.OpenReadOnly(cfg.HealthPath())
	fmt.Printf("tork %s · %s\n\n", resolveVersion(), cfg.Dir())
	var engineProbe health.EngineProbe
	if *deepEngine {
		engineProbe = probeEngine
	}
	var rep health.Report
	if *proxyCheck {
		rep = health.RunDoctorWithEgressProbe(ctx, cfg, enabledProviders(cfg), store, engineProbe, health.ProbeProxyEgress)
	} else {
		rep = health.RunDoctor(ctx, cfg, enabledProviders(cfg), store, engineProbe)
	}
	fmt.Print(health.FormatReport(rep))

	if *record && len(rep.Probe) > 0 {
		if err := store.Append(health.Snapshot{At: time.Now().UTC(), Kind: health.KindDoctor, Providers: rep.Probe}); err != nil {
			return rep.Failed(), fmt.Errorf("record health snapshot: %w", err)
		}
	}
	return rep.Failed(), nil
}

func runProxy(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: tork proxy tor|set [SOCKS5_URL]|off|status")
	}
	switch args[0] {
	case "tor":
		if len(args) != 1 {
			return errors.New("usage: tork proxy tor")
		}
		return saveProxy("socks5://127.0.0.1:9050")
	case "set":
		raw, err := proxyURLFromArgs(args[1:])
		if err != nil {
			return err
		}
		return saveProxy(raw)
	case "off":
		if len(args) != 1 {
			return errors.New("usage: tork proxy off")
		}
		update, err := config.UpdateProxy("")
		if err != nil {
			return err
		}
		if update.Changed {
			fmt.Println("proxy disabled; restart tork to apply it (run tork stop first if a background session is running)")
		} else {
			fmt.Println("proxy is already disabled")
		}
		return nil
	case "status":
		if len(args) != 1 {
			return errors.New("usage: tork proxy status")
		}
		return printProxyStatus()
	default:
		return errors.New("usage: tork proxy tor|set [SOCKS5_URL]|off|status")
	}
}

func proxyURLFromArgs(args []string) (string, error) {
	switch len(args) {
	case 0:
		if !term.IsTerminal(os.Stdin.Fd()) {
			return "", errors.New("run 'tork proxy set SOCKS5_URL' or enter a credentialed URL from an interactive terminal")
		}
		fmt.Fprint(os.Stderr, "SOCKS5 URL (hidden input): ")
		input, err := term.ReadPassword(os.Stdin.Fd())
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", fmt.Errorf("read proxy URL: %w", err)
		}
		raw := strings.TrimSpace(string(input))
		if raw == "" {
			return "", errors.New("SOCKS5 URL is required")
		}
		return raw, nil
	case 1:
		raw := args[0]
		runtime, err := proxy.New(raw)
		if err != nil {
			return "", err
		}
		if runtime.HasCredentials() {
			return "", errors.New("for a credentialed proxy, run 'tork proxy set' and enter the URL privately")
		}
		return raw, nil
	default:
		return "", errors.New("usage: tork proxy set [SOCKS5_URL]")
	}
}

func saveProxy(raw string) error {
	update, err := config.UpdateProxy(raw)
	if err != nil {
		return err
	}
	if !update.Changed {
		fmt.Printf("proxy is already SOCKS5 %s · strict TCP-only torrent mode\n", update.Endpoint)
		return nil
	}
	fmt.Printf("proxy configured: SOCKS5 %s · strict TCP-only torrent mode\n", update.Endpoint)
	fmt.Println("verify it with: tork doctor --proxy-check")
	fmt.Println("restart tork to apply changes; run tork stop first if a background session is running")
	return nil
}

func printProxyStatus() error {
	cfg, err := config.LoadReadOnly()
	if err != nil {
		return err
	}
	if err := cfg.ProxyError(); err != nil {
		return fmt.Errorf("proxy config is invalid: %v (fix with 'tork proxy set SOCKS5_URL' or 'tork proxy off')", err)
	}
	runtime := cfg.ProxyRuntime()
	if runtime == nil || !runtime.Enabled() {
		fmt.Println("proxy: not configured (run 'tork proxy tor' to route through Tor)")
		return nil
	}
	secure, err := cfg.ProxyCredentialConfigSecure()
	if err != nil {
		return err
	}
	fmt.Printf("proxy: SOCKS5 %s · strict TCP-only torrent mode\n", runtime.Endpoint())
	fmt.Println("verify it with: tork doctor --proxy-check")
	if !secure {
		return errors.New("proxy credentials require config.yaml mode 0600")
	}
	return nil
}

// probeEngine starts the torrent engine just long enough to prove it can bind
// its port, then closes it.
func probeEngine(cfg *config.Config) (int, error) {
	eng, err := engine.New(cfg)
	if err != nil {
		return 0, err
	}
	defer eng.Close()
	return eng.ListenPort(), nil
}

// healthWarmup is how long the background check waits before sampling swarms,
// giving resumed torrents time to find peers.
const healthWarmup = 45 * time.Second

// healthStopTimeout bounds how long shutdown waits for an in-flight health
// probe to unwind after cancellation, so a wedged HTTP provider cannot hang
// tork exit indefinitely.
var healthStopTimeout = 2 * time.Second

// maybeCheckHealth runs the scheduled health check in the background when it is
// due, so a long-lived TUI session records one datapoint a day without ever
// blocking startup. The warmup delay gives resumed torrents time to connect to
// peers, otherwise every swarm would read as zero seeders and look dead.
//
// It returns a stop function that cancels the check and waits for it to unwind.
// Callers must run it before closing the engine: the check reads live torrent
// stats, and sampling a client that is tearing itself down is a data race.
func maybeCheckHealth(parent context.Context, cfg *config.Config, store *health.Store, providers []provider.Provider, eng *engine.Engine, warmup time.Duration) (stop func()) {
	if !cfg.Health.Enabled || !store.Due(cfg.Health.Interval()) {
		return func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		// A probe must never take the app down, but it must not vanish either.
		defer func() {
			if r := recover(); r != nil {
				fmt.Fprintf(os.Stderr, "tork: background health check panicked: %v\n", r)
			}
		}()
		if warmup > 0 {
			select {
			case <-time.After(warmup):
			case <-ctx.Done():
				return
			}
		}
		runCtx, cancelRun := context.WithTimeout(ctx, 2*time.Minute)
		defer cancelRun()
		if _, err := health.Run(runCtx, health.KindDaily, providers, eng.Snapshots(), cfg.SearchTimeout(), store); err != nil && runCtx.Err() == nil {
			fmt.Fprintf(os.Stderr, "tork: background health check: %v\n", err)
		}
	}()
	return func() {
		cancel()
		timer := time.NewTimer(healthStopTimeout)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
		}
	}
}

// runAutopilot searches, picks the best downloads for an intent, and either
// queues them (handing off to the downloads TUI) or plans them (--dry-run).
func runAutopilot(args []string) error {
	return runAutopilotWith(args, enabledProviders, os.Stdout)
}

func runAutopilotWith(args []string, loadProviders func(*config.Config) []provider.Provider, out io.Writer) error {
	fs := flag.NewFlagSet("autopilot", flag.ContinueOnError)
	maxN := fs.Int("n", 0, "max downloads (overrides config)")
	dryRun := fs.Bool("dry-run", false, "plan only; don't download")
	headless := fs.Bool("headless", false, "no TUI; print progress until complete")
	yes := fs.Bool("yes", false, "queue the plan without asking")
	fs.BoolVar(yes, "y", false, "shorthand for --yes")
	minSeeders := fs.Int("min-seeders", -1, "minimum seeders (overrides config)")
	maxSize := fs.String("max-size", "", "largest allowed download, for example 8GB")
	categories := fs.String("category", "", "comma-separated allowed provider categories")
	dlDir := fs.String("download-dir", "", "download directory (default: your OS Downloads/tork)")
	fs.StringVar(dlDir, "d", "", "shorthand for --download-dir")
	evil := fs.Bool("evil", false, "evil mode: never seed after downloads complete")
	if err := fs.Parse(args); err != nil {
		return err
	}
	raw := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if raw == "" {
		return errors.New(`usage: tork autopilot [-n N] [--max-size 8GB] [--dry-run] [--headless] [--yes] "query"`)
	}
	var maxSizeBytes int64
	if strings.TrimSpace(*maxSize) != "" {
		parsed, parseErr := autopilot.ParseSizeLimit(*maxSize)
		if parseErr != nil {
			return errors.New("--max-size must look like 750MB, 8GB, or 1.5TB")
		}
		maxSizeBytes = parsed
	}
	var allowedCategories []string
	for _, category := range strings.Split(*categories, ",") {
		if category = strings.TrimSpace(category); category != "" {
			allowedCategories = append(allowedCategories, category)
		}
	}

	// --headless controls output, not consent: it still confirms on a
	// terminal and still requires --yes everywhere else. Check this before
	// opening the engine or piece database.
	var confirm func(autopilot.Plan) bool
	if !*dryRun && !*yes {
		if !term.IsTerminal(os.Stdin.Fd()) {
			return errors.New("autopilot needs confirmation; rerun with --yes for non-interactive use")
		}
		confirm = confirmAutopilot
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	legacyDownloadDir := cfg.DownloadDir
	if *dlDir != "" {
		if *dryRun {
			cfg.SetDownloadDir(*dlDir)
		} else if err := cfg.OverrideDownloadDir(*dlDir); err != nil {
			return err
		}
	}
	st, err := state.Load(cfg.StatePath())
	if err != nil {
		return err
	}

	providers := loadProviders(cfg)
	agg := aggregator.New(providers, cfg.SearchTimeout(), 2).
		WithFilter(provider.ContentFilter{HideNSFW: cfg.HideNSFW})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	opts := autopilot.Options{
		DryRun: *dryRun, MaxDownloads: *maxN,
		MaxSizeBytes: maxSizeBytes, Categories: allowedCategories,
		Confirm: confirm,
	}
	if *minSeeders >= 0 {
		opts.MinSeeders = *minSeeders
		opts.OverrideMinSeeders = true
	}

	// Dry-run never needs the torrent engine or piece completion DB, so it
	// runs cleanly even while a background tork session owns the transfers.
	if *dryRun {
		dep := autopilot.Deps{Cfg: cfg, Agg: agg, State: st, Providers: providers, Out: out}
		_, err := dep.Execute(ctx, raw, opts)
		return err
	}

	eng, err := engine.New(cfg)
	if err != nil {
		return err
	}
	defer eng.Close()
	resumeAll(eng, st, cfg, legacyDownloadDir)

	// See run(): evil mode only changes the default for downloads queued this
	// session, leaving the client-wide seed default and resumed torrents alone.
	if *evil {
		cfg.SeedAfterComplete = false
	}

	dep := autopilot.Deps{Cfg: cfg, Agg: agg, Eng: eng, State: st, Providers: providers, Out: out}
	plan, err := dep.Execute(ctx, raw, opts)
	if err != nil {
		return err
	}
	if plan.Queued == 0 {
		return nil
	}

	store := health.Open(cfg.HealthPath())
	if *headless {
		autopilot.RunHeadless(ctx, eng, out)
		// Headless runs exit as soon as downloads finish, so a warmup delay
		// would usually outlive the process. Sample immediately: the swarms
		// were just active, and the providers were just exercised. A ctx that
		// died to Ctrl-C skips the check rather than recording a fleet of
		// phantom failures; health.Run enforces that.
		if cfg.Health.Enabled && store.Due(cfg.Health.Interval()) {
			_, _ = health.Run(ctx, health.KindDaily, providers, eng.Snapshots(), cfg.SearchTimeout(), store)
		}
		return st.Save(cfg.StatePath())
	}
	// Registered after `defer eng.Close()`, so it unwinds first and the check
	// is always finished before the torrent client goes away.
	stopHealth := maybeCheckHealth(context.Background(), cfg, store, providers, eng, healthWarmup)
	defer stopHealth()

	app := tui.New(cfg, eng, agg, st, store)
	app.ShowDownloads()
	output := clipboard.NewOutput(os.Stdout)
	app.SetClipboardOutput(output)
	p := tea.NewProgram(app, tea.WithAltScreen(), tea.WithOutput(output))
	if _, err := p.Run(); err != nil {
		return err
	}
	return st.Save(cfg.StatePath())
}

func confirmAutopilot(plan autopilot.Plan) bool {
	fmt.Fprintf(os.Stdout, "\nqueue these %d download(s)? [y/N] ", len(plan.Picks))
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	default:
		return false
	}
}

func run() error {
	fs := flag.NewFlagSet("tork", flag.ContinueOnError)
	dlDir := fs.String("download-dir", "", "download directory (default: your OS Downloads/tork)")
	fs.StringVar(dlDir, "d", "", "shorthand for --download-dir")
	evil := fs.Bool("evil", false, "evil mode: never seed after downloads complete")
	torrentURL := fs.String("torrent-url", "", "explicit .torrent download URL (allows non-.torrent paths)")
	foreground := fs.Bool("foreground", false, "stop transfers when the UI quits")
	configDir := fs.String("config-dir", "", "use a separate config directory and background session")
	if err := fs.Parse(os.Args[1:]); err != nil {
		return err
	}
	openTarget, err := resolveOpenTarget(fs.Args(), *torrentURL)
	if err != nil {
		return err
	}

	cfg, err := loadSessionConfig(*configDir, false)
	if err != nil {
		return err
	}
	legacyDownloadDir := cfg.DownloadDir
	if *dlDir != "" {
		if err := cfg.OverrideDownloadDir(*dlDir); err != nil {
			return err
		}
	}
	if session.Supported && !*foreground {
		if !term.IsTerminal(os.Stdin.Fd()) {
			return errors.New("the interactive UI needs a terminal; use autopilot --headless for scripts")
		}
		downloadOverride := ""
		if *dlDir != "" {
			downloadOverride = cfg.DownloadDir
		}
		return runSessionUI(cfg, openTarget, downloadOverride, *evil)
	}

	eng, err := engine.New(cfg)
	if err != nil {
		return err
	}
	defer eng.Close()

	st, err := state.Load(cfg.StatePath())
	if err != nil {
		return err
	}
	resumeAll(eng, st, cfg, legacyDownloadDir)

	// Evil mode applies only to new downloads made this session. Set it after
	// engine.New (which has already captured the client-wide seed default) and
	// after resumeAll (which restores each persisted torrent's own seed choice),
	// so existing seeds keep seeding and only fresh downloads default to no-seed.
	if *evil {
		cfg.SeedAfterComplete = false
	}

	providers := enabledProviders(cfg)
	agg := aggregator.New(providers, cfg.SearchTimeout(), 2).
		WithFilter(provider.ContentFilter{HideNSFW: cfg.HideNSFW})

	store := health.Open(cfg.HealthPath())
	// Registered after `defer eng.Close()`, so it unwinds first and the check
	// is always finished before the torrent client goes away.
	stopHealth := maybeCheckHealth(context.Background(), cfg, store, providers, eng, healthWarmup)
	defer stopHealth()

	app := tui.New(cfg, eng, agg, st, store)
	if openTarget != nil {
		if err := app.OpenTarget(*openTarget); err != nil {
			return err
		}
	}
	output := clipboard.NewOutput(os.Stdout)
	app.SetClipboardOutput(output)
	p := tea.NewProgram(app, tea.WithAltScreen(), tea.WithOutput(output))
	if _, err := p.Run(); err != nil {
		return err
	}
	return st.Save(cfg.StatePath())
}

func resolveOpenTarget(args []string, explicitURL string) (*intake.Target, error) {
	if len(args) > 1 || (explicitURL != "" && len(args) != 0) {
		return nil, errors.New("usage: tork [--evil] [-d DIR] [MAGNET | INFOHASH | TORRENT_URL | TORRENT_FILE]")
	}
	if explicitURL != "" {
		target, err := intake.ExplicitTorrentURL(explicitURL)
		if err != nil {
			return nil, err
		}
		return &target, nil
	}
	if len(args) == 0 {
		return nil, nil
	}
	target, ok, err := intake.DetectCLI(args[0])
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("expected a magnet link, infohash, torrent URL, or local torrent file")
	}
	return &target, nil
}

// resumeAll re-adds persisted downloads; bolt piece completion (torrents) and
// .part files (direct downloads) make this a verification pass, not a
// re-download. Independent entries are normalized, stat-checked, and re-added
// concurrently across a bounded worker pool so large state files start fast.
func resumeAll(eng *engine.Engine, st *state.State, cfg *config.Config, legacyDownloadDir string) {
	n := len(st.Entries)
	if n == 0 {
		return
	}
	defaultSeed := cfg.SeedAfterComplete
	resumeOne := func(e *state.Entry) {
		normalizeEntryPaths(e, legacyDownloadDir)
		if e.Paused || e.NeedsRelink {
			return
		}
		seed := e.SeedEnabled(defaultSeed)
		if e.Done {
			if !seed || !entryDataPresent(*e) {
				return
			}
		}
		opts := engine.AddOptions{DownloadDir: e.DownloadDir, Excluded: e.Excluded, Seed: &seed}
		if strings.HasPrefix(e.Magnet, "http://") || strings.HasPrefix(e.Magnet, "https://") {
			checksum, err := entryChecksum(*e)
			if err != nil {
				return
			}
			_, _ = eng.AddDirectDownloadWithOptions(engine.DirectDownload{
				URL: e.Magnet, Name: e.Name, Checksum: checksum, ExpectedSize: e.ExpectedSize,
				LockToOrigin: e.LockToOrigin,
			}, opts) // best-effort; failures surface in UI
			return
		}
		_, _ = eng.AddWithOptions(e.Magnet, opts) // best-effort; failures surface in UI
	}

	if n == 1 {
		resumeOne(&st.Entries[0])
		return
	}

	const maxResumeWorkers = 4
	workers := min(n, maxResumeWorkers)
	var next atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				resumeOne(&st.Entries[i])
			}
		}()
	}
	wg.Wait()
}

func entryChecksum(e state.Entry) (engine.Checksum, error) {
	if strings.TrimSpace(e.Checksum) != "" || strings.TrimSpace(e.ChecksumAlgorithm) != "" {
		return engine.NewChecksum(e.ChecksumAlgorithm, e.Checksum)
	}
	return engine.SHA256Checksum(e.SHA256)
}

func normalizeEntryPaths(e *state.Entry, legacyDir string) {
	if e.DownloadDir == "" {
		inferLegacyEntryPath(e, legacyDir)
		return
	}
	if abs, err := filepath.Abs(e.DownloadDir); err == nil {
		e.DownloadDir = abs
	}
	if e.DataPath == "" && e.Name != "" && e.Name != "?" {
		e.DataPath = filepath.Join(e.DownloadDir, e.Name)
	}
}

func inferLegacyEntryPath(e *state.Entry, legacyDir string) {
	if e.Name == "" || e.Name == "?" || legacyDir == "" {
		e.NeedsRelink = true
		e.Paused = true
		return
	}
	if abs, err := filepath.Abs(legacyDir); err == nil {
		legacyDir = abs
	}
	candidate := filepath.Join(legacyDir, e.Name)
	if pathOrPartExists(candidate) {
		e.DownloadDir = legacyDir
		e.DataPath = candidate
		e.NeedsRelink = false
		return
	}
	e.DataPath = candidate
	e.NeedsRelink = true
	e.Paused = true
}

func entryDataPresent(e state.Entry) bool {
	if e.DataPath == "" {
		return false
	}
	return pathOrPartExists(e.DataPath)
}

func pathOrPartExists(path string) bool {
	if _, err := os.Stat(path); err == nil {
		return true
	}
	if _, err := os.Stat(path + ".part"); err == nil {
		return true
	}
	return false
}

func enabledProviders(cfg *config.Config) []provider.Provider {
	return sources.Enabled(cfg)
}
