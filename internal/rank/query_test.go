package rank

import (
	"testing"

	"github.com/melqtx/tork/internal/provider"
)

func TestPrepareQueryInlineOperators(t *testing.T) {
	pq := PrepareQuery(`Dune Part II res:2160p size:<15gb seeders:>=10 source:bluray codec:x265 provider:1337x cat:movies year:2024 season:1 ep:2 group:FraMeSToR audio:atmos lang:english is:hdr is:dv -cam -hindi`)

	if pq.CleanQuery != "Dune Part II" {
		t.Errorf("CleanQuery = %q, want %q", pq.CleanQuery, "Dune Part II")
	}
	if pq.Title != "dune part ii" {
		t.Errorf("Title = %q, want %q", pq.Title, "dune part ii")
	}
	if pq.StructuredFilter == "" {
		t.Error("StructuredFilter should be populated")
	}
	if pq.Tags.Resolution != Res2160 {
		t.Errorf("Resolution = %v, want 2160p", pq.Tags.Resolution)
	}
	if pq.Tags.Source != SrcBluRay {
		t.Errorf("Source = %v, want BluRay", pq.Tags.Source)
	}
	if pq.Tags.Codec != "x265" {
		t.Errorf("Codec = %q, want x265", pq.Tags.Codec)
	}
	if !pq.Tags.HDR || !pq.Tags.DV {
		t.Errorf("HDR=%v DV=%v, want both true", pq.Tags.HDR, pq.Tags.DV)
	}
	if pq.Year != "2024" || pq.Season != 1 || pq.Episode != 2 {
		t.Errorf("Year=%q Season=%d Episode=%d, want 2024/1/2", pq.Year, pq.Season, pq.Episode)
	}
	if pq.Group != "FraMeSToR" || pq.Audio != "Atmos" {
		t.Errorf("Group=%q Audio=%q, want FraMeSToR/Atmos", pq.Group, pq.Audio)
	}
	if len(pq.ExcludedTerms) != 2 || pq.ExcludedTerms[0] != "cam" || pq.ExcludedTerms[1] != "hindi" {
		t.Errorf("ExcludedTerms = %v, want [cam hindi]", pq.ExcludedTerms)
	}
	if pq.AllowsAdult {
		t.Error("AllowsAdult should be false for cat:movies")
	}

	adultPQ := PrepareQuery("something cat:xxx")
	if !adultPQ.AllowsAdult {
		t.Error("AllowsAdult should be true for cat:xxx")
	}
	adultPQ2 := PrepareQuery("something is:adult")
	if !adultPQ2.AllowsAdult {
		t.Error("AllowsAdult should be true for is:adult")
	}
}

func TestAssessQueryTitleRankingHierarchy(t *testing.T) {
	pq := PrepareQuery("Dune")

	exact := AssessQuery(pq, "Dune 2021 1080p BluRay", Parse("Dune 2021 1080p BluRay"))
	prefix := AssessQuery(pq, "Dune Part Two 2024 1080p BluRay", Parse("Dune Part Two 2024 1080p BluRay"))
	diluted := AssessQuery(pq, "Dune Complete Making Of Documentary Behind The Scenes Collection 2024 1080p", Parse("Dune Complete Making Of Documentary Behind The Scenes Collection 2024 1080p"))
	phrase := AssessQuery(pq, "Children of Dune 2003 1080p BluRay", Parse("Children of Dune 2003 1080p BluRay"))
	unrelated := AssessQuery(pq, "Oppenheimer 2023 1080p BluRay", Parse("Oppenheimer 2023 1080p BluRay"))

	if !exact.Exact || !exact.Matched || exact.TitleScore != 100 {
		t.Fatalf("exact = %+v", exact)
	}
	if !prefix.Phrase || !prefix.Matched || prefix.TitleScore >= exact.TitleScore {
		t.Fatalf("prefix (%+v) should be < exact (%+v)", prefix, exact)
	}
	if diluted.TitleScore >= prefix.TitleScore {
		t.Fatalf("diluted (%.1f) should be < prefix (%.1f)", diluted.TitleScore, prefix.TitleScore)
	}
	if !phrase.Phrase || phrase.TitleScore >= prefix.TitleScore {
		t.Fatalf("phrase (%.1f) should be < prefix (%.1f)", phrase.TitleScore, prefix.TitleScore)
	}
	if unrelated.Matched || unrelated.TitleScore != 0 {
		t.Fatalf("unrelated should not match: %+v", unrelated)
	}
}

