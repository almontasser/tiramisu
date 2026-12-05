package engines

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/config"
	"tiramisu/internal/metadb"
)

// The health job's first dry run (2026-12-04) planned releases of other titles: these are its
// real names. Each wrong pick is refused and each correct one kept, on the classify path every
// search runs (filmRef.owns, showRef.owns) and through the health job's dry run.

func TestFilmPicksOfTheFirstDryRun(t *testing.T) {
	m := p12MovieEngine()
	for _, tc := range []struct {
		title string
		year  int
		name  string
		want  string // "" kept, else the reason
	}{
		{"Cam", 2018, "[Sav1or] Ginga Eiyuu Densetsu: Die Neue These (Legend of the Galactic Heroes: The New Thesis) Seasons S1 + S2 + S3 + S4 [1080p BD AV1]", "wrong_title"},
		{"NAZA", 2026, "[Judas] Hanazakari no Kimitachi e (For You in Full Blossom) (Season 02) [1080p][HEVC x265 10bit]", "wrong_title"},
		{"All Wishes Come True", 2026, "[ToonsHub] All Wishes Come True (2026) 1080p BSITE WEB-DL AAC2.0 H.264", ""},
		{"Ali G: Who Iz I", 2026, "Ali.G.Who.Iz.I.2026.1080p.AMZN.WEB-DL.DDP5.1.H.264-FLUX", ""},
		{"MaXXXine", 2024, "MaXXXine.2024.1080p.AMZN.WEBRip.DDP5.1.x265.10bit-GalaxyRG265", ""},
		{"Spider-Man: Across the Spider-Verse", 2023, "Spider-Man.Across.The.Spider-Verse.2023.1080p.BluRay.x264-ROEN", ""},
		{"Hope", 2026, "Hopeu.2026.1080p.AMZN.WEB-DL.DDP5.1.H.264-GRP", "wrong_title"},
		{"The Child", 2026, "Il.bambino.1080p.NF.WEB-DL.MULTi.DDP5.1.H.264-GRP", "wrong_title"},
		// The film Cam is no CAM; a CAM of it still is.
		{"Cam", 2018, "Cam.2018.1080p.NF.WEB-DL.DDP5.1.x264-NTG", ""},
		{"Cam", 2018, "Cam.2018.1080p.HDCAM.x264-GRP", "garbage"},
	} {
		ref := &filmRef{year: tc.year, titles: []string{tc.title}}
		c, why := m.classifyFilmStream(torrentStream(tc.name, "1080p", 200, 6), ref)
		if (c == nil) != (tc.want != "") || why != tc.want {
			t.Errorf("%s for %s: kept=%v %q, want %q", tc.name, tc.title, c != nil, why, tc.want)
		}
	}
	// Hope and The Child pass with the title TMDB lists among their alternative or translated
	// titles.
	for name, titles := range map[string][]string{
		"Hopeu.2026.1080p.AMZN.WEB-DL.DDP5.1.H.264-GRP":     {"Hope", "Hopeu"},
		"Il.bambino.1080p.NF.WEB-DL.MULTi.DDP5.1.H.264-GRP": {"The Child", "Il bambino"},
	} {
		if c, why := m.classifyFilmStream(torrentStream(name, "1080p", 200, 6), &filmRef{year: 2026, titles: titles}); c == nil {
			t.Errorf("%s refused with its TMDB title: %s", name, why)
		}
	}
}

// Gap G9 on the stored name: the film Cam (2018) is a 1080p release, not a CAM; a telesync
// incumbent still scores 0.
func TestCamIncumbentIsScoredAsItsResolution(t *testing.T) {
	m := p12MovieEngine()
	names := map[string]string{"cam": "Cam.2018.1080p.NF.WEB-DL.DDP5.1.x264-NTG", "ts": "Film.2025.1080p.HDTS.x264-GRP"}
	m.releaseFiles = func(h string) (string, []FileStat, bool) { n, ok := names[h]; return n, nil, ok }
	if got := m.incumbentScore(movieFile{path: "/m/Cam_2018_1080p_aaaaaaaa.mkv", hash: "cam"}); got != m.weights.Res1080p+m.weights.Audio51 {
		t.Errorf("Cam (2018) scored %d, want %d", got, m.weights.Res1080p+m.weights.Audio51)
	}
	if got := m.incumbentScore(movieFile{path: "/m/Film_2025_1080p_aaaaaaaa.mkv", hash: "ts"}); got != 0 {
		t.Errorf("a telesync incumbent scored %d, want 0", got)
	}
}

