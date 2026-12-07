package sources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/melqtx/tork/internal/config"
)

func TestDiscoverProwlarrAndImport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/indexer" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("X-Api-Key") != "secret-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`[
			{"id":1,"name":"TorrentLeech","enable":true,"protocol":"torrent"},
			{"id":2,"name":"DisabledSite","enable":false,"protocol":"torrent"},
			{"id":3,"name":"NZBGeek","enable":true,"protocol":"usenet"},
			{"id":4,"name":"Nyaa Private","enable":true,"protocol":"torrent"}
		]`))
	}))
	defer srv.Close()

	items, backend, err := DiscoverIndexers(context.Background(), srv.Client(), srv.URL, "secret-key")
	if err != nil {
		t.Fatalf("DiscoverIndexers failed: %v", err)
	}
	if backend != "prowlarr" {
		t.Fatalf("backend = %q, want prowlarr", backend)
	}
	if len(items) != 2 {
		t.Fatalf("got %d items, want 2: %+v", len(items), items)
	}
	if items[0].SearchURL != srv.URL+"/1/api" || items[1].SearchURL != srv.URL+"/4/api" {
		t.Fatalf("unexpected search URLs: %+v", items)
	}

	cfg, err := config.LoadFrom(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	imp, err := ImportIndexers(cfg, backend, items)
	if err != nil {
		t.Fatalf("ImportIndexers failed: %v", err)
	}
	if len(imp.Added) != 2 || len(imp.Updated) != 0 {
		t.Fatalf("unexpected import counts: added=%d updated=%d", len(imp.Added), len(imp.Updated))
	}

	// Re-importing should update rather than fail or duplicate.
	imp2, err := ImportIndexers(cfg, backend, items)
	if err != nil {
		t.Fatalf("re-import failed: %v", err)
	}
	if len(imp2.Added) != 0 || len(imp2.Updated) != 2 {
		t.Fatalf("unexpected re-import counts: added=%d updated=%d", len(imp2.Added), len(imp2.Updated))
	}
}

func TestDiscoverJackett(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v2.0/indexers/all/results/torznab/api") {
			if r.URL.Query().Get("apikey") != "jkey" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<indexers>
  <indexer id="rutracker" configured="true"><title>RuTracker</title></indexer>
  <indexer id="unconfigured" configured="false"><title>Ignored</title></indexer>
</indexers>`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	items, backend, err := DiscoverIndexers(context.Background(), srv.Client(), srv.URL, "jkey")
	if err != nil {
		t.Fatalf("DiscoverIndexers failed: %v", err)
	}
	if backend != "jackett" || len(items) != 1 || items[0].Name != "RuTracker" {
		t.Fatalf("unexpected jackett discovery: backend=%q items=%+v", backend, items)
	}
	if !strings.HasSuffix(items[0].SearchURL, "/api/v2.0/indexers/rutracker/results/torznab/api") {
		t.Fatalf("unexpected jackett URL: %s", items[0].SearchURL)
	}
}