func TestAssessQueryStopwordsCannotSatisfyMatchFloor(t *testing.T) {
	pq := PrepareQuery("The Matrix")
	m := AssessQuery(pq, "The Office S01 1080p WEB-DL", Parse("The Office S01 1080p WEB-DL"))
	if m.Matched || m.TitleScore != 0 {
		t.Fatalf("stopword-only overlap must not match: %+v", m)
	}

	// All-stopword title ("It 2017") must still match itself.
	itPQ := PrepareQuery("It 2017")
	itMatch := AssessQuery(itPQ, "It 2017 1080p BluRay", Parse("It 2017 1080p BluRay"))
	if !itMatch.Matched || !itMatch.Exact {
		t.Fatalf("all-stopword title should match itself: %+v", itMatch)
	}
}

func TestAssessQueryTypoAndRomanAndUnicode(t *testing.T) {
	// Damerau-Levenshtein <= 1 typo tolerance (transposition, omission, substitution) for len >= 5.
	for _, tc := range []struct {
		query, title string
	}{
		{"Openheimer", "Oppenheimer 2023 1080p BluRay"},
		{"Inceptoin", "Inception 2010 1080p BluRay"},
		{"Severence", "Severance S02E05 1080p WEB-DL"},
		{"Dune Part 2", "Dune Part II 2024 1080p BluRay"},
		{"Rocky III", "Rocky 3 1982 1080p BluRay"},
		{"Fast X", "Fast 10 2023 1080p BluRay"},
		{"Amelie", "Amélie (2001) 1080p BluRay"},
		{"Shogun", "Shōgun 2024 S01E01 1080p WEB-DL"},
		{"Schindlers List", "Schindler's List 1993 1080p BluRay"},
		{"Fast and Furious", "Fast & Furious 2009 1080p BluRay"},
	} {
		pq := PrepareQuery(tc.query)
		m := AssessQuery(pq, tc.title, Parse(tc.title))
		if !m.Matched {
			t.Errorf("query %q should match %q, got %+v", tc.query, tc.title, m)
		}
	}

	// Leading "I" must NOT match "1" ("I Robot" vs "1 Robot").
	pq := PrepareQuery("I Robot")
	m := AssessQuery(pq, "1 Robot 2004 1080p", Parse("1 Robot 2004 1080p"))
	if m.Exact {
		t.Errorf("leading I should not exact-match leading 1: %+v", m)
	}
}

func TestScoreQueryRelevanceNoiseAndMalware(t *testing.T) {
	w := DefaultWeights()
	pq := PrepareQuery("Oppenheimer 2023 1080p")

	clean := provider.Result{Title: "Oppenheimer 2023 1080p BluRay x265-GRP", Seeders: 30, Leechers: 5, SizeBytes: 4 << 30}
	noisy := provider.Result{Title: "Oppenheimer 2023 Hindi Dubbed 1080p BluRay x265", Seeders: 500, Leechers: 5, SizeBytes: 4 << 30}
	malware := provider.Result{Title: "Oppenheimer.2023.1080p.BluRay.mp4.exe", Seeders: 5000, Leechers: 10, SizeBytes: 15 << 20}
	unrelated := provider.Result{Title: "Popular Pinned Movie 2024 2160p BluRay", Seeders: 50000, Leechers: 100, SizeBytes: 10 << 30}

	sClean, mClean := ScoreQuery(pq, clean, Parse(clean.Title), w)
	sNoisy, _ := ScoreQuery(pq, noisy, Parse(noisy.Title), w)
	sMalware, _ := ScoreQuery(pq, malware, Parse(malware.Title), w)
	sUnrelated, mUnrelated := ScoreQuery(pq, unrelated, Parse(unrelated.Title), w)

	if !mClean.Matched {
		t.Fatalf("clean should match: %+v", mClean)
	}
	if mUnrelated.Matched {
		t.Fatalf("unrelated should not match: %+v", mUnrelated)
	}
	if sClean <= sNoisy {
		t.Errorf("clean (%.1f) should beat noisy (%.1f)", sClean, sNoisy)
	}
	if sClean <= sMalware+200 {
		t.Errorf("clean (%.1f) should crush malware (%.1f)", sClean, sMalware)
	}
	if sClean <= sUnrelated {
		t.Errorf("clean (%.1f) should beat unrelated high-seeder pinned torrent (%.1f)", sClean, sUnrelated)
	}
}
