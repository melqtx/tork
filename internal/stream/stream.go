// Package stream serves a downloading torrent file over a loopback-only HTTP
// Range server with fast-start head/tail piece prioritization, optional live
// ffmpeg fragmented-MP4 remuxing for browser MKV/surround playback, SRT->WebVTT
// subtitle conversion, and local video player launching (IINA, mpv, VLC).
package stream

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/melqtx/tork/internal/engine"
)

var videoExts = map[string]bool{
	".mkv":  true,
	".mp4":  true,
	".m4v":  true,
	".avi":  true,
	".mov":  true,
	".webm": true,
	".ts":   true,
	".m2ts": true,
	".flv":  true,
	".wmv":  true,
	".mpg":  true,
	".mpeg": true,
	".ogv":  true,
}

var browserNativeExts = map[string]bool{
	".mp4":  true,
	".m4v":  true,
	".webm": true,
	".mov":  true,
}

var subtitleExts = map[string]bool{
	".srt": true,
	".ass": true,
	".ssa": true,
	".vtt": true,
}

var sampleHints = []string{"sample", "trailer", "featurette", "bonus", "extra"}

// IsVideoPath reports whether p has a common playable video file extension.
func IsVideoPath(p string) bool {
	return videoExts[strings.ToLower(path.Ext(p))]
}

// NeedsRemux reports whether browsers generally need ffmpeg remuxing to play p.
func NeedsRemux(p string) bool {
	return !browserNativeExts[strings.ToLower(path.Ext(p))]
}

func isSampleName(p string) bool {
	low := strings.ToLower(path.Base(p))
	for _, h := range sampleHints {
		if strings.Contains(low, h) {
			return true
		}
	}
	return false
}

// PickVideoFile selects the primary video file inside a torrent: the largest
// playable video file, avoiding sample/trailer clips unless no other video exists.
func PickVideoFile(files []*torrent.File) (*torrent.File, int) {
	bestIdx := -1
	var bestLen int64 = -1
	sampleIdx := -1
	var sampleLen int64 = -1

	for i, f := range files {
		if f == nil || !IsVideoPath(f.DisplayPath()) {
			continue
		}
		n := f.Length()
		if isSampleName(f.DisplayPath()) {
			if n > sampleLen {
				sampleIdx = i
				sampleLen = n
			}
			continue
		}
		if n > bestLen {
			bestIdx = i
			bestLen = n
		}
	}
	if bestIdx >= 0 {
		return files[bestIdx], bestIdx
	}
	if sampleIdx >= 0 {
		return files[sampleIdx], sampleIdx
	}
	return nil, -1
}

// PickSubtitleFile finds the best matching subtitle file inside a torrent for
// the chosen video file, preferring exact stem matches and English tracks.
func PickSubtitleFile(files []*torrent.File, video *torrent.File) (*torrent.File, int) {
	if video == nil {
		return nil, -1
	}
	videoBase := strings.ToLower(strings.TrimSuffix(path.Base(video.DisplayPath()), path.Ext(video.DisplayPath())))
	bestIdx := -1
	bestScore := -1
	for i, f := range files {
		if f == nil {
			continue
		}
		ext := strings.ToLower(path.Ext(f.DisplayPath()))
		if !subtitleExts[ext] {
			continue
		}
		low := strings.ToLower(f.DisplayPath())
		score := 1
		if videoBase != "" && strings.Contains(low, videoBase) {
			score += 10
		}
		if strings.Contains(low, "eng") || strings.Contains(low, ".en.") || strings.HasSuffix(strings.TrimSuffix(low, ext), ".en") {
			score += 5
		}
		if ext == ".srt" || ext == ".vtt" {
			score += 2
		}
		if score > bestScore {
			bestScore = score
			bestIdx = i
		}
	}
	if bestIdx >= 0 {
		return files[bestIdx], bestIdx
	}
	return nil, -1
}

