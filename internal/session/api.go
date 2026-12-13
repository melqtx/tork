package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// APIRequest / APIResponse types for the background session's local Unix-socket
// HTTP control API (~/.tork/session/api.sock).
type APIStatus struct {
	PID            int           `json:"pid"`
	DownloadDir    string        `json:"download_dir"`
	WebURL         string        `json:"web_url,omitempty"`
	SourcesEnabled int           `json:"sources_enabled"`
	DownloadLimit  int64         `json:"download_limit_bps"`
	UploadLimit    int64         `json:"upload_limit_bps"`
	Downloads      []APIDownload `json:"downloads"`
}

type APIDownload struct {
	Hash           string  `json:"hash"`
	Name           string  `json:"name"`
	Magnet         string  `json:"magnet,omitempty"`
	Category       string  `json:"category,omitempty"`
	DownloadDir    string  `json:"download_dir,omitempty"`
	DataPath       string  `json:"data_path,omitempty"`
	State          string  `json:"state"`
	Progress       float64 `json:"progress"`
	BytesCompleted int64   `json:"bytes_completed"`
	Length         int64   `json:"length"`
	SpeedBps       float64 `json:"speed_bps"`
	UploadSpeedBps float64 `json:"upload_speed_bps"`
	PeersActive    int     `json:"peers_active"`
	PeersTotal     int     `json:"peers_total"`
	Seeders        int     `json:"seeders"`
	Seed           bool    `json:"seed"`
}

type APIAddRequest struct {
	Target      string `json:"target"`
	DownloadDir string `json:"download_dir,omitempty"`
	Category    string `json:"category,omitempty"`
}

type APIAddResponse struct {
	Hash string `json:"hash"`
	Name string `json:"name"`
}

type APIActionRequest struct {
	Hash       string `json:"hash"` // hash prefix or "all"
	DeleteData bool   `json:"delete_data,omitempty"`
}

type APIActionResponse struct {
	Affected int    `json:"affected"`
	Message  string `json:"message,omitempty"`
}

type APILimitsRequest struct {
	DownloadBps *int64 `json:"download_bps,omitempty"`
	UploadBps   *int64 `json:"upload_bps,omitempty"`
}

type APILimitsResponse struct {
	DownloadBps int64 `json:"download_bps"`
	UploadBps   int64 `json:"upload_bps"`
}

type APIPlayRequest struct {
	Target      string `json:"target"`
	Title       string `json:"title,omitempty"`
	Category    string `json:"category,omitempty"`
	DownloadDir string `json:"download_dir,omitempty"`
	Async       bool   `json:"async,omitempty"`
}

type APIPlayResponse struct {
	ID             string  `json:"id,omitempty"`
	Phase          string  `json:"phase,omitempty"` // finding_files, reading_video, buffering, ready, error
	Error          string  `json:"error,omitempty"`
	URL            string  `json:"url,omitempty"`
	RemuxURL       string  `json:"remux_url,omitempty"`
	SubtitleURL    string  `json:"subtitle_url,omitempty"`
	VTTURL         string  `json:"vtt_url,omitempty"`
	Title          string  `json:"title"`
	File           string  `json:"file,omitempty"`
	Size           int64   `json:"size,omitempty"`
	InfoHash       string  `json:"infohash,omitempty"`
	NeedsRemux     bool    `json:"needs_remux"`
	HasFFmpeg      bool    `json:"has_ffmpeg"`
	PeersActive    int     `json:"peers_active"`
	PeersTotal     int     `json:"peers_total"`
	SpeedBps       float64 `json:"speed_bps"`
	BytesCompleted int64   `json:"bytes_completed"`
}

type APIOpenPlayerResponse struct {
	Player string `json:"player"`
}

type APIWebRequest struct {
	Addr string `json:"addr,omitempty"`
	LAN  bool   `json:"lan,omitempty"`
}

type APIWebResponse struct {
	URL   string `json:"url"`
	Token string `json:"token,omitempty"`
	LAN   bool   `json:"lan"`
}

// APIHandlers supplies the engine/state callbacks served over api.sock.
type APIHandlers struct {
	Status     func() APIStatus
	Add        func(context.Context, APIAddRequest) (APIAddResponse, error)
	Pause      func(APIActionRequest) (APIActionResponse, error)
	Resume     func(APIActionRequest) (APIActionResponse, error)
	Remove     func(APIActionRequest) (APIActionResponse, error)
	Limits     func(APILimitsRequest) (APILimitsResponse, error)
	Play       func(context.Context, APIPlayRequest) (APIPlayResponse, error)
	PlayStatus func(id string) (APIPlayResponse, error)
	OpenPlayer func() (APIOpenPlayerResponse, error)
	EnsureWeb  func(APIWebRequest) (APIWebResponse, error)
}

func apiSocketPath(configDir string) string {
	return filepath.Join(configDir, "session", "api.sock")
}

