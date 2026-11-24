package session

import (
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

type burstMsg struct{ val int }
type noopMsg struct{}

type pacerTestModel struct {
	val       int
	viewCalls atomic.Int32
	attached  atomic.Bool
	events    chan bool
}

func (m *pacerTestModel) Init() tea.Cmd { return nil }
func (m *pacerTestModel) SetAttached(v bool) {
	m.attached.Store(v)
	if m.events != nil {
		select {
		case m.events <- v:
		default:
		}
	}
}
func (m *pacerTestModel) View() string {
	m.viewCalls.Add(1)
	return fmt.Sprintf("val=%d", m.val)
}
func (m *pacerTestModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case burstMsg:
		m.val++
	case noopMsg:
	case tea.KeyMsg:
		if msg.String() == "b" {
			cmds := make([]tea.Cmd, 200)
			for i := 1; i <= 200; i++ {
				v := i
				cmds[i-1] = func() tea.Msg { return burstMsg{val: v} }
			}
			return m, tea.Batch(cmds...)
		}
		if msg.String() == "n" {
			cmds := make([]tea.Cmd, 30)
			for i := range cmds {
				cmds[i] = func() tea.Msg { return noopMsg{} }
			}
			return m, tea.Batch(cmds...)
		}
	}
	return m, nil
}

func TestFramePacerCoalescesBurstsAndDeduplicatesIdenticalViews(t *testing.T) {
	model := &pacerTestModel{events: make(chan bool, 8)}
	dir, _ := testServer(t, Hooks{}, model)

	// While detached, model must not be rendered at all.
	time.Sleep(20 * time.Millisecond)
	if calls := model.viewCalls.Load(); calls != 0 {
		t.Fatalf("View() called %d times while detached, want 0", calls)
	}

	c, err := Attach(dir, Launch{Width: 80, Height: 24})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	select {
	case got := <-model.events:
		if !got {
			t.Fatal("expected SetAttached(true) on attach")
		}
	case <-time.After(time.Second):
		t.Fatal("SetAttached(true) was not called")
	}

	// Trigger a burst of 200 messages; pacer should coalesce them to a tiny number of View() calls.
	before := model.viewCalls.Load()
	if err := c.SendKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("b")}); err != nil {
		t.Fatal(err)
	}
	readUntil(t, c, func(f Frame) bool { return f.View == "val=200" })
	delta := model.viewCalls.Load() - before
	if delta >= 40 {
		t.Fatalf("burst of 200 messages triggered %d View() calls; expected 60Hz coalescing", delta)
	}

	// Trigger 30 no-op messages; deduplication must prevent sending duplicate frames.
	if err := c.SendKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("n")}); err != nil {
		t.Fatal(err)
	}
	c.wire.conn.SetReadDeadline(time.Now().Add(60 * time.Millisecond))
	if f, err := c.Read(); err == nil {
		t.Fatalf("expected no duplicate frame on identical view, got %+v", f)
	}
	c.wire.conn.SetReadDeadline(time.Time{})

	// Detach by closing socket -> SetAttached(false) must fire.
	c.Close()
	select {
	case got := <-model.events:
		if got {
			t.Fatal("expected SetAttached(false) on detach")
		}
	case <-time.After(time.Second):
		t.Fatal("SetAttached(false) was not called on detach")
	}
}

func TestStopCheckpointsOnceAndWaitsForCleanup(t *testing.T) {
	var saves atomic.Int32
	dir, _ := testServer(t, Hooks{
		Checkpoint: func() error {
			saves.Add(1)
			return nil
		},
	})
	f, err := Control(dir, "stop")
	if err != nil || !strings.Contains(f.Info, "stopped") {
		t.Fatalf("stop = %+v, %v", f, err)
	}
	// Listener must already be closed and cleanup completed before stop returned.
	if _, err := Control(dir, "status"); err == nil {
		t.Fatal("session still accepted status after stop returned")
	}
	if got := saves.Load(); got != 1 {
		t.Fatalf("Checkpoint called %d times on stop, want 1", got)
	}
}

func TestWireBinaryViewFramePreservesANSIAndRejectsOversized(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()

	wa, wb := newWire(a), newWire(b)
	ansi := strings.Repeat("\x1b[38;2;120;200;255mHello\x1b[0m │ \x1b[1mWorld\x1b[0m\n", 400)
	want := Frame{PID: 4242, View: ansi}

	errCh := make(chan error, 1)
	go func() { errCh <- wa.write(want) }()

	var got Frame
	if err := wb.read(&got); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	if got.PID != want.PID || got.View != want.View {
		t.Fatalf("binary view frame mismatch: pid=%d len=%d want len=%d", got.PID, len(got.View), len(want.View))
	}

	// Dedicated clipboard frame round-trip (raw binary without JSON escaping).
	clipWant := Frame{PID: 4242, Clipboard: &Clipboard{ID: 7, Text: "magnet:?xt=urn:btih:abc\n\"quoted\"\\raw"}}
	go func() { errCh <- wa.write(clipWant) }()
	var clipGot Frame
	if err := wb.read(&clipGot); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	if clipGot.Clipboard == nil || clipGot.Clipboard.ID != 7 || clipGot.Clipboard.Text != clipWant.Clipboard.Text {
		t.Fatalf("binary clipboard frame mismatch: %+v", clipGot)
	}

	// Oversized view frame is rejected before write.
	huge := Frame{View: strings.Repeat("x", maxMessage+1)}
	if err := wa.write(huge); err == nil {
		t.Fatal("expected oversized frame to be rejected")
	}
}

func TestTerminalModelWriteQueueIsNonBlockingUnderBackpressure(t *testing.T) {
	terminal, server := net.Pipe()
	defer terminal.Close()
	defer server.Close()

	c := &Client{wire: newWire(terminal)}
	m := &terminalModel{client: c}
	m.ensureSender()
	defer m.closeSender()

	// Nobody is reading from server; sending keystrokes must never block Update().
	start := time.Now()
	for i := 0; i < 300; i++ {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("Update blocked under socket backpressure: %v", elapsed)
	}
}

func BenchmarkWireViewFrame32KB(b *testing.B) {
	// Realistic 32 KiB ANSI TUI view with heavy escape sequences.
	view := strings.Repeat("\x1b[38;2;120;200;255m● Ubuntu 24.04.2 LTS\x1b[0m  \x1b[2m4.2 GiB · 142 seeders\x1b[0m\n", 420)
	frame := Frame{PID: 1234, View: view}

	a, c := net.Pipe()
	defer a.Close()
	defer c.Close()
	wa, wc := newWire(a), newWire(c)

	done := make(chan error, 1)
	go func() {
		var f Frame
		for i := 0; i < b.N; i++ {
			if err := wc.read(&f); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()

	b.SetBytes(int64(len(view)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := wa.write(frame); err != nil {
			b.Fatal(err)
		}
	}
	if err := <-done; err != nil {
		b.Fatal(err)
	}
}
