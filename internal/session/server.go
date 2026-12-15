package session

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
)

const (
	frameInterval         = 16 * time.Millisecond // 60Hz frame pacer
	inputFlushMinInterval = 8 * time.Millisecond  // immediate flush on key/resize if >= 8ms since last flush
)

// AttachmentAware is an optional interface a served tea.Model can implement to
// be notified when a terminal UI attaches or detaches, allowing it to lower
// tick frequency and skip UI projections while headless.
type AttachmentAware interface {
	SetAttached(bool)
}

type Hooks struct {
	Attach     func(Launch) (tea.Cmd, error)
	Detach     func() tea.Cmd
	Checkpoint func() error
	Status     func() string
}

type peer struct {
	wire     *wire
	frames   chan Frame // view frames (coalesced, latest wins)
	ctrl     chan Frame // dedicated clipboard / quit / error frames (prioritized)
	alive    atomic.Bool
	done     chan struct{}
	finished chan struct{}
}

func (p *peer) send(f Frame) {
	select {
	case p.frames <- f:
		return
	default:
	}
	select {
	case <-p.frames:
	default:
	}
	select {
	case p.frames <- f:
	default:
	}
}

func (p *peer) sendControl(f Frame) {
	if p.ctrl == nil {
		p.send(f)
		return
	}
	select {
	case p.ctrl <- f:
	default:
		// If control channel is saturated (wedged peer), drop oldest to avoid
		// stalling the application event loop.
		select {
		case <-p.ctrl:
		default:
		}
		select {
		case p.ctrl <- f:
		default:
		}
	}
}

type attachMsg struct {
	peer   *peer
	launch Launch
}
type detachMsg struct{ peer *peer }
type inputMsg struct {
	peer *peer
	msg  tea.Msg
}
type controlMsg struct {
	op      string
	reply   chan Frame
	written chan struct{}
}
type flushFrameMsg struct{}

type ownerModel struct {
	model        tea.Model
	hooks        Hooks
	peer         *peer
	stopping     bool
	checkpointed atomic.Bool
	clipboard    []pendingClipboard
	clipboardSeq uint64

	viewDirty         bool
	flushScheduled    bool
	lastFlushAt       time.Time
	lastPublishedView string
	hasPublished      bool
}

func (m *ownerModel) Init() tea.Cmd { return m.wrap(m.model.Init(), nil) }
func (m *ownerModel) View() string  { return "" }

func (m *ownerModel) notifyAttached(attached bool) {
	if aa, ok := m.model.(AttachmentAware); ok {
		aa.SetAttached(attached)
	}
}

// Keep a quit from the application local to the terminal connection. The
// persistent event loop and transfers only stop on the explicit stop command.
func (m *ownerModel) wrap(cmd tea.Cmd, p *peer) tea.Cmd {
	if cmd == nil {
		return nil
	}
	return func() tea.Msg {
		switch msg := cmd().(type) {
		case ClipboardRequest:
			return clipboardRequestMsg{peer: p, request: msg}
		case tea.QuitMsg:
			return detachMsg{p}
		case tea.BatchMsg:
			batch := make(tea.BatchMsg, len(msg))
			for i, c := range msg {
				batch[i] = m.wrap(c, p)
			}
			return batch
		default:
			return msg
		}
	}
}

// publishNow renders the current view and sends it only if it changed since
// the last frame published to this peer.
func (m *ownerModel) publishNow() {
	if m.peer == nil || !m.peer.alive.Load() {
		m.viewDirty = false
		return
	}
	view := m.model.View()
	m.viewDirty = false
	m.lastFlushAt = time.Now()
	if m.hasPublished && view == m.lastPublishedView {
		return
	}
	m.lastPublishedView = view
	m.hasPublished = true
	m.peer.send(Frame{View: view, PID: os.Getpid()})
}

