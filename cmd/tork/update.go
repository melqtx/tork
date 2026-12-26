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
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/melqtx/tork/internal/config"
	"github.com/melqtx/tork/internal/session"
	"github.com/melqtx/tork/internal/updater"
)

type updateCheckJSON struct {
	Current         string `json:"current"`
	Latest          string `json:"latest"`
	UpdateAvailable bool   `json:"update_available"`
	Mode            string `json:"mode"`
	Executable      string `json:"executable"`
	ManagedBy       string `json:"managed_by,omitempty"`
	ManagedHint     string `json:"managed_hint,omitempty"`
}

func runUpdate(args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	checkOnly := fs.Bool("check", false, "check if a newer release is available without installing")
	targetVer := fs.String("version", "", "install a specific version tag (e.g. v0.6.1)")
	rollback := fs.Bool("rollback", false, "restore the previous binary backup")
	fromSource := fs.Bool("from-source", false, "build from source with Go instead of downloading a release archive")
	localDir := fs.String("local", "", "build and install from a local tork git checkout")
	modeFlag := fs.String("mode", "", "set automatic update mode: auto, notify, or off")
	force := fs.Bool("force", false, "reinstall even if already on the target version")
	noRestart := fs.Bool("no-restart", false, "do not restart a running background session after updating")
	asJSON := fs.Bool("json", false, "print check status as JSON")
	cfgDir := fs.String("config-dir", "", "config directory (default ~/.tork)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return errors.New("usage: tork update [--check] [--version vX.Y.Z] [--rollback] [--from-source] [--local DIR] [--mode auto|notify|off]")
	}

	cfg, err := loadSessionConfig(*cfgDir, true)
	if err != nil {
		return err
	}

	if strings.TrimSpace(*modeFlag) != "" {
		saved, err := config.SetUpdatesMode(cfg.Dir(), *modeFlag)
		if err != nil {
			return err
		}
		fmt.Printf("Automatic updates set to %q in %s\n", saved, cfg.ConfigPath())
		if !*checkOnly && *targetVer == "" && !*rollback && !*fromSource && *localDir == "" && !*force {
			return nil
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate current binary: %w", err)
	}
	resolvedExe, err := filepath.EvalSymlinks(exePath)
	if err != nil {
		resolvedExe = exePath
	}

	if *rollback {
		return runUpdateRollback(ctx, cfg, resolvedExe, *noRestart)
	}

	current := resolveVersion()
	cl := updater.NewClient(cfg.ProxyHTTPClient())

	// Local checkout build does not require hitting GitHub unless a version is absent.
	if strings.TrimSpace(*localDir) != "" {
		absLocal, err := filepath.Abs(*localDir)
		if err != nil {
			return err
		}
		tag := strings.TrimSpace(*targetVer)
		if tag == "" {
			tag = current
		}
		return installStagedUpdate(ctx, cfg, resolvedExe, current, tag, *noRestart, func(stageDir string) (string, string, error) {
			fmt.Fprintf(os.Stderr, "tork: building from local checkout %s…\n", absLocal)
			bin, err := updater.BuildFromSource(ctx, updater.DefaultRepo, tag, absLocal, stageDir)
			return bin, "local source", err
		})
	}

	wantTag := strings.TrimSpace(*targetVer)
	if wantTag != "" {
		wantTag, err = updater.NormalizeTag(wantTag)
		if err != nil {
			return err
		}
	} else {
		wantTag, err = cl.LatestTag(ctx)
		if err != nil {
			return err
		}
		st := updater.ReadCheckedState(cfg.Dir())
		st.Latest = wantTag
		st.CheckedAt = time.Now().Unix()
		st.FailedAt = 0
		_ = updater.WriteCheckedState(cfg.Dir(), st)
	}

	isNewer := updater.Newer(wantTag, current)
	sameVersion := false
	if cv, ok1 := updater.ParseVersion(current); ok1 {
		if wv, ok2 := updater.ParseVersion(wantTag); ok2 && cv == wv {
			sameVersion = true
		}
	}

	if *checkOnly {
		managed := updater.DetectManagedInstall(resolvedExe)
		if *asJSON {
			out := updateCheckJSON{
				Current:         current,
				Latest:          wantTag,
				UpdateAvailable: isNewer,
				Mode:            cfg.UpdatesMode(),
				Executable:      resolvedExe,
			}
			if managed != nil {
				out.ManagedBy = managed.Manager
				out.ManagedHint = managed.Hint
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetEscapeHTML(false)
			return enc.Encode(out)
		}
		fmt.Printf("Current: %s\nLatest:  %s\nMode:    %s\nBinary:  %s\n", current, wantTag, cfg.UpdatesMode(), resolvedExe)
		if managed != nil {
			fmt.Printf("Note:    managed by %s (%s)\n", managed.Manager, managed.Hint)
		}
		if isNewer {
			fmt.Printf("Update available! Run `tork update` to install %s.\n", wantTag)
		} else {
			fmt.Println("tork is up to date.")
		}
		return nil
	}

	if sameVersion && !*force && *targetVer == "" {
		fmt.Printf("tork %s is already up to date.\n", current)
		return nil
	}
	if !isNewer && !*force && *targetVer == "" {
		if _, ok := updater.ParseVersion(current); ok {
			fmt.Printf("tork %s is already at or newer than %s (use --force to reinstall).\n", current, wantTag)
			return nil
		}
	}

	if managed := updater.DetectManagedInstall(resolvedExe); managed != nil {
		return managed
	}

	return installStagedUpdate(ctx, cfg, resolvedExe, current, wantTag, *noRestart, func(stageDir string) (string, string, error) {
		if !*fromSource {
			fmt.Fprintf(os.Stderr, "tork: downloading %s for %s/%s…\n", wantTag, runtime.GOOS, runtime.GOARCH)
			bin, err := cl.DownloadAndVerify(ctx, wantTag, runtime.GOOS, runtime.GOARCH, stageDir)
			if err == nil {
				return bin, "verified release binary", nil
			}
			if !errors.Is(err, updater.ErrNoReleaseAsset) {
				return "", "", err
			}
			fmt.Fprintf(os.Stderr, "tork: no prebuilt archive attached to %s yet; building from source via Go…\n", wantTag)
		} else {
			fmt.Fprintf(os.Stderr, "tork: building %s from source via Go…\n", wantTag)
		}
		bin, err := updater.BuildFromSource(ctx, updater.DefaultRepo, wantTag, "", stageDir)
		return bin, "Go source build", err
	})
}

func installStagedUpdate(
	ctx context.Context,
	cfg *config.Config,
	resolvedExe, current, wantTag string,
	noRestart bool,
	prepare func(stageDir string) (stagedBin, method string, err error),
) error {
	stageDir, err := os.MkdirTemp("", "tork-update-stage-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stageDir)

	stagedBin, method, err := prepare(stageDir)
	if err != nil {
		return err
	}

	verOut, err := updater.SmokeTest(ctx, stagedBin)
	if err != nil {
		return fmt.Errorf("downloaded binary failed self-check: %w", err)
	}

	wasRunning := isSessionRunning(cfg.Dir())
	if wasRunning {
		fmt.Fprintln(os.Stderr, "tork: stopping background session before swapping binary…")
		if err := stopSessionForUpdate(cfg.Dir()); err != nil {
			return fmt.Errorf("stop background session: %w", err)
		}
	}

	bakState, err := updater.BackupState(cfg.Dir(), current)
	if err != nil {
		return fmt.Errorf("backup state.json: %w", err)
	}

	backupBin, err := updater.ReplaceExecutable(resolvedExe, stagedBin)
	if err != nil {
		return err
	}

	st := updater.ReadCheckedState(cfg.Dir())
	st.Latest = wantTag
	st.CheckedAt = time.Now().Unix()
	st.InstalledVersion = verOut
	st.InstalledAt = time.Now().Unix()
	st.InstallFailedAt = 0
	if st.Refused == wantTag {
		st.Refused = ""
	}
	_ = updater.WriteCheckedState(cfg.Dir(), st)

	fmt.Printf("Updated to %s (%s)\n", verOut, method)
	fmt.Printf("Binary:  %s (backup: %s)\n", resolvedExe, backupBin)
	if bakState != "" {
		fmt.Printf("State:   backed up to %s\n", bakState)
	}

	if wasRunning && !noRestart {
		fmt.Fprintln(os.Stderr, "tork: restarting background session…")
		if err := startSessionDaemonExe(resolvedExe, cfg, false); err != nil {
			fmt.Fprintf(os.Stderr, "tork: updated cleanly, but could not auto-restart session: %v\n", err)
		} else {
			fmt.Println("Session: restarted cleanly.")
		}
	}
	return nil
}

func runUpdateRollback(ctx context.Context, cfg *config.Config, resolvedExe string, noRestart bool) error {
	wasRunning := isSessionRunning(cfg.Dir())
	if wasRunning {
		fmt.Fprintln(os.Stderr, "tork: stopping background session before rollback…")
		if err := stopSessionForUpdate(cfg.Dir()); err != nil {
			return fmt.Errorf("stop background session: %w", err)
		}
	}
	verOut, err := updater.RollbackExecutable(ctx, resolvedExe)
	if err != nil {
		return err
	}
	fmt.Printf("Rolled back %s to %s\n", resolvedExe, verOut)
	if wasRunning && !noRestart {
		if err := startSessionDaemonExe(resolvedExe, cfg, false); err != nil {
			fmt.Fprintf(os.Stderr, "tork: rolled back, but could not auto-restart session: %v\n", err)
		} else {
			fmt.Println("Session: restarted cleanly.")
		}
	}
	return nil
}

func isSessionRunning(configDir string) bool {
	if runtime.GOOS == "windows" {
		return false
	}
	_, err := session.Control(configDir, "status")
	return err == nil
}

func stopSessionForUpdate(configDir string) error {
	_, err := session.Control(configDir, "stop")
	if sessionUnavailable(err) {
		return nil
	}
	if err != nil {
		return err
	}
	sockPath := filepath.Join(configDir, "session", "ui.sock")
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, statErr := os.Lstat(sockPath); os.IsNotExist(statErr) {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errors.New("timed out waiting for background session to stop")
}

// startAutoUpdater runs a lightweight background release checker inside the
// session daemon. In "notify" mode it caches update metadata in update.json;
// in "auto" mode it stages, verifies, and applies prebuilt release binaries
// only when nothing is actively streaming, then signals the daemon to restart.
func startAutoUpdater(
	ctx context.Context,
	cfg *config.Config,
	isPlaying func() bool,
	requestRestart func(),
) func() {
	mode := cfg.UpdatesMode()
	current := resolveVersion()
	if mode == "off" || current == "dev" {
		return func() {}
	}
	if _, ok := updater.ParseVersion(current); !ok {
		return func() {}
	}
	exePath, err := os.Executable()
	if err != nil {
		return func() {}
	}
	resolvedExe, err := filepath.EvalSymlinks(exePath)
	if err != nil {
		resolvedExe = exePath
	}
	if mode == "auto" && updater.DetectManagedInstall(resolvedExe) != nil {
		// Managed installs (Homebrew/Nix) still check & notify, never overwrite store.
		mode = "notify"
	}

	uCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	var triggered atomic.Bool

	go func() {
		defer close(done)
		// Warmup delay so startup stays zero-overhead.
		select {
		case <-time.After(45 * time.Second):
		case <-uCtx.Done():
			return
		}

		cl := updater.NewClient(cfg.ProxyHTTPClient())
		runOnce := func() {
			if triggered.Load() {
				return
			}
			now := time.Now().Unix()
			st := updater.ReadCheckedState(cfg.Dir())
			if st.CheckedAt > 0 && now-st.CheckedAt < int64(updater.CheckInterval.Seconds()) {
				// Still check if a previously discovered newer release can be installed now.
				if mode != "auto" || !updater.Newer(st.Latest, current) || st.Refused == st.Latest {
					return
				}
				if st.InstallFailedAt > 0 && now-st.InstallFailedAt < int64(time.Hour.Seconds()) {
					return
				}
			} else {
				tag, err := cl.LatestTag(uCtx)
				if err != nil {
					st.FailedAt = now
					_ = updater.WriteCheckedState(cfg.Dir(), st)
					return
				}
				st.Latest = tag
				st.CheckedAt = now
				st.FailedAt = 0
				_ = updater.WriteCheckedState(cfg.Dir(), st)
			}

			if mode != "auto" || !updater.Newer(st.Latest, current) || st.Refused == st.Latest {
				return
			}
			if isPlaying != nil && isPlaying() {
				// Never interrupt an active video stream; retry on the next tick.
				return
			}

			stageDir, err := os.MkdirTemp("", "tork-autoupdate-*")
			if err != nil {
				return
			}
			defer os.RemoveAll(stageDir)

			stagedBin, err := cl.DownloadAndVerify(uCtx, st.Latest, runtime.GOOS, runtime.GOARCH, stageDir)
			if err != nil {
				if !errors.Is(err, updater.ErrNoReleaseAsset) {
					st.InstallFailedAt = time.Now().Unix()
					_ = updater.WriteCheckedState(cfg.Dir(), st)
				}
				return
			}
			verOut, err := updater.SmokeTest(uCtx, stagedBin)
			if err != nil {
				// Refuse broken release permanently so we never loop on it.
				st.Refused = st.Latest
				st.InstallFailedAt = time.Now().Unix()
				_ = updater.WriteCheckedState(cfg.Dir(), st)
				return
			}
			// Re-check playback right before swapping.
			if isPlaying != nil && isPlaying() {
				return
			}
			if _, err := updater.BackupState(cfg.Dir(), current); err != nil {
				return
			}
			if _, err := updater.ReplaceExecutable(resolvedExe, stagedBin); err != nil {
				st.InstallFailedAt = time.Now().Unix()
				_ = updater.WriteCheckedState(cfg.Dir(), st)
				return
			}
			st.InstalledVersion = verOut
			st.InstalledAt = time.Now().Unix()
			st.InstallFailedAt = 0
			_ = updater.WriteCheckedState(cfg.Dir(), st)
			if triggered.CompareAndSwap(false, true) && requestRestart != nil {
				requestRestart()
			}
		}

		runOnce()
		ticker := time.NewTicker(15 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				runOnce()
			case <-uCtx.Done():
				return
			}
		}
	}()

	return func() {
		cancel()
		<-done
	}
}
