package rank

import (
	"fmt"
	"testing"

	"github.com/melqtx/tork/internal/provider"
)

var sampleTitles = []string{
	"Project.Hail.Mary.2026.2160p.WEB-DL.DDP5.1.Atmos.H.265-RDNYB",
	"Project Hail Mary (2026) 2160p WEBRip 5.1 10Bit x265 -YTS",
	"[SubsPlease] Sousou no Frieren - 28 (1080p) [ABCD1234].mkv",
	"Severance.S02E05.1080p.WEB.H264-SuccessfulCrab",
	"Inception 2010 MULTi 2160p UHD BluRay REMUX HDR HEVC-GROUP",
	"Breaking Bad S01-S05 Complete 1080p BluRay x265",
	"Oppenheimer.2023.1080p.IMAX.BluRay.DTS-HD.MA.5.1.x264-FraMeSToR",
	"Dune.Part.Two.2024.2160p.AMZN.WEB-DL.DDP5.1.Atmos.DV.HDR10Plus.H.265-FLUX",
	"The.Office.US.Season.3.Complete.1080p.WEB-DL.DDP5.1.H.264-NTb",
	"Blade.Runner.2049.2017.1080p.BluRay.x265.10bit.AAC5.1-Tigole",
	"Some.Movie.2023.720p.HDCAM.x264-NOGRP",
	"Проект «Конец света» / Project Hail Mary [2026, США, фантастика, WEB-DL 1080p]",
	"Spider-Man.No.Way.Home.2021.1080p.EXTENDED.BluRay.x264.PROPER-SPARKS",
	"Schindler's.List.1993.Remastered.1080p.BluRay.FLAC.x264-CtrlHD",
	"Amélie.2001.1080p.BluRay.x265.10bit-RARBG",
	"Shōgun.2024.S01E01-E04.1080p.DSNP.WEB-DL.DDP5.1.Atmos.H.264-NTb",
	"[Erai-raws] Jujutsu Kaisen - 1x02 [1080p][Multiple Subtitle].mkv",
	"Dark.Web.2020.1080p.WEB-DL.H264-EVO",
	"Oppenheimer 2023 Hindi Dubbed 1080p WEBRip x264",
	"Random.Movie.480p.DVDRip.XviD-SAiNTS",
}

func makeBenchResults(n int) []provider.Result {
	res := make([]provider.Result, n)
	for i := 0; i < n; i++ {
		title := sampleTitles[i%len(sampleTitles)]
		if i >= len(sampleTitles) {
			title = fmt.Sprintf("%s", title)
		}
		res[i] = provider.Result{
			Title:     title,
			Provider:  "1337x",
			Seeders:   (i*37)%500 + 1,
			Leechers:  (i * 13) % 100,
			SizeBytes: int64(2<<30) + int64(i%10)*(256<<20),
			Trusted:   i%5 == 0,
		}
	}
	return res
}

func BenchmarkParse(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = Parse(sampleTitles[i%len(sampleTitles)])
	}
}

func BenchmarkSplitTitle(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, _ = SplitTitle(sampleTitles[i%len(sampleTitles)])
	}
}

func BenchmarkReleaseGroup(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = ReleaseGroup(sampleTitles[i%len(sampleTitles)])
	}
}

func BenchmarkScore(b *testing.B) {
	results := makeBenchResults(len(sampleTitles))
	tags := make([]Tags, len(results))
	for i, r := range results {
		tags[i] = Parse(r.Title)
	}
	w := DefaultWeights()
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		idx := i % len(results)
		_ = Score(results[idx], tags[idx], w)
	}
}

func BenchmarkScoreQuery(b *testing.B) {
	results := makeBenchResults(len(sampleTitles))
	tags := make([]Tags, len(results))
	for i, r := range results {
		tags[i] = Parse(r.Title)
	}
	pq := PrepareQuery("project hail mary 2026 1080p")
	w := DefaultWeights()
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		idx := i % len(results)
		_, _ = ScoreQuery(pq, results[idx], tags[idx], w)
	}
}

func BenchmarkFullPipeline500(b *testing.B) {
	results := makeBenchResults(500)
	w := DefaultWeights()
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		for _, r := range results {
			t := Parse(r.Title)
			_ = Score(r, t, w)
			_ = GroupKey(r.Title, t)
			_ = Noisy("project hail mary 2026", r.Title, t, r.Seeders, r.KnownSeeders())
		}
	}
}

func BenchmarkFullPipeline2000(b *testing.B) {
	results := makeBenchResults(2000)
	w := DefaultWeights()
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		for _, r := range results {
			t := Parse(r.Title)
			_ = Score(r, t, w)
			_ = GroupKey(r.Title, t)
			_ = Noisy("project hail mary 2026", r.Title, t, r.Seeders, r.KnownSeeders())
		}
	}
}

func BenchmarkFullQueryPipeline500(b *testing.B) {
	results := makeBenchResults(500)
	w := DefaultWeights()
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		pq := PrepareQuery("project hail mary 2026 1080p")
		for _, r := range results {
			t := Parse(r.Title)
			_, _ = ScoreQuery(pq, r, t, w)
			_ = GroupKey(r.Title, t)
		}
	}
}

func BenchmarkFullQueryPipeline2000(b *testing.B) {
	results := makeBenchResults(2000)
	w := DefaultWeights()
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		pq := PrepareQuery("project hail mary 2026 1080p")
		for _, r := range results {
			t := Parse(r.Title)
			_, _ = ScoreQuery(pq, r, t, w)
			_ = GroupKey(r.Title, t)
		}
	}
}