// FindFFmpeg locates ffmpeg across PATH and common macOS/Linux/Nix install
// locations (important when launched from a background daemon with minimal PATH).
func FindFFmpeg() string {
	return lookupBinary("ffmpeg",
		"/opt/homebrew/bin/ffmpeg",
		"/usr/local/bin/ffmpeg",
		"/usr/bin/ffmpeg",
		"/snap/bin/ffmpeg",
		"/nix/var/nix/profiles/default/bin/ffmpeg",
		"/run/current-system/sw/bin/ffmpeg",
	)
}

func lookupBinary(name string, fallbacks ...string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, p := range fallbacks {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// Server serves one downloading torrent video (and optional subtitle) over a
// loopback-only HTTP server with full Range/seek support, live ffmpeg remuxing
// for browser MKV/surround playback, and WebVTT subtitle conversion.
type Server struct {
	ln       net.Listener
	httpSrv  *http.Server
	ctx      context.Context
	cancel   context.CancelFunc
	token    string
	torrent  *torrent.Torrent
	video    *torrent.File
	subtitle *torrent.File
	dataDir  string
	title    string
	ffmpeg   string
	closeMu  sync.Mutex
	closed   bool
}

// Start binds an ephemeral localhost HTTP server for streaming t's primary
// video file and applies fast-start head+tail piece prioritization.
func Start(t *torrent.Torrent, streamOnly bool) (*Server, error) {
	return StartWithDir(t, "", streamOnly)
}

// StartWithDir is like Start, and when dataDir is provided and the video or
// subtitle file is already 100% complete on disk, serves it directly via
// kernel zero-copy sendfile(2) / direct local ffmpeg input instead of routing
// through torrent piece readers.
func StartWithDir(t *torrent.Torrent, dataDir string, streamOnly bool) (*Server, error) {
	if t == nil || t.Info() == nil {
		return nil, errors.New("torrent metadata is not ready yet")
	}
	files := t.Files()
	video, videoIdx := PickVideoFile(files)
	if video == nil {
		return nil, errors.New("no playable video file found in torrent")
	}
	sub, subIdx := PickSubtitleFile(files, video)

	videoComplete := filePiecesVerified(t, video)
	if !videoComplete {
		engine.PrioritizeForPlayback(t, videoIdx, subIdx, streamOnly)
	}

	var rawTok [16]byte
	if _, err := rand.Read(rawTok[:]); err != nil {
		return nil, err
	}
	token := hex.EncodeToString(rawTok[:])

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("bind stream server: %w", err)
	}

	if absDir, absErr := filepath.Abs(strings.TrimSpace(dataDir)); absErr == nil && strings.TrimSpace(dataDir) != "" {
		if resolved, evalErr := filepath.EvalSymlinks(absDir); evalErr == nil {
			dataDir = resolved
		} else {
			dataDir = absDir
		}
	} else {
		dataDir = ""
	}

	srvCtx, srvCancel := context.WithCancel(context.Background())
	s := &Server{
		ln:       ln,
		ctx:      srvCtx,
		cancel:   srvCancel,
		token:    token,
		torrent:  t,
		video:    video,
		subtitle: sub,
		dataDir:  dataDir,
		title:    t.Name(),
		ffmpeg:   FindFFmpeg(),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/s/"+token+"/", s.handleVideo)
	mux.HandleFunc("/remux/"+token+"/stream.mp4", s.handleRemux)
	if sub != nil {
		mux.HandleFunc("/sub/"+token+"/", s.handleSubtitle)
		mux.HandleFunc("/vtt/"+token+"/sub.vtt", s.handleWebVTT)
	}

	s.httpSrv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return srvCtx },
	}
	go func() {
		_ = s.httpSrv.Serve(ln)
	}()
	return s, nil
}

// URL returns the raw loopback Range-streaming URL for native players (mpv/IINA/VLC).
func (s *Server) URL() string {
	name := url.PathEscape(path.Base(s.video.DisplayPath()))
	return fmt.Sprintf("http://%s/s/%s/%s", s.ln.Addr().String(), s.token, name)
}

