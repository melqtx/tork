package tui

import (
	"fmt"
	"testing"
	"time"

	"github.com/melqtx/tork/internal/aggregator"
	"github.com/melqtx/tork/internal/config"
	"github.com/melqtx/tork/internal/engine"
	"github.com/melqtx/tork/internal/provider"
	"github.com/melqtx/tork/internal/rank"
	"github.com/melqtx/tork/internal/state"
)

func benchResultsData(n int) []provider.Result {
	providers := []string{"knaben", "yts", "1337x", "nyaa", "eztv", "tpb-movies"}
	resolutions := []string{"2160p", "1080p", "720p", "480p"}
	sources := []string{"BluRay", "WEB-DL", "WEBRip", "REMUX", "HDTV"}
	codecs := []string{"x265", "x264", "AV1"}
	groups := []string{"NTb", "FLUX", "SPARKS", "YTS", "FGT", "EVO"}
	titles := []string{
		"Dune.Part.Two.2024",
		"Oppenheimer.2023",
		"Interstellar.2014",
		"Spider-Man.2002",
		"The.Matrix.1999",
		"Severance.S02E03",
		"Blade.Runner.2049.2017",
		"Andor.S01.Complete",
	}
	cats := []string{"Movies", "TV", "Anime", "Games", "Software"}
	trackers := []string{
		"udp://tracker.opentrackr.org:1337/announce",
		"udp://open.stealth.si:80/announce",
		"udp://tracker.torrent.eu.org:451/announce",
		"udp://exodus.desync.com:6969/announce",
	}

	out := make([]provider.Result, n)
	for i := 0; i < n; i++ {
		// Create ~15% cross-provider duplicate hashes to exercise mergeRow too.
		hashID := i + 1
		if i > 20 && i%7 == 0 {
			hashID = i - 13
		}
		hash := fmt.Sprintf("%040x", hashID)
		title := fmt.Sprintf("%s.%s.%s.%s-%s",
			titles[i%len(titles)],
			resolutions[i%len(resolutions)],
			sources[i%len(sources)],
			codecs[i%len(codecs)],
			groups[i%len(groups)],
		)
		if i%11 == 0 {
			title += ".HDR.DV"
		}
		sizeBytes := int64((i%18)+1) * (1 << 30)
		out[i] = provider.Result{
			Title:       title,
			Size:        humanBytes(sizeBytes),
			SizeBytes:   sizeBytes,
			Seeders:     (i*37 + 5) % 800,
			Leechers:    (i*13 + 1) % 200,
			Magnet:      provider.BuildMagnet(hash, title, trackers),
			InfoHashHex: hash,
			Provider:    providers[i%len(providers)],
			Trusted:     i%4 == 0,
			Category:    cats[i%len(cats)],
		}
	}
	return out
}

func benchPopulatedResults(n int) resultsModel {
	r := newResultsModel(rank.DefaultWeights())
	r.query = "Dune 2024"
	for _, res := range benchResultsData(n) {
		r.insertRow(res)
	}
	r.refreshFilter()
	return r
}

func BenchmarkInsertRowBatch500(b *testing.B) {
	batch := benchResultsData(500)
	weights := rank.DefaultWeights()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r := newResultsModel(weights)
		r.query = "Dune 2024"
		for _, res := range batch {
			r.insertRow(res)
		}
		r.refreshFilter()
	}
}

func BenchmarkRefreshFilterFlat500(b *testing.B) {
	r := benchPopulatedResults(500)
	r.curated = false
	r.grouped = false
	r.browser = false
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.refreshFilter()
	}
}

func BenchmarkRefreshFilterStructured500(b *testing.B) {
	r := benchPopulatedResults(500)
	r.curated = false
	r.grouped = false
	r.browser = false
	r.filterIn.SetValue("res:1080p seeders:>20 size:<10gb")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.refreshFilter()
	}
}

func BenchmarkRefreshFilterFuzzy500(b *testing.B) {
	r := benchPopulatedResults(500)
	r.curated = false
	r.grouped = false
	r.browser = false
	r.filterIn.SetValue("dune x265")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.refreshFilter()
	}
}

func BenchmarkRefreshFilterPicks500(b *testing.B) {
	r := benchPopulatedResults(500)
	r.curated = true
	r.grouped = false
	r.browser = false
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.refreshFilter()
	}
}

func BenchmarkRefreshFilterGrouped500(b *testing.B) {
	r := benchPopulatedResults(500)
	r.curated = false
	r.grouped = true
	r.browser = false
	r.refreshFilter()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.refreshFilter()
	}
}

func BenchmarkRefreshFilterGrouped2000(b *testing.B) {
	r := benchPopulatedResults(2000)
	r.curated = false
	r.grouped = true
	r.browser = false
	r.refreshFilter()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.refreshFilter()
	}
}

func benchAppForView(b *testing.B) *App {
	b.Helper()
	cfg := config.Default(b.TempDir())
	st := &state.State{}
	agg := aggregator.New(nil, time.Second, 0)
	a := New(cfg, nil, agg, st, nil)
	a.width = 140
	a.height = 40
	a.screen = screenResults
	a.results = benchPopulatedResults(500)
	return a
}

func BenchmarkAppViewFlat(b *testing.B) {
	a := benchAppForView(b)
	a.results.browser = false
	a.results.curated = false
	a.results.grouped = false
	a.results.refreshFilter()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = a.View()
	}
}

func BenchmarkAppViewPicks(b *testing.B) {
	a := benchAppForView(b)
	a.results.browser = false
	a.results.curated = true
	a.results.grouped = false
	a.results.refreshFilter()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = a.View()
	}
}

func BenchmarkAppViewGraph(b *testing.B) {
	a := benchAppForView(b)
	a.results.browser = false
	a.results.curated = false
	a.results.grouped = true
	a.results.refreshFilter()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = a.View()
	}
}

func BenchmarkAppViewDownloads(b *testing.B) {
	cfg := config.Default(b.TempDir())
	st := &state.State{}
	a := New(cfg, nil, aggregator.New(nil, time.Second, 0), st, nil)
	a.width = 140
	a.height = 40
	a.screen = screenDownloads
	snaps := make([]engine.Snapshot, 40)
	for i := range snaps {
		stateVal := engine.StateDownloading
		if i%3 == 0 {
			stateVal = engine.StateSeeding
		} else if i%5 == 0 {
			stateVal = engine.StateDone
		}
		snaps[i] = engine.Snapshot{
			Magnet:         fmt.Sprintf("magnet:?xt=urn:btih:%040x", i+1),
			Name:           fmt.Sprintf("Release.Item.%02d.2024.1080p.WEB-DL.x265-GRP", i+1),
			State:          stateVal,
			Length:         4 << 30,
			BytesCompleted: int64(i+1) * (90 << 20),
			SpeedBps:       float64(5+i) * (1 << 20),
			ETA:            time.Duration(i+1) * time.Minute,
			PeersActive:    8,
			PeersTotal:     24,
			Seeders:        12,
			DownloadDir:    cfg.DownloadDir,
			DataPath:       fmt.Sprintf("%s/item-%02d", cfg.DownloadDir, i+1),
			Metadata:       engine.MetadataStatus{Trackers: 6, Source: engine.MetadataPeers, DHTEnabled: true},
		}
	}
	a.downloads.snaps = snaps
	a.refreshDownloadItems()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = a.View()
	}
}
