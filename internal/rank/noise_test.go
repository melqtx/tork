package rank

import (
	"reflect"
	"testing"

	"github.com/melqtx/tork/internal/provider"
)

func TestNoisy(t *testing.T) {
	cases := []struct {
		name    string
		query   string
		title   string
		seeders int
		want    bool
	}{
		{"clean release", "oppenheimer", "Oppenheimer 2023 1080p BluRay x264-GRP", 120, false},
		{"dead swarm", "oppenheimer", "Oppenheimer 2023 1080p BluRay x264-GRP", 0, true},
		{"cam", "oppenheimer", "Oppenheimer 2023 HDCAM x264", 50, true},
		{"hdts", "oppenheimer", "Oppenheimer 2023 HDTS 720p", 50, true},
		{"soundtrack", "oppenheimer", "Oppenheimer 2023 Original Soundtrack FLAC", 40, true},
		{"real story", "the conjuring", "The Conjuring Based on a Real Story Documentary", 30, true},
		{"hindi dubbed on plain search", "oppenheimer", "Oppenheimer 2023 1080p Hindi Dubbed", 200, true},
		{"vostfr on plain search", "oppenheimer", "Oppenheimer 2023 1080p VOSTFR", 15, true},
		// The user asked for the language: it is what they want, not noise.
		{"hindi search keeps hindi", "oppenheimer hindi", "Oppenheimer 2023 1080p Hindi Dubbed", 200, false},
		{"vostfr search keeps vostfr", "oppenheimer vostfr", "Oppenheimer 2023 1080p VOSTFR", 15, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tags := Parse(tc.title)
			if got := Noisy(tc.query, tc.title, tags, tc.seeders); got != tc.want {
				t.Fatalf("Noisy(%q, %q, %d) = %v, want %v", tc.query, tc.title, tc.seeders, got, tc.want)
			}
		})
	}
}

func TestNoiseReasons(t *testing.T) {
	cases := []struct {
		name    string
		query   string
		title   string
		seeders int
		want    []string
	}{
		{"zero seed", "oppenheimer", "Oppenheimer 2023 1080p BluRay", 0, []string{"zero seed"}},
		{"cam", "oppenheimer", "Oppenheimer 2023 HDTS 720p", 12, []string{"cam"}},
		{"soundtrack", "oppenheimer", "Oppenheimer Original OST FLAC", 10, []string{"soundtrack"}},
		{"real story", "oppenheimer", "Oppenheimer The Real Story Documentary", 10, []string{"real story"}},
		{"language variant on plain search", "oppenheimer", "Oppenheimer 2023 Hindi Dubbed", 10, []string{"language variant"}},
		{"language requested is not noise", "oppenheimer hindi", "Oppenheimer 2023 Hindi Dubbed", 10, nil},
		{"combined", "oppenheimer", "Oppenheimer HDCAM Hindi Dubbed OST", 0, []string{"zero seed", "cam", "soundtrack", "language variant"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tags := Parse(tc.title)
			if got := NoiseReasons(tc.query, tc.title, tags, tc.seeders); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("NoiseReasons(%q, %q, %d) = %#v, want %#v", tc.query, tc.title, tc.seeders, got, tc.want)
			}
			if got := Noisy(tc.query, tc.title, tags, tc.seeders); got != (len(tc.want) > 0) {
				t.Fatalf("Noisy(%q, %q, %d) = %v, want %v", tc.query, tc.title, tc.seeders, got, len(tc.want) > 0)
			}
		})
	}
}

func TestSuspiciousReasons(t *testing.T) {
	cases := []struct {
		name     string
		res      provider.Result
		want     []string
		hardFake bool
	}{
		{
			name: "clean movie",
			res:  provider.Result{Title: "Dune.2021.1080p.BluRay.x265-GRP", SizeBytes: 4 << 30, Category: "Movies"},
			want: nil,
		},
		{
			name:     "exe media trap",
			res:      provider.Result{Title: "Dune.2024.1080p.WEB-DL.mp4.exe", SizeBytes: 15 << 20, Category: "Movies"},
			want:     []string{"malware trap", "suspiciously small for resolution"},
			hardFake: true,
		},
		{
			name:     "lnk trap",
			res:      provider.Result{Title: "Oppenheimer 2023 1080p.lnk", Category: "Movies"},
			want:     []string{"malware trap"},
			hardFake: true,
		},
		{
			name:     "scr trap",
			res:      provider.Result{Title: "Movie.2024.scr", Category: "Movies"},
			want:     []string{"malware trap"},
			hardFake: true,
		},
		{
			name:     "password trap",
			res:      provider.Result{Title: "Dune 2024 1080p Password Protected RAR", Category: "Movies"},
			want:     []string{"password trap"},
			hardFake: true,
		},
		{
			name:     "tiny 1080p movie",
			res:      provider.Result{Title: "Inception 2010 1080p BluRay x265", SizeBytes: 85 << 20, Category: "Movies"},
			want:     []string{"suspiciously small for resolution"},
			hardFake: true,
		},
		{
			name:     "tiny 2160p movie",
			res:      provider.Result{Title: "Inception 2010 2160p WEB-DL", SizeBytes: 150 << 20, Category: "Movies"},
			want:     []string{"suspiciously small for resolution"},
			hardFake: true,
		},
		{
			name: "normal 1080p TV episode 180MB is ok",
			res:  provider.Result{Title: "The Office S03E01 1080p WEB-DL", SizeBytes: 180 << 20, Category: "TV"},
			want: nil,
		},
		{
			name: "3D HSBS",
			res:  provider.Result{Title: "Avatar 2009 1080p 3D HSBS BluRay", SizeBytes: 8 << 30},
			want: []string{"3d"},
		},
		{
			name: "hardcoded subs",
			res:  provider.Result{Title: "Movie 2024 1080p KORSUB HC WEBRip", SizeBytes: 2 << 30},
			want: []string{"hardcoded subs"},
		},
		{
			name: "screener",
			res:  provider.Result{Title: "Movie 2024 DVDSCR x264", SizeBytes: 1 << 30},
			want: []string{"screener"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SuspiciousReasons(tc.res, Parse(tc.res.Title))
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("SuspiciousReasons(%q) = %#v, want %#v", tc.res.Title, got, tc.want)
			}
			if IsHardFake(got) != tc.hardFake {
				t.Fatalf("IsHardFake(%#v) = %v, want %v", got, IsHardFake(got), tc.hardFake)
			}
		})
	}
}