// markDirty schedules a 60Hz coalesced frame flush, or flushes immediately on
// interactive input (KeyMsg/WindowSizeMsg) if >= 8ms have elapsed, or after an
// idle interval >= 16ms. When no terminal is attached, View() is skipped.
func (m *ownerModel) markDirty(interactive bool) tea.Cmd {
	if m.peer == nil || !m.peer.alive.Load() {
		return nil
	}
	m.viewDirty = true
	since := time.Since(m.lastFlushAt)
	if !m.hasPublished || since >= frameInterval || (interactive && since >= inputFlushMinInterval) {
		m.publishNow()
		return nil
	}
	if m.flushScheduled {
		return nil
	}
	m.flushScheduled = true
	wait := frameInterval - since
	if wait <= 0 {
		wait = time.Millisecond
	}
	return tea.Tick(wait, func(time.Time) tea.Msg { return flushFrameMsg{} })
}

func combineCmd(a, b tea.Cmd) tea.Cmd {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return tea.Batch(a, b)
}

func (m *ownerModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case flushFrameMsg:
		m.flushScheduled = false
		if m.viewDirty {
			m.publishNow()
		}
		return m, nil
	case clipboardRequestMsg:
		return m, m.wrap(m.requestClipboard(msg), msg.peer)
	case clipboardRetryMsg:
		return m, m.wrap(m.retryClipboard(uint64(msg)), m.peer)
	case clipboardAckMsg:
		if msg.peer != m.peer || len(m.clipboard) == 0 || m.clipboard[0].peer != msg.peer || m.clipboard[0].ID != msg.id {
			return m, nil
		}
		var err error
		if !msg.ok {
			err = errors.New("terminal clipboard write failed")
		}
		return m, m.wrap(m.finishClipboard(msg.id, err), msg.peer)
	case clipboardExpiredMsg:
		return m, m.wrap(m.finishClipboard(uint64(msg), errors.New("terminal clipboard did not respond; retry the copy")), m.peer)
	case attachMsg:
		if m.stopping {
			msg.peer.sendControl(Frame{Error: "background session is shutting down; wait before reopening tork"})
			return m, nil
		}
		if m.peer != nil && m.peer.alive.Load() {
			msg.peer.sendControl(Frame{Error: "another terminal is attached; close that UI first"})
			return m, nil
		}
		var cmd tea.Cmd
		var err error
		if m.hooks.Attach != nil {
			cmd, err = m.hooks.Attach(msg.launch)
		}
		if err != nil {
			msg.peer.sendControl(Frame{Error: err.Error()})
			return m, nil
		}
		cancelClipboard := m.cancelClipboard()
		m.peer = msg.peer
		m.hasPublished = false
		m.lastPublishedView = ""
		m.viewDirty = false
		m.notifyAttached(true)
		if msg.launch.ColorProfile >= int(termenv.TrueColor) && msg.launch.ColorProfile <= int(termenv.Ascii) {
			lipgloss.SetColorProfile(termenv.Profile(msg.launch.ColorProfile))
		}
		lipgloss.SetHasDarkBackground(msg.launch.Dark)
		var resize tea.Cmd
		m.model, resize = m.model.Update(tea.WindowSizeMsg{Width: boundedWidth(msg.launch.Width), Height: boundedHeight(msg.launch.Height)})
		m.publishNow()
		return m, m.wrap(tea.Batch(cancelClipboard, cmd, resize), m.peer)
	case detachMsg:
		if m.peer == nil || m.peer != msg.peer {
			return m, nil
		}
		m.peer.sendControl(Frame{Quit: true, Info: "UI closed. Downloads and seeding continue in the background. Reopen tork to reconnect; use tork stop to stop transfers."})
		m.peer = nil
		m.hasPublished = false
		m.lastPublishedView = ""
		m.viewDirty = false
		m.notifyAttached(false)
		cancelClipboard := m.cancelClipboard()
		if m.hooks.Detach != nil {
			return m, m.wrap(tea.Batch(cancelClipboard, m.hooks.Detach()), nil)
		}
		return m, m.wrap(cancelClipboard, nil)
	case inputMsg:
		if m.peer != msg.peer {
			return m, nil
		}
		msgToModel := msg.msg
		var cmd tea.Cmd
		m.model, cmd = m.model.Update(msgToModel)
		_, isKey := msgToModel.(tea.KeyMsg)
		_, isResize := msgToModel.(tea.WindowSizeMsg)
		flushCmd := m.markDirty(isKey || isResize)
		return m, combineCmd(m.wrap(cmd, m.peer), flushCmd)
	case controlMsg:
		frame := Frame{PID: os.Getpid()}
		if m.hooks.Status != nil {
			frame.Info = m.hooks.Status()
		}
		if m.peer != nil && m.peer.alive.Load() {
			frame.Info += " · UI attached"
		} else {
			frame.Info += " · UI closed"
		}
		if msg.op == "stop" {
			if m.hooks.Checkpoint != nil {
				if err := m.hooks.Checkpoint(); err != nil {
					frame.Error = "could not save session: " + err.Error()
					msg.reply <- frame
					return m, nil
				}
				m.checkpointed.Store(true)
			}
			frame.Info = "Background session stopped. Downloads are saved and will resume when tork starts again."
			m.stopping = true
			var uiFinished <-chan struct{}
			if m.peer != nil {
				m.peer.sendControl(Frame{Quit: true, Info: frame.Info})
				uiFinished = m.peer.finished
				m.peer = nil
				m.hasPublished = false
				m.lastPublishedView = ""
				m.viewDirty = false
				m.notifyAttached(false)
			}
			msg.reply <- frame
			return m, func() tea.Msg {
				select {
				case <-msg.written:
				case <-time.After(3 * time.Second):
				}
				if uiFinished != nil {
					select {
					case <-uiFinished:
					case <-time.After(3 * time.Second):
					}
				}
				return tea.Quit()
			}
		}
		msg.reply <- frame
		return m, nil
	}
	var cmd tea.Cmd
	m.model, cmd = m.model.Update(msg)
	flushCmd := m.markDirty(false)
	return m, combineCmd(m.wrap(cmd, m.peer), flushCmd)
}

