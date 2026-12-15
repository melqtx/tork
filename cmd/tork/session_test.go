package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/melqtx/tork/internal/config"
	"github.com/melqtx/tork/internal/session"
	"github.com/melqtx/tork/internal/state"
	"github.com/muesli/termenv"
	"gopkg.in/yaml.v3"
)

// Launch the real persistent engine/event loop in a separate process. The
// parent test only acts as a terminal client and a local, gated HTTP source.
func TestSessionWorkerProcess(t *testing.T) {
	if os.Getenv("TORK_SESSION_TEST_WORKER") != "1" {
		return
	}
	if err := runSessionDaemon([]string{"--config-dir", os.Getenv("TORK_SESSION_TEST_DIR")}); err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, timeout time.Duration, check func() bool, failure string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal(failure)
}

func TestDownloadContinuesWithUIClosedAndSurvivesWorkerRestart(t *testing.T) {
	if !session.Supported {
		t.Skip("persistent sessions require Unix sockets")
	}
	dir, err := os.MkdirTemp("/tmp", "tork-worker-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	payload := bytes.Repeat([]byte("a transfer that outlives its terminal\n"), 32768)
	digest := fmt.Sprintf("%x", sha256.Sum256(payload))
	gate := make(chan struct{})
	var release sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		if r.Method == http.MethodHead {
			return
		}
		if _, err := w.Write(payload[:65536]); err != nil {
			return
		}
		w.(http.Flusher).Flush()
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write(payload[65536:])
	}))
	t.Cleanup(func() { release.Do(func() { close(gate) }); srv.Close() })
	cfg := config.Default(dir)
	cfg.DownloadDir = filepath.Join(dir, "downloads")
	cfg.Health.Enabled = false
	cfg.Direct.EnableChunking = false
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.ConfigPath(), data, 0600); err != nil {
		t.Fatal(err)
	}
	name := "payload.bin"
	st := &state.State{Entries: []state.Entry{{Magnet: srv.URL + "/payload.bin", Name: name, DownloadDir: cfg.DownloadDir, DataPath: filepath.Join(cfg.DownloadDir, name), SHA256: digest, ExpectedSize: int64(len(payload)), AddedAt: time.Now().UTC(), Seed: state.Bool(false)}}}
	if err := st.Save(cfg.StatePath()); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TORK_SESSION_TEST_WORKER", "1")
	t.Setenv("TORK_SESSION_TEST_DIR", dir)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	start := func() {
		t.Helper()
		if err := session.Start(exe, dir, []string{"-test.run=^TestSessionWorkerProcess$"}); err != nil {
			t.Fatal(err)
		}
		eventually(t, 10*time.Second, func() bool { _, err := session.Control(dir, "status"); return err == nil }, "worker never became ready")
	}
	stop := func() {
		_, _ = session.Control(dir, "stop")
		eventually(t, 10*time.Second, func() bool { _, err := os.Lstat(filepath.Join(dir, "session", "ui.sock")); return os.IsNotExist(err) }, "worker failed to release engine ownership")
	}
	t.Cleanup(stop)
	start()
	path := filepath.Join(cfg.DownloadDir, name)
	eventually(t, 5*time.Second, func() bool { fi, err := os.Stat(path + ".part"); return err == nil && fi.Size() >= 65536 }, "transfer never started")
	launch := session.Launch{Width: 100, Height: 30, ColorProfile: 3, Dark: true}
	c, err := session.Attach(dir, launch)
	if err != nil {
		t.Fatal(err)
	}
	if c.Initial().PID == os.Getpid() {
		t.Fatal("worker shares the terminal process")
	}
	if strings.Contains(c.Initial().View, "tork  ·  home") {
		t.Fatal("home still has duplicate header")
	}
	if err := c.SendKey(tea.KeyMsg{Type: tea.KeyCtrlC}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatal("UI quit failed")
		}
		f, err := c.Read()
		if err != nil {
			t.Fatal(err)
		}
		if f.Quit {
			break
		}
	}
	c.Close()
	status, err := session.Control(dir, "status")
	if err != nil || !strings.Contains(status.Info, "1 active") || !strings.Contains(status.Info, "UI closed") {
		t.Fatalf("worker stopped with UI: %+v %v", status, err)
	}
	release.Do(func() { close(gate) })
	eventually(t, 5*time.Second, func() bool { data, err := os.ReadFile(path); return err == nil && bytes.Equal(data, payload) }, "download did not finish without a UI")
	c, err = session.Attach(dir, launch)
	if err != nil {
		t.Fatal(err)
	}
	if c.Initial().PID != status.PID {
		t.Fatal("reattach restarted the engine")
	}
	c.Close() // abrupt terminal closure also leaves the worker alive
	stop()
	saved, err := state.Load(cfg.StatePath())
	if err != nil || len(saved.Entries) != 1 || !saved.Entries[0].Done {
		t.Fatalf("completed download not persisted: %+v %v", saved, err)
	}
	start()
	c, err = session.Attach(dir, launch)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if !strings.Contains(c.Initial().View, "saved download") {
		t.Fatal("worker restart lost saved downloads")
	}
	if data, err := os.ReadFile(path); err != nil || fmt.Sprintf("%x", sha256.Sum256(data)) != digest {
		t.Fatal("worker restart changed the payload")
	}
}

