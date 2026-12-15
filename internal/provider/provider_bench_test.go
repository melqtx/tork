package provider

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"
)

func BenchmarkExtractInfoHashHex(b *testing.B) {
	lowerMagnet := BuildMagnet("0123456789abcdef0123456789abcdef01234567", "Ubuntu 24.04 LTS 1080p", DefaultTrackers)
	upperMagnet := "magnet:?xt=urn:btih:ABCDEFABCDEFABCDEFABCDEFABCDEFABCDEFABCD&dn=Release&tr=udp%3A%2F%2Ftracker.opentrackr.org%3A1337%2Fannounce"
	b32Magnet := "magnet:?xt=urn:btih:AEJQW23MNFQXIY3PNVZXG43FMNXXK43F&dn=Release"

	b.Run("lowercase_v1", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if h := ExtractInfoHashHex(lowerMagnet); len(h) != 40 {
				b.Fatalf("unexpected hash %q", h)
			}
		}
	})
	b.Run("uppercase_v1", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if h := ExtractInfoHashHex(upperMagnet); len(h) != 40 {
				b.Fatalf("unexpected hash %q", h)
			}
		}
	})
	b.Run("base32_v1", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if h := ExtractInfoHashHex(b32Magnet); len(h) != 40 {
				b.Fatalf("unexpected hash %q", h)
			}
		}
	})
}

func BenchmarkTrackerCountFast(b *testing.B) {
	magnet := BuildMagnet("0123456789abcdef0123456789abcdef01234567", "Ubuntu", DefaultTrackers)
	cached := Result{Magnet: magnet, CachedTrackers: DefaultTrackers, TrackerCount: len(DefaultTrackers)}
	uncached := Result{Magnet: magnet}

	b.Run("cached", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if cached.TrackerCountFast() != len(DefaultTrackers) {
				b.Fatal("wrong count")
			}
		}
	})
	b.Run("scan_magnet", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if uncached.TrackerCountFast() != len(DefaultTrackers) {
				b.Fatal("wrong count")
			}
		}
	})
}

func BenchmarkMergeAll(b *testing.B) {
	// 150 listings across 3 indexers collapsing to 50 unique torrents.
	const unique = 50
	listings := make([]Result, 0, unique*3)
	providers := []string{"knaben", "tpb", "yts"}
	for i := 0; i < unique; i++ {
		hash := fmt.Sprintf("%040x", i+1)
		for pIdx, prov := range providers {
			tr := DefaultTrackers[:10+pIdx*3]
			listings = append(listings, Result{
				Title:          fmt.Sprintf("Movie.Title.%d.2024.1080p.BluRay.x265-%s", i, prov),
				Provider:       prov,
				Seeders:        (i+1)*10 + pIdx*50,
				Leechers:       5 + pIdx,
				SizeBytes:      2 << 30,
				Size:           "2.0 GiB",
				Category:       "Movies",
				InfoHashHex:    hash,
				Magnet:         BuildMagnet(hash, "Movie", tr),
				CachedTrackers: tr,
				TrackerCount:   len(tr),
			})
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		merged := MergeAll(listings)
		if len(merged) != unique {
			b.Fatalf("merged = %d, want %d", len(merged), unique)
		}
	}
}

func BenchmarkParsers(b *testing.B) {
	knabenHTML, err := os.ReadFile(filepath.Join("testdata", "knaben.html"))
	if err != nil {
		b.Fatal(err)
	}
	detailHTML, err := os.ReadFile(filepath.Join("testdata", "1337x_detail.html"))
	if err != nil {
		b.Fatal(err)
	}
	tpbJSON, err := os.ReadFile(filepath.Join("testdata", "apibay.json"))
	if err != nil {
		b.Fatal(err)
	}
	nyaaRSS, err := os.ReadFile(filepath.Join("testdata", "nyaa.rss"))
	if err != nil {
		b.Fatal(err)
	}

	b.Run("knaben_html", func(b *testing.B) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(knabenHTML)
		}))
		defer srv.Close()
		k := NewKnaben(srv.Client(), srv.URL)
		out := make(chan Result, 64)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := k.searchHTML(context.Background(), "fight club", out); err != nil {
				b.Fatal(err)
			}
			for len(out) > 0 {
				<-out
			}
		}
	})

	b.Run("detail_stream_magnet", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			m, blocked, err := ExtractMagnetFromHTML(bytes.NewReader(detailHTML))
			if err != nil || blocked || m == "" {
				b.Fatalf("stream extract failed: %q %v %v", m, blocked, err)
			}
		}
	})

	b.Run("detail_goquery_dom_baseline", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			doc, err := goquery.NewDocumentFromReader(bytes.NewReader(detailHTML))
			if err != nil {
				b.Fatal(err)
			}
			m, _ := doc.Find(`a[href^="magnet:?"]`).First().Attr("href")
			if m == "" {
				b.Fatal("empty magnet")
			}
		}
	})

	b.Run("tpb_json", func(b *testing.B) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(tpbJSON)
		}))
		defer srv.Close()
		p := NewPirateBay(srv.Client(), srv.URL)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rows, err := p.fetchResults(context.Background(), srv.URL+"/q.php?q=ubuntu", "ubuntu")
			if err != nil || len(rows) == 0 {
				b.Fatalf("tpb parse failed: %v %d", err, len(rows))
			}
		}
	})

	b.Run("nyaa_rss", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			var feed nyaaFeed
			if err := xml.NewDecoder(bytes.NewReader(nyaaRSS)).Decode(&feed); err != nil {
				b.Fatal(err)
			}
			for _, it := range feed.Channel.Items {
				h := NormalizeInfoHashHex(strings.TrimSpace(it.InfoHash))
				if h == "" {
					b.Fatal("invalid hash")
				}
				_ = BuildMagnet(h, it.Title, DefaultTrackers)
			}
		}
	})
}
