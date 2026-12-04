package engines

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"tiramisu/internal/catalog/tmdb"
)

// fakeTMDBNamesakes serves Doctor Who (1963, id 121: 26 seasons, S02 of 39 episodes) and its
// namesakes Doctor Who (2005, id 57243: 13 seasons of 13) and Doctor Who (2023, id 239770: 2
// seasons of 8), with "Doctor Who Confidential" in the search, which is not one; Lonely Show (id
// 500), which has none; Broken Show (id 600), whose name search TMDB refuses; and Twin Show (id
// 700), whose namesake's details (id 701) TMDB answers 401 with an error body.
func fakeTMDBNamesakes(t *testing.T) {
	t.Helper()
	seasons := func(n, eps int, except map[int]int) string {
		var s []string
		for i := 1; i <= n; i++ {
			c := eps
			if e, ok := except[i]; ok {
				c = e
			}
			s = append(s, fmt.Sprintf(`{"season_number":%d,"episode_count":%d}`, i, c))
		}
		return "[" + strings.Join(s, ",") + "]"
	}
	episodes := func(titles ...string) string {
		var s []string
		for i, ti := range titles {
			s = append(s, fmt.Sprintf(`{"season_number":2,"episode_number":%d,"name":%q}`, i+1, ti))
		}
		return `{"episodes":[` + strings.Join(s, ",") + `]}`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/tv":
			switch r.URL.Query().Get("query") {
			case "Doctor Who":
				fmt.Fprint(w, `{"results":[{"id":57243,"name":"Doctor Who","first_air_date":"2005-03-26"},
					{"id":121,"name":"Doctor Who","first_air_date":"1963-11-23"},
					{"id":9001,"name":"Doctor Who Confidential","first_air_date":"2005-03-26"},
					{"id":239770,"name":"Doctor Who","first_air_date":"2025-04-12"}]}`)
			case "Twin Show":
				fmt.Fprint(w, `{"results":[{"id":700,"name":"Twin Show"},{"id":701,"name":"Twin Show"}]}`)
			case "Lonely Show":
				fmt.Fprint(w, `{"results":[{"id":500,"name":"Lonely Show","first_air_date":"2020-01-01"}]}`)
			default:
				http.Error(w, "refused", http.StatusForbidden)
			}
		case "/tv/121":
			fmt.Fprintf(w, `{"id":121,"name":"Doctor Who","first_air_date":"1963-11-23","number_of_seasons":26,"seasons":%s}`, seasons(26, 40, map[int]int{2: 39}))
		case "/tv/57243":
			fmt.Fprintf(w, `{"id":57243,"name":"Doctor Who","first_air_date":"2005-03-26","number_of_seasons":13,"seasons":%s}`, seasons(13, 13, nil))
		case "/tv/239770":
			fmt.Fprintf(w, `{"id":239770,"name":"Doctor Who","first_air_date":"2025-04-12","number_of_seasons":2,"seasons":%s}`, seasons(2, 8, nil))
		case "/tv/121/season/2":
			fmt.Fprint(w, episodes("Planet of Giants (1)", "Planet of Giants (2)", "Planet of Giants (3)", "World's End", "The Daleks",
				"The Crusade (Part 1)", "The Crusade (Part 2)"))
		case "/tv/57243/season/2":
			fmt.Fprint(w, episodes("New Earth", "Tooth and Claw", "School Reunion", "The Girl in the Fireplace", "Rise of the Cybermen",
				"The Age of Steel", "The Idiot's Lantern"))
		case "/tv/239770/season/2":
			fmt.Fprint(w, episodes("The Robot Revolution", "Lux", "The Well", "Lucky Day", "The Story and the Engine",
				"The Interstellar Song Contest", "Wish World"))
		case "/tv/701":
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"success":false,"status_code":7,"status_message":"Invalid API key"}`)
		case "/tv/700/alternative_titles", "/tv/121/alternative_titles", "/tv/500/alternative_titles", "/tv/600/alternative_titles":
			fmt.Fprint(w, `{"results":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	old := tmdb.SetBaseURLForTest(srv.URL)
	t.Cleanup(func() { tmdb.SetBaseURLForTest(old) })
	for _, id := range []int{121, 500, 600, 700} {
		namesakeCache.Delete(id)
	}
}

var (
	doctorWho1963 = &tmdb.TVDetail{ID: 121, Name: "Doctor Who", FirstAirDate: "1963-11-23", NumberOfSeasons: 26,
		Seasons: []tmdb.Season{{SeasonNumber: 2, EpisodeCount: 39}, {SeasonNumber: 22, EpisodeCount: 40}}}
	lonelyShow = &tmdb.TVDetail{ID: 500, Name: "Lonely Show", FirstAirDate: "2020-01-01", NumberOfSeasons: 2,
		Seasons: []tmdb.Season{{SeasonNumber: 1, EpisodeCount: 8}, {SeasonNumber: 2, EpisodeCount: 8}}}
	brokenShow = &tmdb.TVDetail{ID: 600, Name: "Broken Show", FirstAirDate: "2020-01-01", NumberOfSeasons: 1,
		Seasons: []tmdb.Season{{SeasonNumber: 1, EpisodeCount: 8}}}
)

// 2026-12-04: NZBgeek tags every Doctor Who release with tvdbid 76107, Doctor Who (1963)'s, and
// two 2025 episodes of the 2023 series were filed as Doctor Who (1963) S02E06 and S02E07. A
// release whose numbers a namesake has too is the show's only when it names the show's year or
// an episode title of the show's; one whose numbers no namesake has is the show's as before.
func TestNamesakeReleasesOfDoctorWho(t *testing.T) {
	fakeTMDBNamesakes(t)
	e := p12TVEngine()
	e.tmdb = tmdb.NewClient("k")
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"Doctor.Who.S02E06.The.Interstellar.Song.Contest.1080p.DSNP.WEB-DL.DDP5.1.H.264-GRP", false},
		{"Doctor.Who.S02E07.Wish.World.1080p.DSNP.WEB-DL.DDP5.1.H.264-GRP", false},
		{"Doctor.Who.S02E06.The.Age.Of.Steel.720p.HDTV.x264-GRP", false},
		{"Doctor Who S02E06 SD XVID DVDRip - Day of Reckoning", false},
		{"Doctor.Who.2005.S02E06.The.Age.Of.Steel.720p.HDTV.x264-GRP", false},
		{"Doctor.Who.S02E06.1080p.WEB.h264-GRP", false}, // no episode title
		{"Doctor.Who.S02.1080p.BluRay.x264-GRP", false}, // a pack of a season the namesakes have
		{"Doctor Who Complete Series 1080p BluRay x264-GRP", false},
		{"Doctor.Who.S01-S03.1080p.BluRay.x264-GRP", false},
		{"Doctor.Who.s22e05.1080p.BluRay.DTSHD.MA2.0.H.264-NTb", true},
		{"Doctor.Who.S14E11.The.Deadly.Assassin.Part.Three.1080p.BluRay.x264-GRP", true},
		{"Doctor.Who.S05E23.The.Web.of.Fear.Part.One.1080p.BluRay.x264-GRP", true},
		{"Doctor.Who.1963.S02E06.The.Crusade.Part.1.iNTERNAL.DVDrip.x264-GRP", true},
		{"Doctor.Who.S03E31.Animated.Reconstruction.Colour.The.Hall.of.Dolls.1080p.WEB.h264-GRP", true},
		{"Doctor.Who.S02E06.The.Crusade.Part.One.1080p.BluRay.x264-GRP", true}, // the 1963 title
		{"Doctor.Who.S02E07.The.Crusade.Part.2.720p.BluRay.x264-GRP", true},
		{"Doctor.Who.S22.1080p.BluRay.x264-GRP", true}, // a pack of a season only the 1963 show has
	} {
		for _, tvdb := range []int{76107, 0} { // tagged with the show's id, and named only
			ref := e.showRef(ctx, 76107, "tt0056751", 121, doctorWho1963)
			s := torrentStream(tc.name, "1080p", 200, 2)
			s.TvdbID = tvdb
			got, by := ref.owns(s)
			if got != tc.want {
				t.Errorf("%s (tvdb %d): %v by %s, want %v", tc.name, tvdb, got, by, tc.want)
			}
			// A refusal leaves the search not conclusive: the namesake rule's, or the year rule's
			// for a name with another year ("Doctor.Who.2005").
			if inc := ref.namesakes.inconclusive() || ref.wrongYear.Load(); inc == tc.want {
				t.Errorf("%s (tvdb %d): inconclusive %v", tc.name, tvdb, inc)
			}
		}
	}
}