func TestShowPicksOfTheFirstDryRun(t *testing.T) {
	for _, tc := range []struct {
		titles []string
		name   string
		want   bool
	}{
		{[]string{"Mind Field"}, "[EMBER] Black Clover (2017-2021) (Season 1+2+3+4) [BDRip] [1080p Dual Audio HEVC 10 bits DD] (Batch)", false},
		{[]string{"Mind Field"}, "[Sav1or] Full Metal Panic! Seasons S1 + S2 + S3 + S4 + OVA v2 [BD][720p+1080p][AV1][OPUS][Multi Dual Audio]", false},
		{[]string{"Mind Field"}, "Mind.Field.S01E01.1080p.WEBRip.x264.1-iNSPiRiT-Obfuscated", true},
		{[]string{"Mind Field"}, "Mind Field Season 1 S01 1080p RED WEBRip x264-VLAESER [RiCK]", true},
		{[]string{"The West Wing"}, "The.West.Wing.S01E02.1080p.BluRay.Remux.AVC.DTS-HD.MA.5.1-BTN", true},
		{[]string{"Supergirl"}, "Supergirl.S04.1080p.BluRay.x264-ROVERS [S04 Four Complete]", true},
		{[]string{"NAZA"}, "[Judas] Hanazakari no Kimitachi e (For You in Full Blossom) (Season 02) [1080p]", false},
		{[]string{"ONE PIECE"}, "ONE.PIECE.S23E1157.1080p.WEB.h264-GRP", true},
		{[]string{"The Four Seasons"}, "The.Four.Seasons.S01E01.1080p.WEB.h264-GRP", true},
		{[]string{"Law & Order"}, "Law.and.Order.S01E01.1080p.WEB.h264-GRP", true},
		{[]string{"1923"}, "1923.S01E01.1080p.WEB.h264-GRP", true},
		{[]string{"Frieren: Beyond Journey's End", "Sousou no Frieren"}, "[SubsPlease] Sousou no Frieren - 01 (1080p) [ABCD1234].mkv", true},
	} {
		s := torrentStream(tc.name, "1080p", 200, 2)
		if got, by := (showRef{titles: tc.titles}).owns(s); got != tc.want {
			t.Errorf("%s for %v (by %s): %v, want %v", tc.name, tc.titles, by, got, tc.want)
		}
	}
	// A CAM is read after the show's name.
	tv := p12TVEngine()
	if c := tv.classifyStream(torrentStream("Cam.Girls.S01E01.1080p.WEB.h264-GRP", "1080p", 200, 2)); c == nil {
		t.Error("a show named Cam was taken for a CAM")
	}
}

