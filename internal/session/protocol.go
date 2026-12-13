// Package session keeps a Bubble Tea model alive independently of its terminal.
// A private local socket carries key events and rendered frames; one UI at a
// time attaches to the same model, engine, and state writer.
package session

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"
	"unsafe"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/term"
	"github.com/melqtx/tork/internal/clipboard"
	"github.com/melqtx/tork/internal/intake"
)

const protocolVersion = 2
const connectTimeout = time.Second
const maxMessage = 2 << 20

const wireBufferSize = 32 * 1024

const (
	wireKindJSON           byte = 1
	wireKindViewFrame      byte = 2
	wireKindClipboardFrame byte = 3
)

type Launch struct {
	Target        *intake.Target
	DownloadDir   string
	Evil          bool
	Build         string
	Width, Height int
	ColorProfile  int
	Dark          bool
}

type request struct {
	Version       int
	Type          string
	Launch        Launch
	Key           tea.Key
	Width, Height int
	ClipboardID   uint64
	ClipboardOK   bool
}

type Frame struct {
	View      string
	Info      string
	Error     string
	Quit      bool
	PID       int
	Clipboard *Clipboard `json:",omitempty"`
}

type wire struct {
	conn     net.Conn
	reader   *bufio.Reader
	writer   *bufio.Writer
	readBuf  []byte
	writeMu  sync.Mutex
	writeBuf bytes.Buffer
}

func newWire(conn net.Conn) *wire {
	return &wire{
		conn:   conn,
		reader: bufio.NewReaderSize(conn, wireBufferSize),
		writer: bufio.NewWriterSize(conn, wireBufferSize),
	}
}

func (w *wire) read(v any) error {
	var hdr [5]byte
	if _, err := io.ReadFull(w.reader, hdr[:]); err != nil {
		return err
	}
	kind := hdr[0]
	length := binary.BigEndian.Uint32(hdr[1:5])
	if length > maxMessage {
		return errors.New("session message is too large")
	}

	switch kind {
	case wireKindViewFrame:
		fp, ok := v.(*Frame)
		if !ok || length < 4 {
			return errors.New("invalid session view frame")
		}
		var pidBuf [4]byte
		if _, err := io.ReadFull(w.reader, pidBuf[:]); err != nil {
			return err
		}
		viewLen := int(length) - 4
		var view string
		if viewLen > 0 {
			buf := make([]byte, viewLen)
			if _, err := io.ReadFull(w.reader, buf); err != nil {
				return err
			}
			view = unsafe.String(unsafe.SliceData(buf), viewLen)
		}
		*fp = Frame{
			PID:  int(binary.BigEndian.Uint32(pidBuf[:])),
			View: view,
		}
		return nil

	case wireKindClipboardFrame:
		fp, ok := v.(*Frame)
		if !ok || length < 12 {
			return errors.New("invalid session clipboard frame")
		}
		var meta [12]byte
		if _, err := io.ReadFull(w.reader, meta[:]); err != nil {
			return err
		}
		pid := int(binary.BigEndian.Uint32(meta[0:4]))
		id := binary.BigEndian.Uint64(meta[4:12])
		textLen := int(length) - 12
		var text string
		if textLen > 0 {
			buf := make([]byte, textLen)
			if _, err := io.ReadFull(w.reader, buf); err != nil {
				return err
			}
			text = unsafe.String(unsafe.SliceData(buf), textLen)
		}
		*fp = Frame{
			PID:       pid,
			Clipboard: &Clipboard{ID: id, Text: text},
		}
		return nil

	case wireKindJSON:
		n := int(length)
		if cap(w.readBuf) < n {
			w.readBuf = make([]byte, n)
		} else {
			w.readBuf = w.readBuf[:n]
		}
		if _, err := io.ReadFull(w.reader, w.readBuf); err != nil {
			return err
		}
		return json.Unmarshal(w.readBuf, v)

	default:
		return errors.New("invalid session frame type")
	}
}

func (w *wire) write(v any) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()

	w.conn.SetWriteDeadline(time.Now().Add(3 * time.Second))

	switch val := v.(type) {
	case Frame:
		return w.writeFrameLocked(&val)
	case *Frame:
		if val != nil {
			return w.writeFrameLocked(val)
		}
	}
	return w.writeJSONLocked(v)
}