// A show without a namesake keeps its releases as before, and a namesake search TMDB refuses
// keeps them too, with the search not conclusive.
func TestNamesakeRuleLeavesOtherShows(t *testing.T) {
	fakeTMDBNamesakes(t)
	e := p12TVEngine()
	e.tmdb = tmdb.NewClient("k")
	ctx := context.Background()
	ref := e.showRef(ctx, 0, "", 500, lonelyShow)
	for _, n := range []string{"Lonely.Show.S02.1080p.WEB.h264-GRP", "Lonely.Show.S02E06.1080p.WEB.h264-GRP"} {
		if ok, by := ref.owns(torrentStream(n, "1080p", 200, 2)); !ok {
			t.Errorf("%s refused by %s", n, by)
		}
	}
	if ref.namesakes.inconclusive() {
		t.Error("a show without a namesake is inconclusive")
	}
	ref = e.showRef(ctx, 0, "", 600, brokenShow)
	if ok, by := ref.owns(torrentStream("Broken.Show.S01E01.1080p.WEB.h264-GRP", "1080p", 200, 2)); !ok {
		t.Errorf("refused by %s when TMDB failed", by)
	}
	if !ref.namesakes.inconclusive() {
		t.Error("a failed namesake search is conclusive")
	}
	if _, ok := namesakeCache.Load(600); ok {
		t.Error("a failed namesake search was cached")
	}
	// TMDB's error answer for a namesake's details decodes to a show of nothing: a failure too.
	twin := &tmdb.TVDetail{ID: 700, Name: "Twin Show", FirstAirDate: "2020-01-01"}
	if ref = e.showRef(ctx, 0, "", 700, twin); !ref.namesakes.inconclusive() {
		t.Error("a namesake TMDB answered 401 for is conclusive")
	}
	if _, ok := namesakeCache.Load(700); ok {
		t.Error("a namesake TMDB answered 401 for was cached")
	}
	e.tmdb = nil
	if ref := e.showRef(ctx, 0, "", 121, doctorWho1963); ref.namesakes != nil {
		t.Error("namesakes without TMDB")
	}
}

