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
		{"Film.1080p.BluRay.x264-GRP", "Film", 2020, false},
		{"Film.2020.1080p.BluRay.x264-GRP", "Film", 0, false},
	} {
		if got := MovieLeads(tc.name, tc.title, tc.year); got != tc.want {
			t.Errorf("MovieLeads(%q, %q, %d) = %v, want %v", tc.name, tc.title, tc.year, got, tc.want)
		}
	}
}