func (w *wire) writeFrameLocked(f *Frame) error {
	// Pure View frames bypass JSON completely: raw UTF-8/ANSI bytes directly.
	if f.Error == "" && f.Info == "" && !f.Quit && f.Clipboard == nil {
		payloadLen := 4 + len(f.View)
		if payloadLen > maxMessage {
			return errors.New("session message is too large")
		}
		var hdr [9]byte
		hdr[0] = wireKindViewFrame
		binary.BigEndian.PutUint32(hdr[1:5], uint32(payloadLen))
		binary.BigEndian.PutUint32(hdr[5:9], uint32(f.PID))
		if _, err := w.writer.Write(hdr[:]); err != nil {
			return err
		}
		if len(f.View) > 0 {
			if _, err := w.writer.WriteString(f.View); err != nil {
				return err
			}
		}
		return w.writer.Flush()
	}

	// Dedicated Clipboard frames also bypass JSON escaping of up to 256 KiB text.
	if f.View == "" && f.Error == "" && f.Info == "" && !f.Quit && f.Clipboard != nil {
		payloadLen := 12 + len(f.Clipboard.Text)
		if payloadLen > maxMessage {
			return errors.New("session message is too large")
		}
		var hdr [17]byte
		hdr[0] = wireKindClipboardFrame
		binary.BigEndian.PutUint32(hdr[1:5], uint32(payloadLen))
		binary.BigEndian.PutUint32(hdr[5:9], uint32(f.PID))
		binary.BigEndian.PutUint64(hdr[9:17], f.Clipboard.ID)
		if _, err := w.writer.Write(hdr[:]); err != nil {
			return err
		}
		if len(f.Clipboard.Text) > 0 {
			if _, err := w.writer.WriteString(f.Clipboard.Text); err != nil {
				return err
			}
		}
		return w.writer.Flush()
	}

	return w.writeJSONLocked(f)
}

func (w *wire) writeJSONLocked(v any) error {
	w.writeBuf.Reset()
	if err := json.NewEncoder(&w.writeBuf).Encode(v); err != nil {
		return err
	}
	payload := w.writeBuf.Bytes()
	// Strip trailing newline added by json.Encoder.
	if len(payload) > 0 && payload[len(payload)-1] == '\n' {
		payload = payload[:len(payload)-1]
	}
	if len(payload) > maxMessage {
		return errors.New("session message is too large")
	}
	var hdr [5]byte
	hdr[0] = wireKindJSON
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(payload)))
	if _, err := w.writer.Write(hdr[:]); err != nil {
		return err
	}
	if _, err := w.writer.Write(payload); err != nil {
		return err
	}
	return w.writer.Flush()
}

func Control(dir, op string) (Frame, error) {
	conn, err := dial(dir)
	if err != nil {
		return Frame{}, err
	}
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	w := newWire(conn)
	writeErr := w.write(request{Version: protocolVersion, Type: op})
	var frame Frame
	var readErr error
	if writeErr == nil {
		readErr = w.read(&frame)
	}
	conn.Close()

	if writeErr == nil && readErr == nil {
		if frame.Error != "" {
			return frame, errors.New(frame.Error)
		}
		return frame, nil
	}

	// If an older v1 daemon is still running (newline-delimited JSON protocol),
	// fall back to v1 framing for control commands (`stop`/`status`) so users
	// can cleanly stop an older background session after upgrading tork.
	if op == "stop" || op == "status" {
		if legacyFrame, legacyErr := controlLegacyV1(dir, op); legacyErr == nil {
			return legacyFrame, nil
		}
	}
	if writeErr != nil {
		return Frame{}, writeErr
	}
	return frame, readErr
}