// Dark Matter (2024) S02 was planned the pack of Dark Matter (2015), its namesake: a name with
// the show's title and another year is another show's (Sonarr's FindSeries), unless the year is
// part of one of its titles; a year after the episode marker is not the name's.
func TestShowYearOfTheFirstDryRun(t *testing.T) {
	for _, tc := range []struct {
		titles    []string
		year      int
		name      string
		want      bool
		wrongYear bool
	}{
		{[]string{"Dark Matter"}, 2024, "Dark Matter (2015) S02 S02 (1080p BluRay x265 HEVC 10bit AAC 5.1 Silence)", false, true},
		{[]string{"Dark Matter"}, 2024, "Dark.Matter.2015.S02E10.1080p.BluRay.x264-ROVERS", false, true},
		{[]string{"Dark Matter"}, 2024, "Dark.Matter.2024.S02.Complete.1080p.ATVP.WEB-DL.DDP5.1.H.264-GRP", true, false},
		{[]string{"Dark Matter"}, 2024, "Dark.Matter.S02.1080p.BluRay.x264-ROVERS", true, false},
		{[]string{"Dark Matter"}, 2015, "Dark Matter (2015) S02 S02 (1080p BluRay x265 HEVC 10bit AAC 5.1 Silence)", true, false},
		{[]string{"1923"}, 2022, "1923.S01E01.1080p.WEB.h264-GRP", true, false},
		{[]string{"1923"}, 2022, "1923.2022.S01E01.1080p.WEB.h264-GRP", false, false}, // as before: Sonarr's first-four-digits title is not ported
		{[]string{"Class of '07"}, 2023, "Class.of.07.S01E01.1080p.AMZN.WEB-DL.DDP5.1.H.264-GRP", true, false},
		{[]string{"Space: 1999"}, 1975, "Space.1999.S01E01.1080p.BluRay.x264-GRP", true, false},
		{[]string{"Space: 1999"}, 1975, "Space.1999.1975.S01E01.1080p.BluRay.x264-GRP", true, false},
		{[]string{"Chicago P.D."}, 2014, "Chicago.P.D.S08E12.2020.1080p.WEB.h264-GRP", true, false},
		{[]string{"WWE NXT"}, 2010, "WWE.NXT.2026.11.17.1080p.WEB.h264-HEEL", true, false},
		{[]string{"Shetland"}, 2013, "Shetland.(2013).S04E02.1080p.AMZN.Webrip.mkv", true, false},
		// The show's year unknown: years aside, as before.
		{[]string{"Dark Matter"}, 0, "Dark Matter (2015) S02 S02 (1080p BluRay x265 HEVC 10bit AAC 5.1 Silence)", true, false},
		{[]string{"Dark Matter"}, 0, "Dark.Matter.2024.S02.Complete.1080p.ATVP.WEB-DL.DDP5.1.H.264-GRP", true, false},
	} {
		ref := showRef{year: tc.year, titles: tc.titles, wrongYear: new(atomic.Bool)}
		if got, by := ref.owns(torrentStream(tc.name, "1080p", 200, 2)); got != tc.want || ref.wrongYear.Load() != tc.wrongYear {
			t.Errorf("%s for %v (%d, by %s): %v wrongYear %v, want %v %v", tc.name, tc.titles, tc.year, by, got, ref.wrongYear.Load(), tc.want, tc.wrongYear)
		}
	}
	// The feed's ref records nothing.
	if ok, _ := (showRef{year: 2024, titles: []string{"Dark Matter"}}).owns(torrentStream("Dark.Matter.2015.S02E10.1080p.BluRay.x264-ROVERS", "1080p", 200, 2)); ok {
		t.Error("the feed took Dark Matter (2015) for Dark Matter (2024)")
	}
}

// A refusal for the year alone may be of the show's own release (TMDB's first-air year is not
// TVDB's), so like a film's (TestDeadFilmKeptWhenOnlyTheYearDiffers) it leaves the season not
// Strict: the health job does not drop a dead episode to a gap on it. Show first aired in 2020.
func TestShowSeasonNotStrictWhenOnlyTheYearDiffers(t *testing.T) {
	for _, tc := range []struct {
		names  []string
		strict bool
	}{
		{[]string{"Show.S01E02.1080p.WEB.h264-GRP"}, true},
		{[]string{"Show.S01E02.1080p.WEB.h264-GRP", "Another.Show.2011.S01E01.1080p.WEB.h264-GRP"}, true},
		{[]string{"Show.S01E02.1080p.WEB.h264-GRP", "Show.2011.S01E01.1080p.WEB.h264-GRP"}, false},
	} {
		var items []map[string]any
		for i, n := range tc.names {
			items = append(items, torrentItem(10+i, n, 2))
		}
		ht, _, key, old, _ := healthTVFixture(t, nil)
		ht.e.prowlarr = newProwlarrClient(newP12Prowlarr(t, func(ix int, _ map[string][]string) []map[string]any {
			if ix == 2 {
				return items
			}
			return nil
		}).cfg())
		res, err := ht.Season(context.Background(), SeasonRequest{Season: 1, Replace: true, DryRun: true,
			Entries: []metadb.EpisodeEntry{{EpisodeKey: key, FilePath: old, Hash: usenetID("inc"), ShowIMDB: "tt1"}}})
		if err != nil {
			t.Fatal(err)
		}
		if res.Strict != tc.strict || !res.RawSeen || res.Offered[key] {
			t.Errorf("%v: strict %v raw %v offered %v, want strict %v", tc.names, res.Strict, res.RawSeen, res.Offered[key], tc.strict)
		}
	}
}

// torrentItem is a Prowlarr torrent result from the fake's second indexer.
func torrentItem(n int, title string, gb float64) map[string]any {
	return map[string]any{"guid": fmt.Sprintf("t%d", n), "title": title, "size": int64(gb * (1 << 30)), "protocol": "torrent",
		"indexerId": 2, "indexer": "Torrents", "seeders": 200, "infoHash": fmt.Sprintf("%040x", n+1)}
}

