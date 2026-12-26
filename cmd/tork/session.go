package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/term"
	"github.com/melqtx/tork/internal/aggregator"
	"github.com/melqtx/tork/internal/automation"
	"github.com/melqtx/tork/internal/config"
	"github.com/melqtx/tork/internal/engine"
	"github.com/melqtx/tork/internal/health"
	"github.com/melqtx/tork/internal/intake"
	"github.com/melqtx/tork/internal/provider"
	"github.com/melqtx/tork/internal/session"
	"github.com/melqtx/tork/internal/state"
	"github.com/melqtx/tork/internal/tui"
	"github.com/melqtx/tork/internal/updater"
	"github.com/muesli/termenv"
)

func loadSessionConfig(dir string, readOnly bool) (*config.Config, error) {
	if dir == "" {
		if readOnly {
			return config.LoadReadOnly()
		}
		return config.Load()
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if readOnly {
		return config.LoadReadOnlyFrom(abs)
	}
	return config.LoadFrom(abs)
}

func sessionUnavailable(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)
}

// Rebuilding a dev binary must not silently reconnect it to yesterday's UI.
// The running worker captures this identity once, before accepting terminals.
func sessionBuild() string {
	exe, err := os.Executable()
	if err != nil {
		return resolveVersion()
	}
	fi, err := os.Stat(exe)
	if err != nil {
		return resolveVersion()
	}
	return resolveVersion() + ":" + strconv.FormatInt(fi.Size(), 10) + ":" + strconv.FormatInt(fi.ModTime().UnixNano(), 10)
}

const sessionStartTimeout = 12 * time.Second

// detectTerminalAppearance determines the terminal's color profile and dark
// background preference solely from environment variables. Avoiding synchronous
// OSC 11 queries eliminates the 50-500ms startup stall on tmux, SSH, and slow
// terminals.
func detectTerminalAppearance() (termenv.Profile, bool) {
	return detectColorProfile(), detectDarkBackground()
}

func detectColorProfile() termenv.Profile {
	if v, ok := os.LookupEnv("NO_COLOR"); ok && v != "" {
		return termenv.Ascii
	}
	cliColorForce := strings.TrimSpace(os.Getenv("CLICOLOR_FORCE"))
	forced := cliColorForce != "" && cliColorForce != "0"
	if !forced && strings.TrimSpace(os.Getenv("CLICOLOR")) == "0" {
		return termenv.Ascii
	}

	termName := strings.ToLower(strings.TrimSpace(os.Getenv("TERM")))
	if !forced && termName == "dumb" {
		return termenv.Ascii
	}

	colorTerm := strings.ToLower(strings.TrimSpace(os.Getenv("COLORTERM")))
	if colorTerm == "truecolor" || colorTerm == "24bit" ||
		strings.Contains(colorTerm, "truecolor") || strings.Contains(colorTerm, "24bit") {
		return termenv.TrueColor
	}

	switch strings.ToLower(strings.TrimSpace(os.Getenv("TERM_PROGRAM"))) {
	case "iterm.app", "wezterm", "ghostty", "vscode", "hyper", "alacritty", "kitty", "rio", "warpterminal", "tabby", "mintty":
		return termenv.TrueColor
	case "apple_terminal":
		return termenv.ANSI256
	}

	switch {
	case strings.Contains(termName, "direct"),
		strings.Contains(termName, "truecolor"),
		strings.Contains(termName, "24bit"),
		strings.HasPrefix(termName, "xterm-kitty"),
		strings.HasPrefix(termName, "xterm-ghostty"),
		strings.HasPrefix(termName, "alacritty"),
		strings.HasPrefix(termName, "wezterm"),
		strings.HasPrefix(termName, "foot"),
		strings.HasPrefix(termName, "rio"):
		return termenv.TrueColor
	case strings.Contains(termName, "256color"), strings.Contains(termName, "256"):
		return termenv.ANSI256
	case strings.Contains(termName, "color"),
		strings.Contains(termName, "ansi"),
		strings.Contains(termName, "xterm"),
		strings.Contains(termName, "screen"),
		strings.Contains(termName, "tmux"),
		strings.Contains(termName, "rxvt"),
		strings.Contains(termName, "vt100"),
		strings.Contains(termName, "linux"):
		return termenv.ANSI
	case forced:
		return termenv.ANSI
	case termName == "":
		return termenv.Ascii
	default:
		return termenv.ANSI
	}
}

