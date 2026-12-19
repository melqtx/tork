package webui

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/melqtx/tork/internal/provider"
	"github.com/melqtx/tork/internal/session"
)

func TestWebUILoopbackAndAuth(t *testing.T) {
	backend := Backend{
		Status: func(context.Context) (session.APIStatus, error) {
			return session.APIStatus{
				PID:         42,
				DownloadDir: "/tmp/tork",
				Downloads:   []session.APIDownload{{Hash: "abcd1234", Name: "Test.mkv", State: "downloading", Progress: 0.4}},
			}, nil
		},
		Search: func(_ context.Context, q string) ([]provider.Result, error) {
			return []provider.Result{{Title: "Result for " + q, Provider: "knaben", Seeders: 99}}, nil
		},
	}

	// 1. Loopback server rejects cross-origin requests and serves HTML + JSON.
	srv, err := Start("127.0.0.1:0", false, backend)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer srv.Close()

	resp, err := http.Get(srv.URL())
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / failed: resp=%v err=%v", resp, err)
	}
	resp.Body.Close()

	// Cross-origin request must be refused.
	req, _ := http.NewRequest(http.MethodGet, srv.URL()+"/api/status", nil)
	req.Header.Set("Origin", "https://evil.example")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin status = %d, want 403", resp.StatusCode)
	}

	// Valid search call.
	resp, err = http.Get(srv.URL() + "/api/search?q=ubuntu")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/search failed: %v %v", resp, err)
	}
	var results []provider.Result
	if err := json.NewDecoder(resp.Body).Decode(&results); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(results) != 1 || !strings.Contains(results[0].Title, "ubuntu") {
		t.Fatalf("unexpected search results: %+v", results)
	}

	// 2. LAN mode enforces bearer/query token.
	lanSrv, err := Start("127.0.0.1:0", true, backend)
	if err != nil {
		t.Fatalf("Start LAN failed: %v", err)
	}
	defer lanSrv.Close()

	resp, err = http.Get("http://" + lanSrv.Addr() + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated LAN status = %d, want 401", resp.StatusCode)
	}

	resp, err = http.Get("http://" + lanSrv.Addr() + "/api/status?token=" + lanSrv.Token())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated LAN status = %d, want 200", resp.StatusCode)
	}
}

func TestWebUIMediaProxyForwardsRangeAndRemux(t *testing.T) {
	upstreamVideo := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	upstreamRemux := []byte("ftypisom-remuxed-mp4-stream")
	upstreamVTT := []byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHi\n")

	mux := http.NewServeMux()
	mux.HandleFunc("/s/tok/movie.mkv", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Header.Get("Range") == "bytes=0-9" {
			w.Header().Set("Content-Range", "bytes 0-9/36")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(upstreamVideo[:10])
			return
		}
		_, _ = w.Write(upstreamVideo)
	})
	mux.HandleFunc("/remux/tok/stream.mp4", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write(upstreamRemux)
	})
	mux.HandleFunc("/vtt/tok/sub.vtt", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
		_, _ = w.Write(upstreamVTT)
	})
	up := &http.Server{Handler: mux}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go up.Serve(ln)
	defer up.Close()
	base := "http://" + ln.Addr().String()

	srv, err := Start("127.0.0.1:0", false, Backend{
		PlayStatus: func(context.Context, string) (session.APIPlayResponse, error) {
			return session.APIPlayResponse{
				ID:         "p1",
				Phase:      "ready",
				URL:        base + "/s/tok/movie.mkv",
				RemuxURL:   base + "/remux/tok/stream.mp4",
				VTTURL:     base + "/vtt/tok/sub.vtt",
				NeedsRemux: true,
				HasFFmpeg:  true,
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// Auto mode picks remux for MKV when ffmpeg is available.
	resp, err := http.Get(srv.URL() + "/api/media/video?id=p1&mode=auto")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("auto remux failed: %v %v", resp, err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != string(upstreamRemux) {
		t.Fatalf("auto remux body = %q, want %q", string(body), string(upstreamRemux))
	}

	// Direct mode forwards Range requests cleanly.
	req, _ := http.NewRequest(http.MethodGet, srv.URL()+"/api/media/video?id=p1&mode=direct", nil)
	req.Header.Set("Range", "bytes=0-9")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("direct range failed: %v %v", resp, err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != string(upstreamVideo[:10]) {
		t.Fatalf("direct range body = %q, want %q", string(body), string(upstreamVideo[:10]))
	}

	// WebVTT subtitle proxy.
	resp, err = http.Get(srv.URL() + "/api/media/sub?id=p1")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("sub proxy failed: %v %v", resp, err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.HasPrefix(string(body), "WEBVTT") {
		t.Fatalf("sub body = %q", string(body))
	}
}

func TestCleanMediaTitle(t *testing.T) {
	cases := []struct {
		in        string
		wantTitle string
		wantYear  string
	}{
		{"Spider-Man Brand New Day (2026) [1080p WEB-DL x265]", "Spider-Man Brand New Day", "2026"},
		{"Spider-Man Brand New Day (2026) [", "Spider-Man Brand New Day", "2026"},
		{"Dune.Part.Two.2024.2160p.BluRay.REMUX.HEVC.mkv", "Dune Part Two", "2024"},
		{"Severance.S02E05.1080p.WEB.H264", "Severance", ""},
	}
	for _, tc := range cases {
		gotTitle, gotYear := CleanMediaTitle(tc.in)
		if gotTitle != tc.wantTitle || gotYear != tc.wantYear {
			t.Errorf("CleanMediaTitle(%q) = (%q, %q), want (%q, %q)", tc.in, gotTitle, gotYear, tc.wantTitle, tc.wantYear)
		}
	}
}

func TestSearchStreamSSE(t *testing.T) {
	srv, err := Start("127.0.0.1:0", false, Backend{
		SearchStream: func(_ context.Context, q string, emit func(SearchBatch)) error {
			emit(SearchBatch{
				Results:      []provider.Result{{Title: q + " 1080p", Seeders: 42, Magnet: "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"}},
				SourcesDone:  1,
				SourcesTotal: 2,
				Done:         false,
			})
			emit(SearchBatch{
				Results:      []provider.Result{{Title: q + " 1080p", Seeders: 42, Magnet: "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"}},
				SourcesDone:  2,
				SourcesTotal: 2,
				Done:         true,
			})
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	resp, err := http.Get(srv.URL() + "/api/search/stream?q=dune")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("search stream failed: %v %v", resp, err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("unexpected content-type: %q", ct)
	}
	raw, _ := io.ReadAll(resp.Body)
	body := string(raw)
	if strings.Count(body, "data: ") != 2 || !strings.Contains(body, `"done":true`) || !strings.Contains(body, "dune 1080p") {
		t.Fatalf("unexpected SSE stream body:\n%s", body)
	}
}
