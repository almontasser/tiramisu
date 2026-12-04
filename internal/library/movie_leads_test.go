package library

import "testing"

// Radarr's rule for a release found by text: the title, then the year. The names are the
// movie sync's filings of 3 December 2026 and the cases Radarr's cleaning covers.
func TestMovieLeads(t *testing.T) {
	for _, tc := range []struct {
		name, title string
		year        int
		want        bool
	}{
		{"Paper.Tiger.2026.1080p.CAM.H264-CinemaCity", "Paper Tiger", 2026, true},
		{"misthytmin_x_nergal_(perform_behemoths_sventevith)-live_at_wacken_open_air_(2026)-ddc-1080p-h264-2026-srp", "Behemoth", 2026, false},
		{"Mickeys.Home.Alone.2026.MULTI.1080p.DSNP.WEB-DL.DDP5.1.x264-AndreMor", "Mickey's Home Alone", 2026, true},
		{"Josephine 2026 1080p HC CAM x264-NLSubs-SJK", "Josephine", 2026, true},
		{"Blade.Runner.2049.2017.1080p.BluRay.x264-GRP", "Blade Runner 2049", 2017, true},
		{"The.Lord.Rings.Fellowship.Ring.2001.1080p.BluRay", "The Lord of the Rings: The Fellowship of the Ring", 2001, true},
		{"Spider-Man.No.Way.Home.2021.1080p.WEB", "Spider-Man: No Way Home", 2021, true},
		{"Film.2026", "Film", 2026, true},
		{"Film.2020.1080p.BluRay.x264-GRP", "Film", 2021, false},
		{"Another.Film.2020.1080p.BluRay.x264-GRP", "Film", 2020, false},
		// A name with no year is read up to its resolution (Radarr's parser would not read it).
		{"Film.1080p.BluRay.x264-GRP", "Film", 2020, true},
		{"Another.Film.1080p.BluRay.x264-GRP", "Film", 2020, false},
		{"Film.2020.1080p.BluRay.x264-GRP", "Film", 0, false},
	} {
		if got := MovieLeads(tc.name, []string{tc.title}, tc.year); got != tc.want {
			t.Errorf("MovieLeads(%q, %q, %d) = %v, want %v", tc.name, tc.title, tc.year, got, tc.want)
		}
	}
}

// The health job's first dry run (2026-12-04): the film upgrades it planned, by the film asked
// for. A wrong title is refused, a substring never matches, a year must be the film's, and a
// title TMDB lists among the alternative or translated titles is the film's.
func TestMovieLeadsDryRunPicks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		titles []string
		year   int
		want   bool
	}{
		{"[Sav1or] Ginga Eiyuu Densetsu: Die Neue These (Legend of the Galactic Heroes: The New Thesis) Seasons S1 + S2 + S3 + S4 [1080p]", []string{"Cam"}, 2018, false},
		{"[Judas] Hanazakari no Kimitachi e (For You in Full Blossom) (Season 02) [1080p][HEVC x265 10bit]", []string{"NAZA"}, 2026, false},
		{"[ToonsHub] All Wishes Come True (2026) 1080p BSITE WEB-DL AAC2.0 H.264", []string{"All Wishes Come True"}, 2026, true},
		{"Ali.G.Who.Iz.I.2026.1080p.AMZN.WEB-DL.DDP5.1.H.264-GRP", []string{"Ali G: Who Iz I"}, 2026, true},
		{"MaXXXine.2024.1080p.AMZN.WEBRip.DDP5.1.x265.10bit-GalaxyRG265", []string{"MaXXXine"}, 2024, true},
		{"Spider-Man.Across.The.Spider-Verse.2023.1080p.BluRay.x264-ROEN", []string{"Spider-Man: Across the Spider-Verse"}, 2023, true},
		{"Hopeu.2026.1080p.AMZN.WEB-DL.DDP5.1.H.264-GRP", []string{"Hope"}, 2026, false},
		{"Hopeu.2026.1080p.AMZN.WEB-DL.DDP5.1.H.264-GRP", []string{"Hope", "Hopeu"}, 2026, true},
		{"Il.bambino.1080p.NF.WEB-DL.MULTi.DDP5.1.H.264-GRP", []string{"The Child"}, 2026, false},
		{"Il.bambino.1080p.NF.WEB-DL.MULTi.DDP5.1.H.264-GRP", []string{"The Child", "Il bambino"}, 2026, true},
		{"Cam.2018.1080p.NF.WEB-DL.DDP5.1.x264-NTG", []string{"Cam"}, 2018, true},
		{"Cam.2019.1080p.NF.WEB-DL.DDP5.1.x264-NTG", []string{"Cam"}, 2018, false},
		{"Amelie.2001.1080p.BluRay.x264-GRP", []string{"Amélie"}, 2001, true},
		{"Fast.and.Furious.2009.1080p.BluRay.x264-GRP", []string{"Fast & Furious"}, 2009, true},
		{"Blade.Runner.2049.2017.1080p.BluRay.x264-GRP", []string{"Blade Runner"}, 1982, false},
	} {
		if got := MovieLeads(tc.name, tc.titles, tc.year); got != tc.want {
			t.Errorf("MovieLeads(%q, %q, %d) = %v, want %v", tc.name, tc.titles, tc.year, got, tc.want)
		}
	}
}

// Quality and language tags are read after the title and year: the film Cam is no CAM.
func TestFilmTail(t *testing.T) {
	for _, tc := range []struct {
		name, title string
		year        int
		want        string
	}{
		{"Cam.2018.1080p.NF.WEB-DL", "Cam", 2018, ".1080p.NF.WEB-DL"},
		{"Ghost Soldier (2026) 1080p HC DCPRip AAC5 1 [Ukr Dub]", "Ghost Soldier", 2026, ") 1080p HC DCPRip AAC5 1 [Ukr Dub]"},
		{"Other.Film.2018.HDCAM.x264", "Cam", 2018, "2018.HDCAM.x264"},
		{"[Grp] Other Film HDCAM", "Cam", 2018, "Other Film HDCAM"},
		{"Cam", "Cam", 2018, ""},
		{"Cam.mkv", "Cam", 2018, ""},
	} {
		if got := FilmTail(tc.name, []string{tc.title}, tc.year); got != tc.want {
			t.Errorf("FilmTail(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Radarr's WrongYear: the film's title with another year, which SecondaryYear might accept.
func TestMovieTitleMatchWrongYear(t *testing.T) {
	if end, wrong := MovieTitleMatch("Cam.2019.1080p.WEB", []string{"Cam"}, 2018); end >= 0 || !wrong {
		t.Errorf("Cam 2019 for Cam 2018: end %d wrong year %v", end, wrong)
	}
	if _, wrong := MovieTitleMatch("Other.2019.1080p.WEB", []string{"Cam"}, 2018); wrong {
		t.Error("another title read as a wrong year")
	}
}
