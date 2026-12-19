// Package webui serves an Apple TV-inspired embedded Web UI, REST API, and
// same-origin video/remux/WebVTT media streaming proxy for tork.
package webui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/melqtx/tork/internal/provider"
	"github.com/melqtx/tork/internal/session"
)

//go:embed ui.html
var indexHTML string

// SearchBatch is one progressive snapshot emitted by GET /api/search/stream.
type SearchBatch struct {
	Results      []provider.Result `json:"results"`
	SourcesDone  int               `json:"sources_done"`
	SourcesTotal int               `json:"sources_total"`
	Done         bool              `json:"done"`
}

// Backend supplies the live operations backing the Web UI.
type Backend struct {
	OutboundHTTP *http.Client // optional proxy-aware client for artwork/subtitles
	Status       func(context.Context) (session.APIStatus, error)
	Search       func(context.Context, string) ([]provider.Result, error)
	SearchStream func(context.Context, string, func(SearchBatch)) error
	Add          func(context.Context, session.APIAddRequest) (session.APIAddResponse, error)
	Pause        func(context.Context, session.APIActionRequest) (session.APIActionResponse, error)
	Resume       func(context.Context, session.APIActionRequest) (session.APIActionResponse, error)
	Remove       func(context.Context, session.APIActionRequest) (session.APIActionResponse, error)
	Limits       func(context.Context, session.APILimitsRequest) (session.APILimitsResponse, error)
	Play         func(context.Context, session.APIPlayRequest) (session.APIPlayResponse, error)
	PlayStatus   func(context.Context, string) (session.APIPlayResponse, error)
	OpenPlayer   func(context.Context) (session.APIOpenPlayerResponse, error)
}

// Server hosts the embedded tork Web UI, REST API, and same-origin media proxy.
type Server struct {
	ln      net.Listener
	httpSrv *http.Server
	ctx     context.Context
	cancel  context.CancelFunc
	proxyCl *http.Client
	artwork *artworkCache
	subs    *subtitleCache
	token   string // non-empty when LAN access is enabled
	lan     bool
	backend Backend
}

// Start binds addr (default "127.0.0.1:47919") and starts serving the Web UI.
// When lan is true, a random per-session token is generated and required on
// every API and media request.
func Start(addr string, lan bool, backend Backend) (*Server, error) {
	if strings.TrimSpace(addr) == "" {
		if lan {
			addr = ":47919"
		} else {
			addr = "127.0.0.1:47919"
		}
	}
	token := ""
	if lan {
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			return nil, err
		}
		token = hex.EncodeToString(b[:])
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	srvCtx, srvCancel := context.WithCancel(context.Background())
	s := &Server{
		ln:      ln,
		ctx:     srvCtx,
		cancel:  srvCancel,
		token:   token,
		lan:     lan,
		backend: backend,
		artwork: newArtworkCache(backend.OutboundHTTP),
		subs:    newSubtitleCache(backend.OutboundHTTP),
		proxyCl: &http.Client{
			// No total timeout: video streams stay open for the duration of a film.
			Transport: &http.Transport{
				ResponseHeaderTimeout: 30 * time.Second,
			},
		},
	}
	s.httpSrv = &http.Server{
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return srvCtx },
	}
	go func() {
		_ = s.httpSrv.Serve(ln)
	}()
	return s, nil
}

// Addr returns the bound host:port address.
func (s *Server) Addr() string { return s.ln.Addr().String() }

// Token returns the required LAN auth token (empty on loopback-only mode).
func (s *Server) Token() string { return s.token }

// URL returns the openable URL for the Web UI. When bound to an unspecified
// LAN address (0.0.0.0 / [::]), substitutes a routable LAN IPv4 address.
func (s *Server) URL() string {
	hostPort := s.Addr()
	if h, port, err := net.SplitHostPort(hostPort); err == nil {
		if ip := net.ParseIP(h); ip != nil && ip.IsUnspecified() {
			if lanIP := detectLANIPv4(); lanIP != "" {
				hostPort = net.JoinHostPort(lanIP, port)
			} else {
				hostPort = net.JoinHostPort("127.0.0.1", port)
			}
		}
	}
	base := "http://" + hostPort
	if s.token != "" {
		return base + "/?token=" + s.token
	}
	return base
}

func detectLANIPv4() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, ifi := range ifaces {
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifi.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipNet, ok := a.(*net.IPNet); ok {
				if v4 := ipNet.IP.To4(); v4 != nil && !v4.IsLoopback() && !v4.IsLinkLocalUnicast() {
					return v4.String()
				}
			}
		}
	}
	return ""
}

