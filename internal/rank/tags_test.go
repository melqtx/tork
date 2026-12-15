package rank

import "testing"

func TestParse(t *testing.T) {
	cases := []struct {
		title string
		want  Tags
	}{
		{
			"[SubsPlease] Sousou no Frieren - 28 (1080p) [ABCD1234].mkv",
			Tags{Resolution: Res1080, Group: "SubsPlease"},
		},
		{
			"Severance.S02E05.1080p.WEB.H264-SuccessfulCrab",
			Tags{Resolution: Res1080, Source: SrcWebDL, Codec: "x264", Season: 2, Episode: 5, Group: "SuccessfulCrab"},
		},
		{
			"Inception 2010 MULTi 2160p UHD BluRay REMUX HDR HEVC-GROUP",
			Tags{Resolution: Res2160, Source: SrcRemux, Codec: "x265", HDR: true, Group: "GROUP"},
		},
		{
			"Breaking Bad S01-S05 Complete 1080p BluRay x265",
			Tags{Resolution: Res1080, Source: SrcBluRay, Codec: "x265", Season: 1, SeasonEnd: 5, Complete: true},
		},
		{
			"Some Movie 2023 720p HDCAM x264",
			Tags{Resolution: Res720, Source: SrcCam, Codec: "x264"},
		},
		{
			"The Office Season 3 Complete WEB-DL",
			Tags{Source: SrcWebDL, Season: 3, Complete: true},
		},
		{
			"Random.Movie.480p.DVDRip.XviD",
			Tags{Resolution: Res480, Source: SrcDVD},
		},
	}
	for _, c := range cases {
		got := Parse(c.title)
		if got != c.want {
			t.Errorf("Parse(%q)\n got  %+v\n want %+v", c.title, got, c.want)
		}
	}
}

func TestIsPack(t *testing.T) {
	cases := []struct {
		title string
		want  bool
	}{
		{"Breaking Bad S01-S05 Complete 1080p", true},
		{"The Office Season 3 Complete", true},
		{"Show S02 1080p WEB", true},     // season, no episode
		{"Show S02E05 1080p WEB", false}, // single episode
		{"Attack on Titan Complete Series", true},
		{"Some Movie 2010 1080p", false}, // no season at all
	}
	for _, c := range cases {
		if got := Parse(c.title).IsPack(); got != c.want {
			t.Errorf("IsPack(%q) = %v, want %v", c.title, got, c.want)
		}
	}
}

func TestContentWordsAreNotSourceTags(t *testing.T) {
	for _, title := range []string{"Spiderman Web of Shadows-RELOADED", "Cam 2018", "Dark Web", "The Web-Slinger"} {
		if got := Parse(title).Source; got != SrcUnknown {
			t.Errorf("%q parsed as %v", title, got)
		}
	}
}

func TestParseExtendedTags(t *testing.T) {
	cases := []struct {
		title string
		want  Tags
	}{
		{
			"[Erai-raws] Jujutsu Kaisen - 1x02 [1080p][Multiple Subtitle].mkv",
			Tags{Resolution: Res1080, Season: 1, Episode: 2, Group: "Erai-raws"},
		},
		{
			"Show.01x02.720p.HDTV.x264-GRP",
			Tags{Resolution: Res720, Source: SrcHDTV, Codec: "x264", Season: 1, Episode: 2, Group: "GRP"},
		},
		{
			"Shōgun.2024.S01E01-E04.1080p.WEB-DL.DDP5.1.Atmos.H.265-NTb",
			Tags{Resolution: Res1080, Source: SrcWebDL, Codec: "x265", Season: 1, Episode: 1, EpisodeEnd: 4, Audio: "Atmos", Group: "NTb"},
		},
		{
			"Show.S01E01E02.1080i.HDTV.PROPER.x264-LOL",
			Tags{Resolution: Res1080, Source: SrcHDTV, Codec: "x264", Season: 1, Episode: 1, EpisodeEnd: 2, Proper: true, Group: "LOL"},
		},
		{
			"Dune.Part.Two.2024.2160p.IMAX.BluRay.TrueHD.DV.HDR10Plus.10bit.x265.REPACK-FraMeSToR",
			Tags{Resolution: Res2160, Source: SrcBluRay, Codec: "x265", HDR: true, DV: true, Audio: "TrueHD", Proper: true, Edition: "IMAX", BitDepth: 10, Group: "FraMeSToR"},
		},
		{
			"Oppenheimer.2023.1080p.BluRay.DTS-HD.MA.5.1.x264-CtrlHD",
			Tags{Resolution: Res1080, Source: SrcBluRay, Codec: "x264", Audio: "DTS-HD", Group: "CtrlHD"},
		},
		{
			"Blade.Runner.1982.Directors.Cut.Remastered.1080p.BluRay.FLAC.x265-Tigole",
			Tags{Resolution: Res1080, Source: SrcBluRay, Codec: "x265", Audio: "FLAC", Edition: "Directors Cut", Group: "Tigole"},
		},
		{
			"LOTR.2001.Extended.1080p.WEB-DL.DDP5.1.H264-FLUX",
			Tags{Resolution: Res1080, Source: SrcWebDL, Codec: "x264", Audio: "DDP5.1", Edition: "Extended", Group: "FLUX"},
		},
		{
			"Schindler's.List.1993.Remastered.1080p.BluRay.10-bit.AV1-GRP",
			Tags{Resolution: Res1080, Source: SrcBluRay, Codec: "av1", Edition: "Remastered", BitDepth: 10, Group: "GRP"},
		},
	}
	for _, c := range cases {
		got := Parse(c.title)
		if got != c.want {
			t.Errorf("Parse(%q)\n got  %+v\n want %+v", c.title, got, c.want)
		}
	}
}