func TestDetectTerminalAppearance(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{"NO_COLOR", "CLICOLOR", "CLICOLOR_FORCE", "COLORTERM", "TERM_PROGRAM", "TERM", "COLORFGBG"} {
			t.Setenv(k, "")
		}
	}

	tests := []struct {
		name        string
		env         map[string]string
		wantProfile termenv.Profile
		wantDark    bool
	}{
		{
			name:        "COLORTERM truecolor with dark COLORFGBG",
			env:         map[string]string{"COLORTERM": "truecolor", "TERM": "xterm-256color", "COLORFGBG": "15;0"},
			wantProfile: termenv.TrueColor,
			wantDark:    true,
		},
		{
			name:        "COLORTERM 24bit with light COLORFGBG",
			env:         map[string]string{"COLORTERM": "24bit", "COLORFGBG": "0;15"},
			wantProfile: termenv.TrueColor,
			wantDark:    false,
		},
		{
			name:        "COLORFGBG 3-field dark and light",
			env:         map[string]string{"TERM": "xterm-256color", "COLORFGBG": "0;default;7"},
			wantProfile: termenv.ANSI256,
			wantDark:    false,
		},
		{
			name:        "COLORFGBG bright black (8) is dark",
			env:         map[string]string{"TERM": "xterm-256color", "COLORFGBG": "15;8"},
			wantProfile: termenv.ANSI256,
			wantDark:    true,
		},
		{
			name:        "COLORFGBG invalid falls back to dark",
			env:         map[string]string{"TERM": "xterm-256color", "COLORFGBG": "default;default"},
			wantProfile: termenv.ANSI256,
			wantDark:    true,
		},
		{
			name:        "NO_COLOR disables color even with COLORTERM",
			env:         map[string]string{"NO_COLOR": "1", "COLORTERM": "truecolor", "TERM": "xterm-256color", "COLORFGBG": "0;15"},
			wantProfile: termenv.Ascii,
			wantDark:    false,
		},
		{
			name:        "empty NO_COLOR does not disable color",
			env:         map[string]string{"NO_COLOR": "", "COLORTERM": "truecolor"},
			wantProfile: termenv.TrueColor,
			wantDark:    true,
		},
		{
			name:        "TERM_PROGRAM iTerm.app implies truecolor",
			env:         map[string]string{"TERM_PROGRAM": "iTerm.app", "TERM": "xterm-256color"},
			wantProfile: termenv.TrueColor,
			wantDark:    true,
		},
		{
			name:        "TERM_PROGRAM Apple_Terminal implies ANSI256",
			env:         map[string]string{"TERM_PROGRAM": "Apple_Terminal", "TERM": "xterm-256color"},
			wantProfile: termenv.ANSI256,
			wantDark:    true,
		},
		{
			name:        "TERM xterm-kitty implies truecolor",
			env:         map[string]string{"TERM": "xterm-kitty"},
			wantProfile: termenv.TrueColor,
			wantDark:    true,
		},
		{
			name:        "TERM tmux-256color implies ANSI256",
			env:         map[string]string{"TERM": "tmux-256color"},
			wantProfile: termenv.ANSI256,
			wantDark:    true,
		},
		{
			name:        "TERM xterm implies ANSI",
			env:         map[string]string{"TERM": "xterm"},
			wantProfile: termenv.ANSI,
			wantDark:    true,
		},
		{
			name:        "TERM dumb implies Ascii",
			env:         map[string]string{"TERM": "dumb", "COLORTERM": "truecolor"},
			wantProfile: termenv.Ascii,
			wantDark:    true,
		},
		{
			name:        "CLICOLOR=0 disables color unless forced",
			env:         map[string]string{"CLICOLOR": "0", "TERM": "xterm-256color"},
			wantProfile: termenv.Ascii,
			wantDark:    true,
		},
		{
			name:        "CLICOLOR_FORCE overrides CLICOLOR=0",
			env:         map[string]string{"CLICOLOR": "0", "CLICOLOR_FORCE": "1", "TERM": "xterm-256color"},
			wantProfile: termenv.ANSI256,
			wantDark:    true,
		},
		{
			name:        "empty env defaults to Ascii and dark",
			env:         map[string]string{},
			wantProfile: termenv.Ascii,
			wantDark:    true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			gotProfile, gotDark := detectTerminalAppearance()
			if gotProfile != tc.wantProfile || gotDark != tc.wantDark {
				t.Fatalf("detectTerminalAppearance() = (%v, %v), want (%v, %v)", gotProfile, gotDark, tc.wantProfile, tc.wantDark)
			}
		})
	}
}

func TestSessionStartReadyEnablesImmediateDirectAttach(t *testing.T) {
	if !session.Supported {
		t.Skip("persistent sessions require Unix sockets")
	}
	dir, err := os.MkdirTemp("/tmp", "tork-ready-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })

	cfg := config.Default(dir)
	cfg.DownloadDir = filepath.Join(dir, "downloads")
	cfg.Health.Enabled = false
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.ConfigPath(), data, 0600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("TORK_SESSION_TEST_WORKER", "1")
	t.Setenv("TORK_SESSION_TEST_DIR", dir)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_, _ = session.Control(dir, "stop")
		eventually(t, 10*time.Second, func() bool {
			_, err := os.Lstat(filepath.Join(dir, "session", "ui.sock"))
			return os.IsNotExist(err)
		}, "worker failed to clean up socket")
	})

	if err := session.StartReady(exe, dir, []string{"-test.run=^TestSessionWorkerProcess$"}, 10*time.Second); err != nil {
		t.Fatalf("StartReady failed: %v", err)
	}

	// Because Serve signals TORK_READY_FD only after Listen and accept-loop
	// startup, Attach must succeed immediately with zero polling or sleep.
	c, err := session.Attach(dir, session.Launch{Width: 100, Height: 30, ColorProfile: int(termenv.TrueColor), Dark: true})
	if err != nil {
		t.Fatalf("immediate Attach after StartReady failed: %v", err)
	}
	if c.Initial().PID == os.Getpid() || c.Initial().PID <= 0 {
		c.Close()
		t.Fatalf("unexpected worker PID: %d", c.Initial().PID)
	}
	c.Close()
}