func detectDarkBackground() bool {
	raw := strings.TrimSpace(os.Getenv("COLORFGBG"))
	if raw == "" {
		return true
	}
	parts := strings.Split(raw, ";")
	bg, err := strconv.Atoi(strings.TrimSpace(parts[len(parts)-1]))
	if err != nil || bg < 0 {
		return true
	}
	if bg <= 15 {
		return bg <= 6 || bg == 8
	}
	return true
}

func startSessionDaemon(cfg *config.Config, evil bool) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return startSessionDaemonExe(exe, cfg, evil)
}

func startSessionDaemonExe(exe string, cfg *config.Config, evil bool) error {
	args := []string{"_session", "--config-dir", cfg.Dir(), "--download-dir", cfg.DownloadDir}
	if evil {
		args = append(args, "--evil")
	}
	if err := session.StartReady(exe, cfg.Dir(), args, sessionStartTimeout); err != nil {
		// If a concurrent launcher won the race while we were starting, the
		// worker may already be serving even though our child exited early.
		if _, statusErr := session.Control(cfg.Dir(), "status"); statusErr == nil {
			return nil
		}
		return fmt.Errorf("could not start the background session; close any older foreground tork first and check %s", filepath.Join(cfg.Dir(), "session", "worker.log"))
	}
	return nil
}

func runSessionUI(cfg *config.Config, target *intake.Target, downloadOverride string, evil bool) error {
	w, h, _ := term.GetSize(os.Stdout.Fd())
	profile, dark := detectTerminalAppearance()
	launch := session.Launch{
		Target: target, DownloadDir: downloadOverride, Evil: evil, Build: sessionBuild(),
		Width: w, Height: h, ColorProfile: int(profile), Dark: dark,
	}
	client, err := session.Attach(cfg.Dir(), launch)
	if err != nil {
		if !sessionUnavailable(err) {
			return err
		}
		if err := startSessionDaemon(cfg, evil); err != nil {
			return err
		}
		client, err = session.Attach(cfg.Dir(), launch)
		if err != nil {
			return err
		}
	}
	info, err := client.Run(tea.WithAltScreen())
	if info != "" {
		fmt.Println(info)
	}
	return err
}