// RemuxURL returns the live ffmpeg fragmented-MP4 remux URL for browsers.
func (s *Server) RemuxURL() string {
	return fmt.Sprintf("http://%s/remux/%s/stream.mp4", s.ln.Addr().String(), s.token)
}

// SubtitleURL returns the raw subtitle URL, or "" if none.
func (s *Server) SubtitleURL() string {
	if s.subtitle == nil {
		return ""
	}
	name := url.PathEscape(path.Base(s.subtitle.DisplayPath()))
	return fmt.Sprintf("http://%s/sub/%s/%s", s.ln.Addr().String(), s.token, name)
}

// WebVTTURL returns the browser-ready WebVTT subtitle URL, or "" if none.
func (s *Server) WebVTTURL() string {
	if s.subtitle == nil {
		return ""
	}
	return fmt.Sprintf("http://%s/vtt/%s/sub.vtt", s.ln.Addr().String(), s.token)
}

// HasFFmpeg reports whether ffmpeg was found for live MKV/audio browser remuxing.
func (s *Server) HasFFmpeg() bool { return s.ffmpeg != "" }

// NeedsRemux reports whether the chosen video file needs remuxing for browser playback.
func (s *Server) NeedsRemux() bool { return NeedsRemux(s.video.DisplayPath()) }

// VideoFile returns the chosen video file.
func (s *Server) VideoFile() *torrent.File { return s.video }

// Title returns the display title for the player.
func (s *Server) Title() string {
	if s.title != "" {
		return s.title
	}
	return path.Base(s.video.DisplayPath())
}

func filePiecesVerified(t *torrent.Torrent, f *torrent.File) bool {
	if t == nil || f == nil || f.Length() <= 0 || t.Info() == nil {
		return false
	}
	begin := f.BeginPieceIndex()
	end := f.EndPieceIndex()
	if begin < 0 || end <= begin || end > t.NumPieces() {
		return false
	}
	for i := begin; i < end; i++ {
		st := t.PieceState(i)
		if !st.Complete || st.Hashing || st.QueuedForHash || st.Marking {
			return false
		}
	}
	return true
}

// HeadReady reports whether the first piece of the video file is already on disk.
func (s *Server) HeadReady() bool {
	if s.torrent == nil || s.video == nil {
		return false
	}
	begin := s.video.BeginPieceIndex()
	if begin < 0 || begin >= s.torrent.NumPieces() {
		return false
	}
	st := s.torrent.PieceState(begin)
	return st.Complete && !st.Hashing && !st.QueuedForHash && !st.Marking
}

// localCompletePath resolves a piece-verified, 100% downloaded regular file
// directly on disk under s.dataDir for zero-copy sendfile(2) serving.
func (s *Server) localCompletePath(f *torrent.File) string {
	if s.dataDir == "" || !filePiecesVerified(s.torrent, f) {
		return ""
	}
	joined := filepath.Join(s.dataDir, filepath.FromSlash(f.Path()))
	st, err := os.Lstat(joined)
	if err != nil || !st.Mode().IsRegular() || st.Size() != f.Length() {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return ""
	}
	rel, err := filepath.Rel(s.dataDir, resolved)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return ""
	}
	return resolved
}

// Close shuts down the HTTP server, cancels active streams/ffmpeg, and releases
// the loopback listener immediately without stalling.
func (s *Server) Close() error {
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return nil
	}
	s.closed = true
	s.closeMu.Unlock()

	if s.cancel != nil {
		s.cancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := s.httpSrv.Shutdown(ctx); err != nil {
		return s.httpSrv.Close()
	}
	return nil
}

func (s *Server) handleVideo(w http.ResponseWriter, r *http.Request) {
	s.serveFile(w, r, s.video, true)
}

func (s *Server) handleSubtitle(w http.ResponseWriter, r *http.Request) {
	s.serveFile(w, r, s.subtitle, false)
}