// Through a search (the syncs, the health job, Find missing and the Library search all run
// getStreams): the namesakes' releases are not candidates, and their refusal, or a namesake
// search TMDB refused, leaves the season not Strict, so nothing condemns it.
func TestNamesakeRefusalNeverCondemns(t *testing.T) {
	fakeTMDBNamesakes(t)
	ctx := context.Background()
	item := func(n int, title string) map[string]any {
		it := torrentItem(n, title, 2)
		it["tvdbId"] = 76107
		return it
	}
	for _, tc := range []struct {
		details *tmdb.TVDetail
		tvdb    int
		items   []map[string]any
		want    []string
		strict  bool
	}{
		{doctorWho1963, 76107, []map[string]any{
			item(1, "Doctor.Who.S02E06.The.Interstellar.Song.Contest.1080p.DSNP.WEB-DL.DDP5.1.H.264-GRP"),
			item(2, "Doctor.Who.S02E07.Wish.World.1080p.DSNP.WEB-DL.DDP5.1.H.264-GRP"),
			item(3, "Doctor.Who.1963.S02E06.The.Crusade.Part.1.1080p.WEB.h264-GRP"),
		}, []string{"Doctor.Who.1963.S02E06.The.Crusade.Part.1.1080p.WEB.h264-GRP"}, false},
		{doctorWho1963, 76107, []map[string]any{
			item(3, "Doctor.Who.1963.S02E06.The.Crusade.Part.1.1080p.WEB.h264-GRP"),
		}, []string{"Doctor.Who.1963.S02E06.The.Crusade.Part.1.1080p.WEB.h264-GRP"}, true},
		{brokenShow, 0, []map[string]any{torrentItem(4, "Broken.Show.S01E01.1080p.WEB.h264-GRP", 2)},
			[]string{"Broken.Show.S01E01.1080p.WEB.h264-GRP"}, false},
	} {
		items := tc.items
		p := newP12Prowlarr(t, func(ix int, _ map[string][]string) []map[string]any {
			if ix == 2 {
				return items
			}
			return nil
		})
		e := p12TVSync(t, p)
		e.tmdb = tmdb.NewClient("k")
		season := tc.details.Seasons[0].SeasonNumber
		streams, searched := e.getStreams(ctx, "", tc.tvdb, tc.details.ID, tc.details.Name, tc.details, usenetGate{}, season)
		var got []string
		for _, s := range streams {
			got = append(got, firstLine(s.Title))
		}
		slices.Sort(got)
		if !slices.Equal(got, tc.want) || searched[season].Strict != tc.strict {
			t.Errorf("%s: candidates %q strict %v, want %q strict %v", tc.details.Name, got, searched[season].Strict, tc.want, tc.strict)
		}
	}
}

// The episode titles a release and TMDB give match by their words, not their spelling.
func TestEpisodeTitleMatch(t *testing.T) {
	for _, tc := range []struct {
		rel, tm string
		want    float64
	}{
		{"The.Interstellar.Song.Contest", "The Interstellar Song Contest", 1},
		{"The.Interstellar.Song.Contest", "The Crusade (Part 1)", 0},
		{"The.Crusade.Part.One", "The Crusade (Part 1)", 1},
		{"The.Crusade.Part.II", "The Crusade (Part 2)", 1},
		{"Wish.Wrld", "Wish World", 0.5},
		{"The.Age.Of.Steel.REPACK", "The Age of Steel", 1},
		{"", "The Age of Steel", 0},
		{"The", "The", 0},
	} {
		got := episodeTitleMatch(episodeTitleWords(tc.rel), episodeTitleWords(tc.tm))
		if got != tc.want {
			t.Errorf("%q vs %q: %v, want %v", tc.rel, tc.tm, got, tc.want)
		}
	}
	for name, want := range map[string]string{
		".S02E06.The.Interstellar.Song.Contest.1080p.DSNP.WEB-DL": ".The.Interstellar.Song.Contest",
		".s22e05.1080p.BluRay":                                   "",
		" S02E06 SD XVID DVDRip - Day of Reckoning":              "",
		".S01E01-E02.The.Pilot-GRP":                              ".The.Pilot",
		".S05E23.The.Web.of.Fear.Part.One.1080p.BluRay.x264-GRP": ".The.Web.of.Fear.Part.One",
	} {
		if got := releaseEpisodeTitle(name); got != want {
			t.Errorf("%q: title %q, want %q", name, got, want)
		}
	}
}
