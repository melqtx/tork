package automation

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/melqtx/tork/internal/config"
)

func TestWatchDirQueuesAndRenamesOnce(t *testing.T) {
	dir := t.TempDir()
	torFile := filepath.Join(dir, "ubuntu.torrent")
	magFile := filepath.Join(dir, "arch.magnet")
	if err := os.WriteFile(torFile, []byte("dummy"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(magFile, []byte("magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var got []string
	r := &Runner{
		queue: func(_ context.Context, target, _, _ string) error {
			got = append(got, target)
			return nil
		},
	}

	if n := r.ScanWatchDir(context.Background(), dir); n != 2 {
		t.Fatalf("first scan queued %d, want 2", n)
	}
	if n := r.ScanWatchDir(context.Background(), dir); n != 0 {
		t.Fatalf("second scan queued %d, want 0 (already renamed to .added)", n)
	}
	if _, err := os.Stat(torFile + ".added"); err != nil {
		t.Fatalf("expected .torrent.added: %v", err)
	}
	if _, err := os.Stat(magFile + ".added"); err != nil {
		t.Fatalf("expected .magnet.added: %v", err)
	}
}

func TestRSSRuleFiltersAndDeduplicates(t *testing.T) {
	feed := `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>Linux</title>
  <item>
    <title>Ubuntu 24.04.2 Desktop amd64</title>
    <guid>u24</guid>
    <link>magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa</link>
  </item>
  <item>
    <title>Ubuntu 24.04 Beta Desktop</title>
    <guid>u24-beta</guid>
    <link>magnet:?xt=urn:btih:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb</link>
  </item>
  <item>
    <title>Fedora 42 Workstation</title>
    <guid>f42</guid>
    <link>magnet:?xt=urn:btih:cccccccccccccccccccccccccccccccccccccccc</link>
  </item>
</channel></rss>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(feed))
	}))
	defer srv.Close()

	var queued []string
	r := &Runner{
		client:   srv.Client(),
		seenPath: filepath.Join(t.TempDir(), "rss-seen.json"),
		seen:     map[string]time.Time{},
		queue: func(_ context.Context, target, title, cat string) error {
			queued = append(queued, title+"|"+cat)
			return nil
		},
	}
	rule := config.RSSRuleConfig{
		Name:     "Ubuntu",
		URL:      srv.URL,
		Include:  `ubuntu.*24\.04`,
		Exclude:  `beta`,
		Category: "linux",
	}

	n, err := r.RunRSSRule(context.Background(), rule)
	if err != nil || n != 1 {
		t.Fatalf("first run = (%d, %v), want (1, nil)", n, err)
	}
	if len(queued) != 1 || queued[0] != "Ubuntu 24.04.2 Desktop amd64|linux" {
		t.Fatalf("queued = %v", queued)
	}

	// Second run must skip the already-seen infohash.
	n2, err := r.RunRSSRule(context.Background(), rule)
	if err != nil || n2 != 0 {
		t.Fatalf("second run = (%d, %v), want (0, nil)", n2, err)
	}
}