// Close shuts down the HTTP server immediately, cancelling active SSE/media streams.
func (s *Server) Close() error {
	if s.cancel != nil {
		s.cancel()
	}
	if s.proxyCl != nil {
		s.proxyCl.CloseIdleConnections()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := s.httpSrv.Shutdown(ctx); err != nil {
		return s.httpSrv.Close()
	}
	return nil
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/status", s.guardAPI(s.handleStatus))
	mux.HandleFunc("/api/search", s.guardAPI(s.handleSearch))
	mux.HandleFunc("/api/search/stream", s.guardAPI(s.handleSearchStream))
	mux.HandleFunc("/api/add", s.guardAPI(handlePost(s.backend.Add)))
	mux.HandleFunc("/api/pause", s.guardAPI(handlePost(s.backend.Pause)))
	mux.HandleFunc("/api/resume", s.guardAPI(handlePost(s.backend.Resume)))
	mux.HandleFunc("/api/remove", s.guardAPI(handlePost(s.backend.Remove)))
	mux.HandleFunc("/api/limits", s.guardAPI(handlePost(s.backend.Limits)))
	mux.HandleFunc("/api/play", s.guardAPI(handlePost(s.backend.Play)))
	mux.HandleFunc("/api/play/status", s.guardAPI(s.handlePlayStatus))
	mux.HandleFunc("/api/open-player", s.guardAPI(s.handleOpenPlayer))
	mux.HandleFunc("/api/media/video", s.guardAPI(s.handleMediaVideo))
	mux.HandleFunc("/api/media/sub", s.guardAPI(s.handleMediaSub))
	mux.HandleFunc("/api/artwork", s.guardAPI(s.handleArtwork))
	mux.HandleFunc("/api/subtitles", s.guardAPI(s.handleSubtitles))
	mux.HandleFunc("/api/subtitles/fetch", s.guardAPI(s.handleSubtitleFetch))
	return mux
}

func (s *Server) handleSubtitles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	playID := strings.TrimSpace(r.URL.Query().Get("id"))
	rawQuery := strings.TrimSpace(r.URL.Query().Get("q"))
	tracks := make([]SubtitleTrack, 0, 16)

	if s.backend.PlayStatus != nil {
		if st, err := s.backend.PlayStatus(r.Context(), playID); err == nil {
			if rawQuery == "" {
				rawQuery = st.File
				if rawQuery == "" {
					rawQuery = st.Title
				}
			}
			if st.VTTURL != "" {
				tracks = append(tracks, SubtitleTrack{
					ID:      "torrent",
					Label:   "Torrent Built-in",
					Lang:    "en",
					LangTag: "TOR",
					Detail:  "Included in torrent",
					Source:  "torrent",
					URL:     "/api/media/sub?id=" + url.QueryEscape(st.ID),
				})
			}
		}
	}

	var imdbID string
	if rawQuery != "" {
		art := s.artwork.Lookup(r.Context(), rawQuery)
		imdbID = art.IMDBID
		if online := s.subs.SearchOnline(r.Context(), art, rawQuery); len(online) > 0 {
			tracks = append(tracks, online...)
		}
	}
	writeJSON(w, http.StatusOK, SubtitleResponse{IMDBID: imdbID, Tracks: tracks})
}

func (s *Server) handleSubtitleFetch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rawURL := strings.TrimSpace(r.URL.Query().Get("url"))
	if rawURL == "" {
		http.Error(w, "missing url", http.StatusBadRequest)
		return
	}
	vtt, err := s.subs.FetchVTT(r.Context(), rawURL)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.WriteString(w, vtt)
}

func (s *Server) handleArtwork(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeJSON(w, http.StatusOK, Artwork{})
		return
	}
	art := s.artwork.Lookup(r.Context(), q)
	w.Header().Set("Cache-Control", "public, max-age=3600")
	writeJSON(w, http.StatusOK, art)
}