func runSessionDaemon(args []string) error {
	fs := flag.NewFlagSet("_session", flag.ContinueOnError)
	dir := fs.String("config-dir", "", "config directory")
	dlDir := fs.String("download-dir", "", "download directory")
	evil := fs.Bool("evil", false, "never seed new downloads")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dir == "" || fs.NArg() > 0 {
		return errors.New("background session needs --config-dir")
	}
	cfg, err := loadSessionConfig(*dir, false)
	if err != nil {
		return err
	}
	// Register cleanup before engine.New so on shutdown the socket and lock
	// stay owned until eng.Close() releases the piece database.
	var restartAfterUpdate atomic.Bool
	var cleanup func()
	defer func() {
		if cleanup != nil {
			cleanup()
		}
		if restartAfterUpdate.Load() {
			if exe, exeErr := os.Executable(); exeErr == nil {
				if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil {
					exe = resolved
				}
				_ = startSessionDaemonExe(exe, cfg, *evil)
			}
		}
	}()
	legacyDir := cfg.DownloadDir
	if *dlDir != "" {
		if err := cfg.OverrideDownloadDir(*dlDir); err != nil {
			return err
		}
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
	resumeAll(eng, st, cfg, legacyDir)
	if *evil {
		cfg.SeedAfterComplete = false
	}
	providers := enabledProviders(cfg)
	agg := aggregator.New(providers, cfg.SearchTimeout(), 2).WithFilter(provider.ContentFilter{HideNSFW: cfg.HideNSFW})
	store := health.Open(cfg.HealthPath())
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	stopHealth := maybeCheckHealth(ctx, cfg, store, providers, eng, healthWarmup)
	defer stopHealth()
	app := tui.New(cfg, eng, agg, st, store)
	build := sessionBuild()
	hooks := session.Hooks{
		Attach: func(launch session.Launch) (tea.Cmd, error) {
			if launch.Build != "" && launch.Build != build {
				return nil, errors.New("the background session uses an older build; run tork stop, then reopen tork")
			}
			if launch.DownloadDir != "" && filepath.Clean(launch.DownloadDir) != filepath.Clean(cfg.DownloadDir) {
				return nil, errors.New("the background session uses a different download directory; run tork stop before changing -d")
			}
			if launch.Evil && cfg.SeedAfterComplete {
				return nil, errors.New("run tork stop before starting a new --evil session")
			}
			return app.AttachSession(launch.Target)
		},
		Detach:     app.DetachSession,
		Checkpoint: app.CheckpointSession,
		Status:     app.SessionStatus,
	}
	ln, cleanupFn, err := session.Listen(cfg.Dir())
	if err != nil {
		return err
	}
	cleanup = cleanupFn
	apiHandlers, closeAPIStream, isPlaying := buildDaemonAPI(cfg, eng, st)
	defer closeAPIStream()
	stopAutomation := automation.Start(ctx, cfg, func(aCtx context.Context, target, _, category string) error {
		_, err := apiHandlers.Add(aCtx, session.APIAddRequest{Target: target, Category: category})
		return err
	})
	defer stopAutomation()
	stopAPI, apiErr := session.StartAPI(cfg.Dir(), apiHandlers)
	if apiErr == nil {
		defer stopAPI()
	}
	stopUpdater := startAutoUpdater(ctx, cfg, isPlaying, func() {
		restartAfterUpdate.Store(true)
		stop()
	})
	defer stopUpdater()
	return session.Serve(ctx, ln, app, hooks)
}

func runSessionControl(op string, args []string) error {
	fs := flag.NewFlagSet(op, flag.ContinueOnError)
	dir := fs.String("config-dir", "", "config directory")
	asJSON := fs.Bool("json", false, "output detailed session status as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("usage: tork %s [--config-dir DIR] [--json]", op)
	}
	cfg, err := loadSessionConfig(*dir, true)
	if err != nil {
		return err
	}
	if op == "status" && *asJSON {
		api := session.NewAPIClient(cfg.Dir())
		st, err := api.Status(context.Background())
		if err != nil {
			fmt.Println(`{"running":false,"downloads":[]}`)
			return nil
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		return enc.Encode(st)
	}
	frame, err := session.Control(cfg.Dir(), op)
	if sessionUnavailable(err) {
		fmt.Println("No background session running.")
		return nil
	}
	if err != nil {
		return err
	}
	if op == "status" {
		fmt.Printf("Background session running (PID %d) · %s\n", frame.PID, frame.Info)
		if st := updater.ReadCheckedState(cfg.Dir()); updater.Newer(st.Latest, resolveVersion()) {
			fmt.Printf("Update available: %s (current: %s) · run `tork update`\n", st.Latest, resolveVersion())
		}
		return nil
	}
	// Serve holds the stop reply until program shutdown and checkpoint finish;
	// check immediately for socket removal, with a tight 5ms fallback while
	// eng.Close() releases its piece database and unlinks ui.sock.
	sockPath := filepath.Join(cfg.Dir(), "session", "ui.sock")
	if _, err := os.Lstat(sockPath); os.IsNotExist(err) {
		fmt.Println(frame.Info)
		return nil
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
		if _, err := os.Lstat(sockPath); os.IsNotExist(err) {
			fmt.Println(frame.Info)
			return nil
		}
	}
	return errors.New("session is still shutting down; wait before restarting")
}