// StartAPI serves h over a private owner-only Unix domain socket at
// <configDir>/session/api.sock and returns a shutdown function.
func StartAPI(configDir string, h APIHandlers) (func(), error) {
	if runtime.GOOS == "windows" {
		return func() {}, nil
	}
	sockPath := apiSocketPath(configDir)
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o700); err != nil {
		return nil, err
	}
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(sockPath, 0o600)

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || h.Status == nil {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, h.Status())
	})
	mux.HandleFunc("/v1/add", handleAPIPost(h.Add))
	mux.HandleFunc("/v1/pause", handleAPIPostNoCtx(h.Pause))
	mux.HandleFunc("/v1/resume", handleAPIPostNoCtx(h.Resume))
	mux.HandleFunc("/v1/remove", handleAPIPostNoCtx(h.Remove))
	mux.HandleFunc("/v1/limits", handleAPIPostNoCtx(h.Limits))
	mux.HandleFunc("/v1/play", handleAPIPost(h.Play))
	mux.HandleFunc("/v1/play/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || h.PlayStatus == nil {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		resp, err := h.PlayStatus(r.URL.Query().Get("id"))
		if err != nil {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("/v1/open-player", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || h.OpenPlayer == nil {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		resp, err := h.OpenPlayer()
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("/v1/web", handleAPIPostNoCtx(h.EnsureWeb))

	srvCtx, srvCancel := context.WithCancel(context.Background())
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return srvCtx },
	}
	go func() {
		_ = srv.Serve(ln)
	}()

	return func() {
		srvCancel()
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			_ = srv.Close()
		}
		_ = os.Remove(sockPath)
	}, nil
}

func handleAPIPost[Req any, Resp any](fn func(context.Context, Req) (Resp, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || fn == nil {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req Req
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		resp, err := fn(r.Context(), req)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleAPIPostNoCtx[Req any, Resp any](fn func(Req) (Resp, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || fn == nil {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req Req
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		resp, err := fn(req)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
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

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// APIClient talks to a running background session over api.sock.
type APIClient struct {
	sockPath string
	http     *http.Client
}

// NewAPIClient constructs a client targeting <configDir>/session/api.sock.
func NewAPIClient(configDir string) *APIClient {
	sock := apiSocketPath(configDir)
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		},
	}
	return &APIClient{
		sockPath: sock,
		// Rely on per-call ctx deadlines so long `tork play` metadata waits (>65s)
		// are never prematurely aborted by a client-wide timeout.
		http: &http.Client{Transport: tr},
	}
}

// Available reports whether api.sock exists and responds to /v1/status.
func (c *APIClient) Available(ctx context.Context) bool {
	if _, err := os.Stat(c.sockPath); err != nil {
		return false
	}
	reqCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	_, err := c.Status(reqCtx)
	return err == nil
}

func (c *APIClient) Status(ctx context.Context) (APIStatus, error) {
	var out APIStatus
	err := c.do(ctx, http.MethodGet, "/v1/status", nil, &out)
	return out, err
}

func (c *APIClient) Add(ctx context.Context, req APIAddRequest) (APIAddResponse, error) {
	var out APIAddResponse
	err := c.do(ctx, http.MethodPost, "/v1/add", req, &out)
	return out, err
}

func (c *APIClient) Pause(ctx context.Context, req APIActionRequest) (APIActionResponse, error) {
	var out APIActionResponse
	err := c.do(ctx, http.MethodPost, "/v1/pause", req, &out)
	return out, err
}

func (c *APIClient) Resume(ctx context.Context, req APIActionRequest) (APIActionResponse, error) {
	var out APIActionResponse
	err := c.do(ctx, http.MethodPost, "/v1/resume", req, &out)
	return out, err
}

func (c *APIClient) Remove(ctx context.Context, req APIActionRequest) (APIActionResponse, error) {
	var out APIActionResponse
	err := c.do(ctx, http.MethodPost, "/v1/remove", req, &out)
	return out, err
}

func (c *APIClient) Limits(ctx context.Context, req APILimitsRequest) (APILimitsResponse, error) {
	var out APILimitsResponse
	err := c.do(ctx, http.MethodPost, "/v1/limits", req, &out)
	return out, err
}

func (c *APIClient) Play(ctx context.Context, req APIPlayRequest) (APIPlayResponse, error) {
	var out APIPlayResponse
	err := c.do(ctx, http.MethodPost, "/v1/play", req, &out)
	return out, err
}

func (c *APIClient) PlayStatus(ctx context.Context, id string) (APIPlayResponse, error) {
	var out APIPlayResponse
	ep := "/v1/play/status"
	if id != "" {
		ep += "?id=" + url.QueryEscape(id)
	}
	err := c.do(ctx, http.MethodGet, ep, nil, &out)
	return out, err
}

func (c *APIClient) OpenPlayer(ctx context.Context) (APIOpenPlayerResponse, error) {
	var out APIOpenPlayerResponse
	err := c.do(ctx, http.MethodPost, "/v1/open-player", nil, &out)
	return out, err
}

func (c *APIClient) EnsureWeb(ctx context.Context, req APIWebRequest) (APIWebResponse, error) {
	var out APIWebResponse
	err := c.do(ctx, http.MethodPost, "/v1/web", req, &out)
	return out, err
}

func (c *APIClient) do(ctx context.Context, method, endpoint string, body any, out any) error {
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://unix"+endpoint, rdr)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		var apiErr struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(rawResp, &apiErr) == nil && apiErr.Error != "" {
			return errors.New(apiErr.Error)
		}
		return fmt.Errorf("daemon API error (%d)", resp.StatusCode)
	}
	if out != nil && len(rawResp) > 0 {
		return json.Unmarshal(rawResp, out)
	}
	return nil
}
