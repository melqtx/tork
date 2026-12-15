package rank

import (
	"testing"

	"github.com/melqtx/tork/internal/provider"
)

func scoreOf(title string, seeders, leechers int, prov string, trusted bool) float64 {
	r := provider.Result{Title: title, Seeders: seeders, Leechers: leechers, Provider: prov, Trusted: trusted}
	return Score(r, Parse(title), DefaultWeights())
}

func TestQualityBeatsRawSeeders(t *testing.T) {
	// A 1080p WEB-DL with modest seeders must outrank a CAM with a huge swarm.
	good := scoreOf("Movie 2023 1080p WEB-DL x264", 100, 10, "1337x", false)
	cam := scoreOf("Movie 2023 720p HDCAM x264", 2000, 50, "1337x", false)
	if good <= cam {
		t.Errorf("1080p WEB-DL (%.1f) should beat CAM (%.1f)", good, cam)
	}
}

func TestDeadTorrentSinks(t *testing.T) {
	dead := scoreOf("Movie 2023 2160p REMUX", 0, 0, "1337x", false)
	alive := scoreOf("Movie 2023 480p", 3, 1, "1337x", false)
	if dead >= alive {
		t.Errorf("0-seeder torrent (%.1f) must sink below a live one (%.1f)", dead, alive)
	}
}

func TestHealthBreaksTies(t *testing.T) {
	// Same quality and seeders; the healthier swarm (fewer leechers) wins.
	healthy := scoreOf("Movie 2023 1080p WEB-DL", 100, 5, "1337x", false)
	leechy := scoreOf("Movie 2023 1080p WEB-DL", 100, 400, "1337x", false)
	if healthy <= leechy {
		t.Errorf("healthier swarm (%.1f) should beat leech-heavy (%.1f)", healthy, leechy)
	}
}

func TestTrustedBoost(t *testing.T) {
	trusted := scoreOf("Anime 01 1080p", 100, 10, "nyaa", true)
	untrusted := scoreOf("Anime 01 1080p", 100, 10, "nyaa", false)
	if trusted <= untrusted {
		t.Errorf("trusted (%.1f) should beat untrusted (%.1f)", trusted, untrusted)
	}
}

func TestUnknownAvailabilityDoesNotReceiveDeadPenalty(t *testing.T) {
	w := DefaultWeights()
	r := provider.Result{Title: "Example 1080p", SeedersUnknown: true, LeechersUnknown: true}
	unknown := Score(r, Parse(r.Title), w)
	r.SeedersUnknown = false
	zero := Score(r, Parse(r.Title), w)
	// Unknown receives only a mild uncertainty penalty, never DeadPenalty.
	if unknown-zero < w.DeadPenalty-50 {
		t.Fatalf("unknown=%.1f zero=%.1f (expected unknown far above zero)", unknown, zero)
	}
	// A real live torrent with 2 seeders (even with heavy leeching) must beat unknown availability.
	live := Score(provider.Result{Title: "Example 1080p", Seeders: 2, Leechers: 30}, Parse("Example 1080p"), w)
	if live <= unknown {
		t.Fatalf("2-seeder live torrent (%.2f) should beat unknown availability (%.2f)", live, unknown)
	}
}

func TestQualityAndCorroborationBoosts(t *testing.T) {
	w := DefaultWeights()
	base := scoreOf("Movie 2023 1080p BluRay x265", 100, 10, "1337x", false)
	hdr := scoreOf("Movie 2023 1080p BluRay HDR x265", 100, 10, "1337x", false)
	dv := scoreOf("Movie 2023 1080p BluRay DV x265", 100, 10, "1337x", false)
	proper := scoreOf("Movie 2023 1080p BluRay PROPER x265", 100, 10, "1337x", false)
	atmos := scoreOf("Movie 2023 1080p BluRay Atmos x265", 100, 10, "1337x", false)

	if hdr-base != 3 {
		t.Errorf("HDR boost = %.1f, want 3", hdr-base)
	}
	if dv-base != 4 {
		t.Errorf("DV boost = %.1f, want 4", dv-base)
	}
	if proper-base != 5 {
		t.Errorf("PROPER boost = %.1f, want 5", proper-base)
	}
	if atmos-base != 3 {
		t.Errorf("Audio boost = %.1f, want 3", atmos-base)
	}

	r := provider.Result{Title: "Movie 2023 1080p BluRay x265", Seeders: 100, Leechers: 10, Provider: "1337x"}
	s0 := Score(r, Parse(r.Title), w)
	r.AlsoOn = []string{"yts", "knaben", "torrentgalaxy"} // log2(1+3) = 2 -> +10
	s3 := Score(r, Parse(r.Title), w)
	if s3-s0 != 10 {
		t.Errorf("AlsoOn corroboration boost = %.2f, want 10", s3-s0)
	}
}