// The health job's dry run over these candidates: a dead film is offered only its own
// releases, and a dead episode only its show's.
func TestHealthDryRunRefusesOtherTitles(t *testing.T) {
	wrong := []map[string]any{
		torrentItem(1, "[Sav1or] Ginga Eiyuu Densetsu: Die Neue These (Legend of the Galactic Heroes: The New Thesis) Seasons S1 + S2 + S3 + S4 [1080p BD AV1]", 8),
		torrentItem(2, "[Judas] Hanazakari no Kimitachi e (For You in Full Blossom) (Season 02) [1080p][HEVC x265 10bit]", 8),
	}
	right := torrentItem(3, "Cam.2018.1080p.NF.WEB-DL.DDP5.1.x264-NTG", 6)
	items := wrong
	p := newP12Prowlarr(t, func(ix int, _ map[string][]string) []map[string]any {
		if ix == 2 {
			return items
		}
		return nil
	})
	dir := t.TempDir()
	stub := filepath.Join(dir, "Cam_2018_1080p_abcdef12.mkv")
	os.WriteFile(stub, []byte(`{"url":"http://stub/stream?link=abcdef1200000000000000000000000000000000&index=1&play","imdb":"tt1"}`), 0o644)
	e := p12MovieSync(t, p, &scriptedUsenet{names: map[string]string{}, errs: map[string]error{}}, dir)
	h := &HealthMovies{e: e}
	h.index, h.disk = e.buildExistingMovieIndex()
	res, err := h.Film(context.Background(), FilmRequest{IMDB: "tt1", Replace: true, DryRun: true})
	if err != nil || res.Planned != "" {
		t.Fatalf("the film Cam was planned %q (%v)", res.Planned, err)
	}
	items = append(wrong, right)
	res, err = h.Film(context.Background(), FilmRequest{IMDB: "tt1", Replace: true, DryRun: true})
	if err != nil || !strings.Contains(res.Planned, "Cam.2018.1080p.NF.WEB-DL") {
		t.Fatalf("planned %q (%v), want the film's own release", res.Planned, err)
	}

	packs := []map[string]any{
		torrentItem(4, "[EMBER] Black Clover (2017-2021) (Season 1+2+3+4) [BDRip] [1080p Dual Audio HEVC 10 bits DD] (Batch)", 40),
		torrentItem(5, "[Sav1or] Full Metal Panic! Seasons S1 + S2 + S3 + S4 + OVA v2 [BD][720p+1080p][AV1][OPUS][Multi Dual Audio]", 40),
	}
	ht, _, key, old, _ := healthTVFixture(t, nil)
	tp := newP12Prowlarr(t, func(ix int, _ map[string][]string) []map[string]any {
		if ix == 2 {
			return packs
		}
		return nil
	})
	ht.e.prowlarr = newProwlarrClient(tp.cfg())
	req := SeasonRequest{Season: 1, Replace: true, DryRun: true,
		Entries: []metadb.EpisodeEntry{{EpisodeKey: key, FilePath: old, Hash: usenetID("inc"), ShowIMDB: "tt1"}}}
	sr, err := ht.Season(context.Background(), req)
	if err != nil || sr.Offered[key] || len(sr.Planned) != 0 {
		t.Fatalf("another show's pack was offered: offered %v planned %v (%v)", sr.Offered, sr.Planned, err)
	}
	packs = append(packs, torrentItem(6, "Show.S01E01.1080p.WEB.h264-GRP", 2))
	sr, err = ht.Season(context.Background(), req)
	if err != nil || !strings.Contains(sr.Planned[key], "Show.S01E01.1080p.WEB.h264-GRP") {
		t.Fatalf("the show's own episode was not planned: %v (%v)", sr.Planned, err)
	}
}

// Gap G9 on the TV backfill: a CAM episode is stored at 0, a show called Cam is not a CAM.
func TestStoredEpisodeNameReadsCamAfterTheShow(t *testing.T) {
	e := p12TVEngine()
	if got := e.storedNameScore("Show.S01E01.1080p.HDCAM.x264-GRP"); got != 0 {
		t.Errorf("a CAM episode scored %d", got)
	}
	if got := e.storedNameScore("Cam.Girls.S01E01.1080p.WEB.h264-GRP"); got != e.weights.Res1080p {
		t.Errorf("Cam Girls scored %d, want %d", got, e.weights.Res1080p)
	}
}

