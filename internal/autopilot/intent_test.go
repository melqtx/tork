package autopilot

import (
	"testing"

	"github.com/melqtx/tork/internal/rank"
)

func TestParseIntent(t *testing.T) {
	cases := []struct {
		raw        string
		query      string
		res        rank.Resolution
		allSeasons bool
		season     int
	}{
		{"download all breaking bad seasons 1080p", "breaking bad", rank.Res1080, true, 0},
		{"inception 2010 2160p", "inception 2010", rank.Res2160, false, 0},
		{"the office season 3", "the office", rank.ResUnknown, false, 3},
		{"get severance complete 4k", "severance", rank.Res2160, true, 0},
		{"attack on titan", "attack on titan", rank.ResUnknown, false, 0},
		// Titles containing filler-like words must NEVER be mangled.
		{"Get Out", "Get Out", rank.ResUnknown, false, 0},
		{"Get Out 2017 1080p", "Get Out 2017", rank.Res1080, false, 0},
		{"Need for Speed", "Need for Speed", rank.ResUnknown, false, 0},
		{"The Last of Us", "The Last of Us", rank.ResUnknown, false, 0},
		{"Full Metal Jacket", "Full Metal Jacket", rank.ResUnknown, false, 0},
		{"All Quiet on the Western Front", "All Quiet on the Western Front", rank.ResUnknown, false, 0},
		{"please download for me The Last of Us season 1 1080p", "The Last of Us", rank.Res1080, false, 1},
		{"get me Get Out 2017 1080p", "Get Out 2017", rank.Res1080, false, 0},
	}
	for _, c := range cases {
		in := ParseIntent(c.raw)
		if in.Query != c.query {
			t.Errorf("ParseIntent(%q).Query = %q, want %q", c.raw, in.Query, c.query)
		}
		if in.WantRes != c.res {
			t.Errorf("ParseIntent(%q).WantRes = %v, want %v", c.raw, in.WantRes, c.res)
		}
		if in.AllSeasons != c.allSeasons {
			t.Errorf("ParseIntent(%q).AllSeasons = %v, want %v", c.raw, in.AllSeasons, c.allSeasons)
		}
		if in.Season != c.season {
			t.Errorf("ParseIntent(%q).Season = %d, want %d", c.raw, in.Season, c.season)
		}
	}
}

func TestParseIntentExtractsNaturalSizeLimit(t *testing.T) {
	in := ParseIntent("grab dune 2024 2160p under 12.5GB")
	if in.Query != "dune 2024" {
		t.Fatalf("Query = %q, want dune 2024", in.Query)
	}
	want := int64(12.5 * (1 << 30))
	if in.MaxSizeBytes != want {
		t.Fatalf("MaxSizeBytes = %d, want %d", in.MaxSizeBytes, want)
	}
}

func TestParseSizeLimit(t *testing.T) {
	got, err := ParseSizeLimit("1.5 GiB")
	if err != nil || got != int64(1.5*(1<<30)) {
		t.Fatalf("ParseSizeLimit = %d, %v", got, err)
	}
	if _, err := ParseSizeLimit("lots"); err == nil {
		t.Fatal("ParseSizeLimit accepted a non-size")
	}
	if _, err := ParseSizeLimit("999999999999999TB"); err == nil {
		t.Fatal("ParseSizeLimit accepted an overflowing size")
	}
}

func TestParseIntentExtractsEpisodeYearSourceCodec(t *testing.T) {
	in := ParseIntent("download severance s02e05 1080p web-dl x265")
	if in.Query != "severance" {
		t.Errorf("Query = %q, want severance", in.Query)
	}
	if in.Season != 2 || in.Episode != 5 {
		t.Errorf("Season=%d Episode=%d, want 2/5", in.Season, in.Episode)
	}
	if in.WantRes != rank.Res1080 || in.WantSource != rank.SrcWebDL || in.WantCodec != "x265" {
		t.Errorf("Res=%v Source=%v Codec=%q", in.WantRes, in.WantSource, in.WantCodec)
	}
	if in.Plural {
		t.Error("single episode request should not set Plural")
	}

	in2 := ParseIntent("inception 2010 2160p bluray av1")
	if in2.Year != "2010" || in2.WantSource != rank.SrcBluRay || in2.WantCodec != "av1" || in2.WantRes != rank.Res2160 {
		t.Errorf("unexpected intent: %+v", in2)
	}
}