func boundedWidth(w int) int {
	if w <= 0 {
		return 100
	}
	return max(8, min(500, w))
}
func boundedHeight(h int) int {
	if h <= 0 {
		return 30
	}
	return max(5, min(200, h))
}

func sendToProgram(program *tea.Program, exited <-chan struct{}, msg tea.Msg) bool {
	select {
	case <-exited:
		return false
	default:
	}
	program.Send(msg)
	return true
}

// Serve runs the model without a terminal renderer. Network goroutines never
// touch application state; all input, snapshots, and persistence stay on its
// existing event loop. Slow/disconnected terminals cannot stall transfers.
func Serve(ctx context.Context, ln net.Listener, model tea.Model, hooks Hooks) error {
	owner := &ownerModel{model: model, hooks: hooks}
	program := tea.NewProgram(owner, tea.WithInput(nil), tea.WithOutput(io.Discard), tea.WithoutRenderer(), tea.WithoutSignalHandler(), tea.WithContext(ctx))
	var wg sync.WaitGroup
	var stopWg sync.WaitGroup
	var mu sync.Mutex
	connections := map[net.Conn]bool{}
	finished := make(chan struct{})
	exited := make(chan struct{})
	cleanupDone := make(chan struct{})
	go func() {
		defer close(finished)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			connections[conn] = true
			mu.Unlock()
			wg.Add(1)
			go func() {
				handedToStop := false
				defer func() {
					if !handedToStop {
						conn.Close()
						mu.Lock()
						delete(connections, conn)
						mu.Unlock()
						wg.Done()
					}
				}()
				handedToStop = serveConnection(conn, program, exited, cleanupDone, func() {
					mu.Lock()
					delete(connections, conn)
					mu.Unlock()
					stopWg.Add(1)
					wg.Done()
				}, func() {
					conn.Close()
					stopWg.Done()
				})
			}()
		}
	}()
	SignalReady()
	_, err := program.Run()
	close(exited)
	ln.Close()
	<-finished // no more wg.Add calls before Wait
	mu.Lock()
	for conn := range connections {
		conn.Close()
	}
	mu.Unlock()
	wg.Wait()
	var saveErr error
	if hooks.Checkpoint != nil && !owner.checkpointed.Load() {
		saveErr = hooks.Checkpoint()
	}
	close(cleanupDone)
	stopWg.Wait()
	if saveErr != nil {
		return saveErr
	}
	if errors.Is(err, tea.ErrProgramKilled) && ctx.Err() != nil {
		return nil
	}
	return err
}