// A film's titles are TMDB's: its title, original title, alternative and translated titles,
// found by its IMDb id; "Il bambino" is The Child's Italian title.
func TestFilmRefTakesTMDBTitles(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/find/tt9":
			fmt.Fprint(w, `{"movie_results":[{"id":5}]}`)
		case "/find/tt8":
			http.Error(w, "refused", http.StatusForbidden)
		case "/movie/5":
			fmt.Fprint(w, `{"title":"The Child","original_title":"The Child","alternative_titles":{"titles":[{"title":"Child"}]},
				"translations":{"translations":[{"data":{"title":"Il bambino"}},{"data":{"title":""}}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	old := tmdb.SetBaseURLForTest(srv.URL)
	defer tmdb.SetBaseURLForTest(old)
	filmTitleCache.Delete("tt9")
	m := p12MovieEngine()
	m.tmdb = tmdb.NewClient("k")
	ref := m.filmRef(context.Background(), "tt9", "The Child", 2026, 0)
	if ref.tmdb != 5 || ref.imdb != 9 {
		t.Errorf("ids %d %d", ref.tmdb, ref.imdb)
	}
	if c, why := m.classifyFilmStream(torrentStream("Il.bambino.1080p.NF.WEB-DL.MULTi.DDP5.1.H.264-GRP", "1080p", 200, 6), ref); c == nil {
		t.Errorf("Il bambino refused: %s (titles %v)", why, ref.titles)
	}
	if ref.inconclusive() {
		t.Error("a search with TMDB's titles is inconclusive")
	}
	// TMDB not answering leaves the title alone, and the search unable to condemn the film.
	filmTitleCache.Delete("tt8")
	if ref := m.filmRef(context.Background(), "tt8", "The Child", 2026, 0); !ref.inconclusive() {
		t.Error("a search without TMDB's titles is conclusive")
	}
}

// The West Wing replacements were 1080p BluRay remuxes scored 1000: the TV profile had no remux
// weight. With quality_scoring.tv.remux at -1000 (the default, and the movies apply body) a
// remux ranks below a WEB-DL of the same episode, and a profile without the key scores it 0.
func TestTVRemuxIsScoredDown(t *testing.T) {
	e := p12TVEngine()
	e.weights = recommendedTV()
	e.weights.Remux = config.DefaultTVWeights().Remux
	remux := usenetStream("The.West.Wing.S01E02.1080p.BluRay.Remux.AVC.DTS-HD.MA.5.1-BTN", 30, false)
	web := usenetStream("The.West.Wing.S01E02.1080p.WEB-DL.DD5.1.H.264-GRP", 2, false)
	r, w := e.classifyStream(remux), e.classifyStream(web)
	if r == nil || w == nil {
		t.Fatalf("classified %v %v", r, w)
	}
	if r.QualityScore != 0 || w.QualityScore != 1000 || r.Priority >= w.Priority {
		t.Errorf("remux %d (priority %d), web %d (priority %d)", r.QualityScore, r.Priority, w.QualityScore, w.Priority)
	}
	if e.weights.Remux != -1000 {
		t.Errorf("default tv remux %d", e.weights.Remux)
	}
}

// A name refusal that may have refused the film's own release never condemns it: a dead film
// whose only torrents carry its title with another year (Radarr's SecondaryYear is not ported)
// keeps its stub, while one whose only torrents are another film's is dropped as before.
func TestDeadFilmKeptWhenOnlyTheYearDiffers(t *testing.T) {
	for _, tc := range []struct {
		name string
		kept bool
	}{
		{"Film.2021.1080p.BluRay.x264-GRP", true},
		{"Another.Film.2020.1080p.BluRay.x264-GRP", false},
	} {
		p := newP12Prowlarr(t, func(ix int, _ map[string][]string) []map[string]any {
			if ix == 2 {
				return []map[string]any{torrentItem(1, tc.name, 6)}
			}
			return nil
		})
		dir := t.TempDir()
		stub := filepath.Join(dir, "Film_2020_1080p_abcdef12.mkv")
		os.WriteFile(stub, []byte(`{}`), 0o644)
		e := p12MovieSync(t, p, &scriptedUsenet{names: map[string]string{}, errs: map[string]error{}}, dir)
		e.usenetRun = false
		e.deadTitles["tt1"] = true
		e.evaluateTitle(context.Background(), "tt1", "Film", "2020", 2020, movieFile{path: stub, hash: "abcdef12"}, map[string]bool{})
		if _, err := os.Stat(stub); (err == nil) != tc.kept {
			t.Errorf("%s: stub kept=%v, want %v", tc.name, err == nil, tc.kept)
		}
	}
}