func isLoopbackHost(hostPort string) bool {
	h := strings.TrimSpace(hostPort)
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	h = strings.ToLower(strings.Trim(h, "[]"))
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func (s *Server) guardAPI(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Prevent DNS rebinding in loopback-only mode.
		if !s.lan && !isLoopbackHost(r.Host) {
			writeErr(w, http.StatusForbidden, "non-loopback Host rejected")
			return
		}
		if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs == "cross-site" {
			writeErr(w, http.StatusForbidden, "cross-site request blocked")
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			host := "http://" + r.Host
			hostTLS := "https://" + r.Host
			if origin != host && origin != hostTLS {
				writeErr(w, http.StatusForbidden, "cross-origin request blocked")
				return
			}
		}
		if s.token != "" {
			got := r.URL.Query().Get("token")
			if got == "" {
				got = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			}
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
				writeErr(w, http.StatusUnauthorized, "invalid or missing token")
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, indexHTML)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || s.backend.Status == nil {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	st, err := s.backend.Status(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || s.backend.Search == nil {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeJSON(w, http.StatusOK, []provider.Result{})
		return
	}
	results, err := s.backend.Search(r.Context(), q)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, results)
}

func (s *Server) handleSearchStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher, _ := w.(http.Flusher)

	emit := func(b SearchBatch) {
		if r.Context().Err() != nil {
			return
		}
		raw, err := json.Marshal(b)
		if err != nil {
			return
		}
		_, _ = io.WriteString(w, "data: ")
		_, _ = w.Write(raw)
		_, _ = io.WriteString(w, "\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}

	if q == "" {
		emit(SearchBatch{Results: []provider.Result{}, Done: true})
		return
	}
	if s.backend.SearchStream != nil {
		_ = s.backend.SearchStream(r.Context(), q, emit)
		return
	}
	if s.backend.Search != nil {
		res, err := s.backend.Search(r.Context(), q)
		if err == nil {
			emit(SearchBatch{Results: res, Done: true})
			return
		}
	}
	emit(SearchBatch{Results: []provider.Result{}, Done: true})
}

func (s *Server) handlePlayStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || s.backend.PlayStatus == nil {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	st, err := s.backend.PlayStatus(r.Context(), r.URL.Query().Get("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleOpenPlayer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || s.backend.OpenPlayer == nil {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	resp, err := s.backend.OpenPlayer(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleMediaVideo proxies the daemon's active stream on the Web UI's own
// origin, automatically picking ffmpeg live fragmented-MP4 remuxing for MKV /
// non-browser containers and forwarding Range headers for direct streams.
func (s *Server) handleMediaVideo(w http.ResponseWriter, r *http.Request) {
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || s.backend.PlayStatus == nil {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	st, err := s.backend.PlayStatus(r.Context(), r.URL.Query().Get("id"))
	if err != nil || st.URL == "" {
		http.Error(w, "stream not ready", http.StatusNotFound)
		return
	}

	mode := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("mode")))
	if mode == "" {
		mode = "auto"
	}

	upstream := st.URL
	switch mode {
	case "remux":
		if st.RemuxURL != "" && st.HasFFmpeg {
			upstream = st.RemuxURL
		}
	case "compat":
		if st.RemuxURL != "" && st.HasFFmpeg {
			upstream = st.RemuxURL + "?transcode=1"
		}
	case "direct":
		upstream = st.URL
	default: // auto
		if st.NeedsRemux && st.HasFFmpeg && st.RemuxURL != "" {
			upstream = st.RemuxURL
		}
	}

	if ss := strings.TrimSpace(r.URL.Query().Get("ss")); ss != "" && strings.Contains(upstream, "/remux/") {
		sep := "?"
		if strings.Contains(upstream, "?") {
			sep = "&"
		}
		upstream += sep + "ss=" + url.QueryEscape(ss)
	}

	s.proxyMedia(w, r, upstream)
}

func (s *Server) handleMediaSub(w http.ResponseWriter, r *http.Request) {
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || s.backend.PlayStatus == nil {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	st, err := s.backend.PlayStatus(r.Context(), r.URL.Query().Get("id"))
	if err != nil || st.VTTURL == "" {
		http.NotFound(w, r)
		return
	}
	s.proxyMedia(w, r, st.VTTURL)
}

// proxyBufPool reuses 256 KiB streaming buffers across HTTP media proxy requests,
// cutting per-request heap allocations and syscall count on 1080p/4K streams.
var proxyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 256<<10)
		return &b
	},
}

func (s *Server) proxyMedia(w http.ResponseWriter, r *http.Request, upstream string) {
	req, err := http.NewRequestWithContext(r.Context(), r.Method, upstream, nil)
	if err != nil {
		http.Error(w, "bad upstream stream", http.StatusBadGateway)
		return
	}
	isRemux := strings.Contains(upstream, "/remux/")
	if rng := r.Header.Get("Range"); rng != "" && !isRemux {
		req.Header.Set("Range", rng)
	}
	resp, err := s.proxyCl.Do(req)
	if err != nil {
		http.Error(w, "stream unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	for _, hdr := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Cache-Control"} {
		if v := resp.Header.Get(hdr); v != "" {
			w.Header().Set(hdr, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		return
	}
	bufPtr := proxyBufPool.Get().(*[]byte)
	defer proxyBufPool.Put(bufPtr)
	buf := *bufPtr

	// Direct Range responses stream at full kernel/TCP coalescing speed without
	// per-chunk Flush storms; live ffmpeg remux streams flush progressively.
	if !isRemux {
		_, _ = io.CopyBuffer(w, resp.Body, buf)
		return
	}
	flusher, _ := w.(http.Flusher)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if readErr != nil {
			return
		}
	}
}

func handlePost[Req any, Resp any](fn func(context.Context, Req) (Resp, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || fn == nil {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req Req
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		resp, err := fn(r.Context(), req)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