func serveConnection(
	conn net.Conn,
	program *tea.Program,
	exited <-chan struct{},
	cleanupDone <-chan struct{},
	promoteToStop func(),
	finishStop func(),
) bool {
	w := newWire(conn)
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var req request
	if err := w.read(&req); err != nil {
		return false
	}
	if req.Version != protocolVersion {
		_ = w.write(Frame{Error: "incompatible session protocol; stop the old session before restarting"})
		return false
	}
	conn.SetReadDeadline(time.Time{})
	if req.Type == "status" || req.Type == "stop" {
		reply := make(chan Frame, 1)
		written := make(chan struct{})
		if !sendToProgram(program, exited, controlMsg{op: req.Type, reply: reply, written: written}) {
			close(written)
			return false
		}
		select {
		case frame := <-reply:
			if req.Type == "stop" && frame.Error == "" {
				// Keep the "stop" connection open until program exit, UI detach,
				// and final checkpoint complete, then send the stopped reply.
				promoteToStop()
				close(written)
				go func() {
					defer finishStop()
					<-cleanupDone
					_ = w.write(frame)
				}()
				return true
			}
			_ = w.write(frame)
			close(written)
		case <-exited:
			close(written)
		}
		return false
	}
	if req.Type != "attach" {
		_ = w.write(Frame{Error: "unknown session request"})
		return false
	}
	p := &peer{
		wire:     w,
		frames:   make(chan Frame, 1),
		ctrl:     make(chan Frame, 16),
		done:     make(chan struct{}),
		finished: make(chan struct{}),
	}
	p.alive.Store(true)
	go func() {
		defer close(p.finished)
		defer conn.Close()
		for {
			// Prioritize control frames (clipboard, quit, error) over view updates.
			select {
			case f := <-p.ctrl:
				if err := w.write(f); err != nil {
					return
				}
				if f.Quit || f.Error != "" {
					return
				}
				continue
			default:
			}
			select {
			case f := <-p.ctrl:
				if err := w.write(f); err != nil {
					return
				}
				if f.Quit || f.Error != "" {
					return
				}
			case f := <-p.frames:
				if err := w.write(f); err != nil {
					return
				}
				if f.Quit || f.Error != "" {
					return
				}
			case <-p.done:
				return
			}
		}
	}()
	if !sendToProgram(program, exited, attachMsg{peer: p, launch: req.Launch}) {
		p.alive.Store(false)
		close(p.done)
		<-p.finished
		return false
	}
	for {
		if err := w.read(&req); err != nil {
			break
		}
		switch req.Type {
		case "key":
			if len(req.Key.Runes) > 4096 {
				continue
			}
			if !sendToProgram(program, exited, inputMsg{peer: p, msg: tea.KeyMsg(req.Key)}) {
				goto done
			}
		case "resize":
			if !sendToProgram(program, exited, inputMsg{peer: p, msg: tea.WindowSizeMsg{Width: boundedWidth(req.Width), Height: boundedHeight(req.Height)}}) {
				goto done
			}
		case "clipboard":
			if !sendToProgram(program, exited, clipboardAckMsg{peer: p, id: req.ClipboardID, ok: req.ClipboardOK}) {
				goto done
			}
		}
	}
done:
	p.alive.Store(false)
	sendToProgram(program, exited, detachMsg{p})
	close(p.done)
	<-p.finished
	return false
}
