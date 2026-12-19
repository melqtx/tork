package webui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseEpisode(t *testing.T) {
	cases := []struct {
		in   string
		s, e int
		ok   bool
	}{
		{"Breaking.Bad.S02E09.1080p.BluRay.mkv", 2, 9, true},
		{"Severance s1e10 2160p", 1, 10, true},
		{"The.Office.3x05.WEBRip.mp4", 3, 5, true},
		{"Spider-Man Brand New Day (2026) 1080p", 0, 0, false},
	}
	for _, tc := range cases {
		s, e, ok := parseEpisode(tc.in)
		if s != tc.s || e != tc.e || ok != tc.ok {
			t.Errorf("parseEpisode(%q) = (%d,%d,%v), want (%d,%d,%v)", tc.in, s, e, ok, tc.s, tc.e, tc.ok)
		}
	}
}

func TestIsAllowedSubURL(t *testing.T) {
	if !isAllowedSubURL("https://subs5.strem.io/en/download/file/123") {
		t.Fatal("expected strem.io subtitle URL to be allowed")
	}
	if !isAllowedSubURL("https://dl.opensubtitles.org/en/download/sub/123") {
		t.Fatal("expected opensubtitles.org URL to be allowed")
	}
	if isAllowedSubURL("http://127.0.0.1:47919/api/status") {
		t.Fatal("loopback HTTP must be rejected in production")
	}
	if isAllowedSubURL("http://169.254.169.254/latest/meta-data/") {
		t.Fatal("metadata IP must be rejected")
	}
	if isAllowedSubURL("https://evil.example.com/sub.srt") {
		t.Fatal("arbitrary host must be rejected")
	}
}

func TestSubtitleSearchAndFetchVTT(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/subtitles/movie/tt0133093.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"subtitles":[
				{"id":"1","url":"` + srv.URL + `/sub1.srt","lang":"spa","movieReleaseName":"720p.BluRay"},
				{"id":"2","url":"` + srv.URL + `/sub2.srt","lang":"eng","movieReleaseName":"1080p.WEBRip.YTS"},
				{"id":"3","url":"` + srv.URL + `/sub3.srt","lang":"eng","movieReleaseName":"480p.CAM"}
			]}`))
		case "/sub2.srt":
			_, _ = w.Write([]byte("1\n00:00:01,000 --> 00:00:03,500\nWake up, Neo.\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cache := newSubtitleCache(nil)
	cache.allowLoopback = true
	cache.endpoint = srv.URL

	tracks := cache.SearchOnline(context.Background(), Artwork{IMDBID: "tt0133093", Type: "movie"}, "The.Matrix.1999.1080p.WEBRip.YTS.mp4")
	if len(tracks) != 3 {
		t.Fatalf("expected 3 tracks, got %d", len(tracks))
	}
	// English + release-matching track must be ranked first.
	if tracks[0].ID != "os-2" || tracks[0].LangTag != "EN" {
		t.Fatalf("expected os-2 (EN) first, got %+v", tracks[0])
	}

	vtt, err := cache.FetchVTT(context.Background(), srv.URL+"/sub2.srt")
	if err != nil {
		t.Fatalf("FetchVTT failed: %v", err)
	}
	if !strings.HasPrefix(vtt, "WEBVTT") || !strings.Contains(vtt, "00:00:01.000 --> 00:00:03.500") {
		t.Fatalf("unexpected WebVTT output:\n%s", vtt)
	}
}