func controlLegacyV1(dir, op string) (Frame, error) {
	conn, err := dial(dir)
	if err != nil {
		return Frame{}, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := json.NewEncoder(conn).Encode(request{Version: 1, Type: op}); err != nil {
		return Frame{}, err
	}
	var frame Frame
	if err := json.NewDecoder(io.LimitReader(conn, maxMessage)).Decode(&frame); err != nil {
		return Frame{}, err
	}
	if frame.Error != "" {
		return frame, errors.New(frame.Error)
	}
	return frame, nil
}

type Client struct {
	wire    *wire
	initial Frame
}

func Attach(dir string, launch Launch) (*Client, error) {
	conn, err := dial(dir)
	if err != nil {
		return nil, err
	}
	w := newWire(conn)
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if err := w.write(request{Version: protocolVersion, Type: "attach", Launch: launch}); err != nil {
		conn.Close()
		return nil, err
	}
	var frame Frame
	if err := w.read(&frame); err != nil {
		conn.Close()
		return nil, err
	}
	if frame.Error != "" {
		conn.Close()
		return nil, errors.New(frame.Error)
	}
	conn.SetReadDeadline(time.Time{})
	return &Client{wire: w, initial: frame}, nil
}

func (c *Client) Close() error   { return c.wire.conn.Close() }
func (c *Client) Initial() Frame { return c.initial }
func (c *Client) SendKey(key tea.KeyMsg) error {
	return c.wire.write(request{Type: "key", Key: tea.Key(key)})
}
func (c *Client) Resize(width, height int) error {
	return c.wire.write(request{Type: "resize", Width: width, Height: height})
}
func (c *Client) Read() (Frame, error) { var f Frame; err := c.wire.read(&f); return f, err }

type frameMsg struct {
	frame Frame
	err   error
}
type clipboardWrittenMsg struct {
	id  uint64
	err error
}
type writeErrMsg struct {
	err error
}

const clientWriteQueueSize = 256

type terminalModel struct {
	client        *Client
	view          string
	err           error
	info          string
	copy          func(string) error
	lastClipboard uint64

	sendCh    chan request
	writeErr  chan error
	sendDone  chan struct{}
	startOnce sync.Once
	stopOnce  sync.Once
}

func (m *terminalModel) ensureSender() {
	m.startOnce.Do(func() {
		m.sendCh = make(chan request, clientWriteQueueSize)
		m.writeErr = make(chan error, 1)
		m.sendDone = make(chan struct{})
		go func() {
			for {
				select {
				case req := <-m.sendCh:
					if err := m.client.wire.write(req); err != nil {
						select {
						case m.writeErr <- err:
						default:
						}
						return
					}
				case <-m.sendDone:
					return
				}
			}
		}()
	})
}

func (m *terminalModel) closeSender() {
	m.stopOnce.Do(func() {
		if m.sendDone != nil {
			close(m.sendDone)
		}
	})
}

// enqueue pushes a client request onto the non-blocking outbound queue so IPC
// socket backpressure never freezes local keystroke handling.
func (m *terminalModel) enqueue(req request) {
	m.ensureSender()
	select {
	case m.sendCh <- req:
	default:
		// Drop oldest queued message under severe backpressure so latest input wins.
		select {
		case <-m.sendCh:
		default:
		}
		select {
		case m.sendCh <- req:
		default:
		}
	}
}

func (m *terminalModel) Init() tea.Cmd {
	m.ensureSender()
	return tea.Batch(m.wait(), m.waitWriteErr())
}
func (m *terminalModel) wait() tea.Cmd {
	return func() tea.Msg { f, err := m.client.Read(); return frameMsg{f, err} }
}
func (m *terminalModel) waitWriteErr() tea.Cmd {
	return func() tea.Msg {
		select {
		case err := <-m.writeErr:
			return writeErrMsg{err: err}
		case <-m.sendDone:
			return nil
		}
	}
}
func (m *terminalModel) View() string { return m.view }
func (m *terminalModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case writeErrMsg:
		if msg.err != nil {
			m.err = msg.err
			m.closeSender()
			return m, tea.Quit
		}
		return m, nil
	case frameMsg:
		if msg.err != nil {
			if errors.Is(msg.err, io.EOF) {
				m.err = errors.New("background session disconnected; reopen tork to reconnect")
			} else {
				m.err = msg.err
			}
			m.closeSender()
			return m, tea.Quit
		}
		if msg.frame.Error != "" {
			m.err = errors.New(msg.frame.Error)
			m.closeSender()
			return m, tea.Quit
		}
		if msg.frame.Quit {
			m.info = msg.frame.Info
			m.closeSender()
			return m, tea.Quit
		}
		// Dedicated clipboard frames carry an empty View; preserve current screen.
		if msg.frame.View != "" || msg.frame.Clipboard == nil {
			m.view = msg.frame.View
		}
		if cp := msg.frame.Clipboard; cp != nil && cp.ID > m.lastClipboard {
			m.lastClipboard = cp.ID
			text := cp.Text
			id := cp.ID
			return m, tea.Batch(m.wait(), func() tea.Msg {
				if m.copy == nil {
					return clipboardWrittenMsg{id: id, err: errors.New("no clipboard handler")}
				}
				return clipboardWrittenMsg{id: id, err: m.copy(text)}
			})
		}
		return m, m.wait()
	case clipboardWrittenMsg:
		m.enqueue(request{Type: "clipboard", ClipboardID: msg.id, ClipboardOK: msg.err == nil})
	case tea.KeyMsg:
		m.enqueue(request{Type: "key", Key: tea.Key(msg)})
	case tea.WindowSizeMsg:
		m.enqueue(request{Type: "resize", Width: msg.Width, Height: msg.Height})
	}
	return m, nil
}

func (c *Client) Run(options ...tea.ProgramOption) (string, error) {
	defer c.Close()
	out := clipboard.NewOutput(os.Stdout)
	var clipboardOut io.Writer
	if term.IsTerminal(os.Stdout.Fd()) {
		clipboardOut = out
	}
	m := &terminalModel{client: c, view: c.initial.View, copy: func(text string) error { return clipboard.Write(text, clipboardOut) }}
	defer m.closeSender()
	options = append(options, tea.WithOutput(out))
	_, err := tea.NewProgram(m, options...).Run()
	if err != nil {
		return "", err
	}
	return m.info, m.err
}