func (s *Server) handleWebVTT(w http.ResponseWriter, r *http.Request) {
	if s.subtitle == nil {
		http.NotFound(w, r)
		return
	}
	var (
		raw []byte
		err error
	)
	if localPath := s.localCompletePath(s.subtitle); localPath != "" {
		if f, openErr := os.Open(localPath); openErr == nil {
			defer f.Close()
			raw, err = io.ReadAll(io.LimitReader(f, 4<<20))
		} else {
			err = openErr
		}
	} else {
		tr := s.subtitle.NewReader()
		defer tr.Close()
		tr.SetResponsive()
		tr.SetReadahead(s.subtitle.Length())
		raw, err = io.ReadAll(io.LimitReader(&ctxReadSeeker{ctx: r.Context(), tr: tr}, 4<<20))
	}
	if err != nil {
		http.Error(w, "subtitle read failed", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if strings.HasSuffix(strings.ToLower(s.subtitle.DisplayPath()), ".vtt") {
		_, _ = w.Write(raw)
		return
	}
	_, _ = io.WriteString(w, SRTToWebVTT(string(raw)))
}

// SRTToWebVTT converts SubRip (.srt) subtitle text to browser-native WebVTT.
func SRTToWebVTT(srt string) string {
	srt = strings.TrimPrefix(srt, "\uFEFF")
	var b strings.Builder
	b.Grow(len(srt) + 16)
	b.WriteString("WEBVTT\n\n")
	sc := bufio.NewScanner(strings.NewReader(srt))
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if strings.Contains(line, "-->") {
			line = strings.ReplaceAll(line, ",", ".")
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// handleRemux runs ffmpeg on the loopback Range stream to output a browser-ready
// fragmented MP4 stream (H.264/HEVC video copy + AAC stereo audio, or full
// H.264 transcode when `?transcode=1`), supporting `?ss=<seconds>` seeks.
func (s *Server) handleRemux(w http.ResponseWriter, r *http.Request) {
	if s.ffmpeg == "" {
		http.Error(w, "ffmpeg not installed for live remuxing", http.StatusNotImplemented)
		return
	}
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		return
	}

	args := []string{
		"-hide_banner",
		"-loglevel", "error",
	}
	if ssRaw := strings.TrimSpace(r.URL.Query().Get("ss")); ssRaw != "" {
		if sec, err := strconv.ParseFloat(ssRaw, 64); err == nil && !math.IsNaN(sec) && !math.IsInf(sec, 0) && sec > 0 {
			args = append(args, "-ss", fmt.Sprintf("%.2f", sec))
		}
	}
	input := s.URL()
	if localPath := s.localCompletePath(s.video); localPath != "" {
		input = "file:" + localPath
	}
	args = append(args,
		"-i", input,
		"-map", "0:v:0",
		"-map", "0:a:0?",
	)
	if r.URL.Query().Get("transcode") == "1" {
		args = append(args,
			"-c:v", "libx264",
			"-preset", "veryfast",
			"-crf", "22",
			"-pix_fmt", "yuv420p",
		)
	} else {
		args = append(args, "-c:v", "copy")
	}
	args = append(args,
		"-c:a", "aac",
		"-ac", "2",
		"-b:a", "192k",
		"-movflags", "frag_keyframe+empty_moov+default_base_moof",
		"-f", "mp4",
		"pipe:1",
	)

	cmd := exec.CommandContext(r.Context(), s.ffmpeg, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		http.Error(w, "ffmpeg pipe failed", http.StatusInternalServerError)
		return
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		http.Error(w, "ffmpeg start failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}()

	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, stdout)
}

func (s *Server) serveFile(w http.ResponseWriter, r *http.Request, f *torrent.File, isVideo bool) {
	if f == nil {
		http.NotFound(w, r)
		return
	}
	if ct := contentTypeFor(f.DisplayPath()); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if r.Method == http.MethodHead {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", f.Length()))
		w.WriteHeader(http.StatusOK)
		return
	}

	// Fast path: 100% completed file on disk -> zero-copy kernel sendfile(2),
	// zero torrent mutex contention, sub-millisecond random seeking.
	if localPath := s.localCompletePath(f); localPath != "" {
		if osFile, err := os.Open(localPath); err == nil {
			defer osFile.Close()
			if st, statErr := osFile.Stat(); statErr == nil {
				http.ServeContent(w, r, path.Base(f.DisplayPath()), st.ModTime(), osFile)
				return
			}
		}
	}

	tr := f.NewReader()
	defer tr.Close()

	if isVideo {
		tr.SetResponsive()
		tr.SetReadahead(readaheadBytes(f.Length()))
	} else {
		tr.SetResponsive()
		tr.SetReadahead(f.Length())
	}

	rs := &ctxReadSeeker{
		ctx: r.Context(),
		tr:  tr,
	}
	http.ServeContent(w, r, path.Base(f.DisplayPath()), time.Time{}, rs)
}

func readaheadBytes(fileLen int64) int64 {
	const (
		minAhead = 16 << 20
		maxAhead = 64 << 20
	)
	ra := fileLen / 40
	if ra < minAhead {
		return minAhead
	}
	if ra > maxAhead {
		return maxAhead
	}
	return ra
}

type ctxReadSeeker struct {
	ctx context.Context
	tr  torrent.Reader
}

func (c *ctxReadSeeker) Read(p []byte) (int, error) {
	return c.tr.ReadContext(c.ctx, p)
}

func (c *ctxReadSeeker) Seek(offset int64, whence int) (int64, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.tr.Seek(offset, whence)
}

func contentTypeFor(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".mkv":
		return "video/x-matroska"
	case ".webm":
		return "video/webm"
	case ".avi":
		return "video/x-msvideo"
	case ".mov":
		return "video/quicktime"
	case ".ts", ".m2ts":
		return "video/mp2t"
	case ".srt":
		return "application/x-subrip"
	case ".vtt":
		return "text/vtt"
	case ".ass", ".ssa":
		return "text/plain; charset=utf-8"
	default:
		return mime.TypeByExtension(path.Ext(name))
	}
}

// PlayerSpec describes a detected local media player.
type PlayerSpec struct {
	Name string // "iina", "mpv", "vlc", or basename
	Bin  string
	Open bool // true on macOS when launched via `open -a <App>`
}

// DetectPlayer resolves the configured player (if any) or auto-detects the
// best available local video player (IINA -> mpv -> VLC on macOS; mpv -> VLC
// on Linux/Windows), searching Homebrew/Nix/Applications paths too.
func DetectPlayer(pref string) (PlayerSpec, error) {
	pref = strings.TrimSpace(pref)
	if pref != "" {
		return resolveNamedPlayer(pref)
	}
	switch runtime.GOOS {
	case "darwin":
		for _, candidate := range []string{"iina", "mpv", "vlc"} {
			if spec, err := resolveNamedPlayer(candidate); err == nil {
				return spec, nil
			}
		}
	case "windows":
		for _, candidate := range []string{"mpv", "vlc"} {
			if spec, err := resolveNamedPlayer(candidate); err == nil {
				return spec, nil
			}
		}
	default:
		for _, candidate := range []string{"mpv", "vlc", "celluloid"} {
			if spec, err := resolveNamedPlayer(candidate); err == nil {
				return spec, nil
			}
		}
	}
	return PlayerSpec{}, errors.New("no video player found (install IINA, mpv, or VLC, or set `player:` in config.yaml)")
}

func resolveNamedPlayer(name string) (PlayerSpec, error) {
	low := strings.ToLower(strings.TrimSpace(name))
	switch low {
	case "iina":
		if p := lookupBinary("iina-cli",
			"/opt/homebrew/bin/iina-cli",
			"/usr/local/bin/iina-cli",
			"/Applications/IINA.app/Contents/MacOS/iina-cli",
		); p != "" {
			return PlayerSpec{Name: "iina", Bin: p}, nil
		}
		if runtime.GOOS == "darwin" {
			if st, err := os.Stat("/Applications/IINA.app"); err == nil && st.IsDir() {
				return PlayerSpec{Name: "iina", Bin: "IINA", Open: true}, nil
			}
		}
		return PlayerSpec{}, errors.New("iina not found")

	case "mpv":
		if p := lookupBinary("mpv",
			"/opt/homebrew/bin/mpv",
			"/usr/local/bin/mpv",
			"/usr/bin/mpv",
			"/snap/bin/mpv",
			"/nix/var/nix/profiles/default/bin/mpv",
			"/run/current-system/sw/bin/mpv",
			"/Applications/mpv.app/Contents/MacOS/mpv",
		); p != "" {
			return PlayerSpec{Name: "mpv", Bin: p}, nil
		}
		return PlayerSpec{}, errors.New("mpv not found")

	case "vlc":
		if p := lookupBinary("vlc",
			"/Applications/VLC.app/Contents/MacOS/VLC",
			"/opt/homebrew/bin/vlc",
			"/usr/local/bin/vlc",
			"/usr/bin/vlc",
			"/snap/bin/vlc",
			"/nix/var/nix/profiles/default/bin/vlc",
			"/run/current-system/sw/bin/vlc",
			`C:\Program Files\VideoLAN\VLC\vlc.exe`,
			`C:\Program Files (x86)\VideoLAN\VLC\vlc.exe`,
		); p != "" {
			return PlayerSpec{Name: "vlc", Bin: p}, nil
		}
		if runtime.GOOS == "darwin" {
			if st, err := os.Stat("/Applications/VLC.app"); err == nil && st.IsDir() {
				return PlayerSpec{Name: "vlc", Bin: "VLC", Open: true}, nil
			}
		}
		return PlayerSpec{}, errors.New("vlc not found")
	}

	if p := lookupBinary(name); p != "" {
		return PlayerSpec{Name: strings.TrimSuffix(filepath.Base(p), filepath.Ext(p)), Bin: p}, nil
	}
	if st, err := os.Stat(name); err == nil && !st.IsDir() {
		return PlayerSpec{Name: strings.TrimSuffix(filepath.Base(name), filepath.Ext(name)), Bin: name}, nil
	}
	return PlayerSpec{}, fmt.Errorf("player %q not found", name)
}

// BuildPlayerCommand constructs the exec.Cmd to launch spec against streamURL.
func BuildPlayerCommand(spec PlayerSpec, streamURL, title, subURL string) *exec.Cmd {
	if spec.Open && runtime.GOOS == "darwin" {
		cmd := exec.Command("open", "-a", spec.Bin, streamURL)
		cmd.Stdin = nil
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
		return cmd
	}
	var args []string
	switch spec.Name {
	case "mpv":
		if title != "" {
			args = append(args, "--force-media-title="+title)
		}
		if subURL != "" {
			args = append(args, "--sub-file="+subURL)
		}
		args = append(args, streamURL)
	case "iina":
		args = append(args, "--no-stdin")
		if title != "" {
			args = append(args, "--mpv-force-media-title="+title)
		}
		if subURL != "" {
			args = append(args, "--mpv-sub-file="+subURL)
		}
		args = append(args, streamURL)
	case "vlc":
		if title != "" {
			args = append(args, "--meta-title="+title)
		}
		if subURL != "" {
			args = append(args, "--sub-file="+subURL)
		}
		args = append(args, streamURL)
	default:
		args = append(args, streamURL)
	}
	cmd := exec.Command(spec.Bin, args...)
	cmd.Stdin = nil
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd
}

// LaunchPlayer detects the player, starts it in the background, and returns the
// running command and resolved player name.
func LaunchPlayer(pref, streamURL, title, subURL string) (*exec.Cmd, string, error) {
	spec, err := DetectPlayer(pref)
	if err != nil {
		return nil, "", err
	}
	cmd := BuildPlayerCommand(spec, streamURL, title, subURL)
	if err := cmd.Start(); err != nil {
		return nil, spec.Name, fmt.Errorf("launch %s: %w", spec.Name, err)
	}
	return cmd, spec.Name, nil
}
