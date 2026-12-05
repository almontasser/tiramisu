package health

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"tiramisu/internal/catalog/mediaserver"
	"tiramisu/internal/library"
	"tiramisu/internal/metadb"
	"tiramisu/internal/syncer/engines"
)

// dubTV is the scoring TV engine with names that say a dub.
type dubTV struct {
	*scoringTV
	names map[string]bool
}

func (d *dubTV) NameDubbed(path, _ string) bool { return d.names[path] }

// dubMovies is fakeMovies with an index, names and no film below the upgrade bar.
type dubMovies struct {
	*fakeMovies
	films map[string][2]string
}

func (d *dubMovies) UpgradeBar() float64            { return 0 }
func (d *dubMovies) Films() map[string][2]string    { return d.films }
func (d *dubMovies) NameDubbed(string, string) bool { return false }
func (d *dubMovies) Score(string) (int, bool)       { return 1000, true }

// undubFixture is a job over healthy episodes whose Jellyfin tracks and series languages are
// given by add; asked records the stubs Jellyfin was asked for.
type undubFixture struct {
	*fixture
	tv     *dubTV
	audio  map[string]mediaserver.AudioInfo
	series map[string]string
	mu     sync.Mutex
	asked  []string
}

func newUndubFixture(t *testing.T) *undubFixture {
	f := &undubFixture{fixture: newFixture(t, nil), audio: map[string]mediaserver.AudioInfo{}, series: map[string]string{}}
	f.tv = &dubTV{scoringTV: &scoringTV{fakeTV: f.fixture.tv, rows: map[string]engines.RowScore{}}, names: map[string]bool{}}
	f.j.d.TV = f.tv
	f.fixture.tv.answer = func(req engines.SeasonRequest) engines.SeasonResult {
		res := engines.SeasonResult{Replaced: map[string]string{}, Planned: map[string]string{}, Offered: map[string]bool{}, Usenet: map[string]bool{}}
		if req.Undub {
			// The first entry has a non-dubbed release; the rest none.
			k := req.Entries[0].EpisodeKey
			if req.DryRun {
				res.Planned[k] = "torrent Good.1080p (score 1000)"
			} else {
				res.Replaced[k] = hashN(999)
			}
		}
		return res
	}
	f.j.SetAudio(func(_ context.Context, paths []string) (map[string]mediaserver.AudioInfo, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.asked = append(f.asked, paths...)
		out := map[string]mediaserver.AudioInfo{}
		for _, p := range paths {
			if info, ok := f.audio[p]; ok {
				out[p] = info
			}
		}
		return out, nil
	}, func(context.Context) (map[string]string, error) { return f.series, nil })
	return f
}

var undubN = 0

// add files one episode with Jellyfin's track tags ("" for no audio stream yet) and a stored
// score.
func (f *undubFixture) add(t *testing.T, show, lang string, season, ep int, score int, tags ...string) string {
	t.Helper()
	undubN++
	h := hashN(5000 + undubN)
	key := fmt.Sprintf("%s_s%02de%02d", strings.ToLower(show), season, ep)
	path := fmt.Sprintf("/lib/tv/%s/Season.%02d/%s_S%02dE%02d_%s.mkv", show, season, show, season, ep, h[:8])
	upsert(t, f.db, key, h, path, "single", score, "name")
	f.items["tv"] = append(f.items["tv"], library.Item{Path: path, Hash: h, FileIndex: 1})
	if lang != "" {
		f.series[show] = lang
	}
	if len(tags) > 0 {
		info := mediaserver.AudioInfo{}
		for _, tag := range tags {
			info.Tracks = append(info.Tracks, mediaserver.AudioTrack{Language: tag})
		}
		f.audio[path] = info
	}
	return path
}

func (f *undubFixture) requests(undub bool) []string {
	var out []string
	for _, r := range f.fixture.tv.seasons {
		if r.Undub == undub {
			if r.Replace {
				out = append(out, "replace!")
			}
			out = append(out, fmt.Sprintf("%s S%d:%d", strings.Split(r.Entries[0].EpisodeKey, "_")[0], r.Season, len(r.Entries)))
		}
	}
	return out
}

// The undub pass: Jellyfin's tags judge a stub (the names when every tag is unknown), a stub
// whose original language is unknown is left alone; seasons go most dubbed first and one per
// show a round, as undub requests; they count against the upgrade pass's seasons cap, ahead of
// it, and the upgrade pass skips them. Every attempt is stamped for a week, and a replacement
// remembers the dub. Jellyfin is asked once per stub; the table is pruned with the library.
func TestUndubEpisodes(t *testing.T) {
	f := newUndubFixture(t)
	f.cfg.UpgradeSeasonsPerRun = 5
	for ep := 1; ep <= 3; ep++ {
		f.add(t, "Doraemon", "ja", 1, ep, 1000, "hin", "tam")
	}
	f.add(t, "Doraemon", "ja", 2, 1, 1000, "hin")
	f.add(t, "Flash", "en", 1, 1, 0, "pol")
	f.add(t, "Flash", "en", 1, 2, 0, "und", "ita") // mixed: dubbed
	f.add(t, "Fine", "en", 1, 1, 0, "eng")         // below the upgrade bar
	f.add(t, "Pokemon", "ja", 1, 1, 1000, "eng")   // English for a Japanese original: fine
	untagged := f.add(t, "Untagged", "en", 1, 1, 1000, "und")
	f.tv.names[untagged] = true
	f.add(t, "Unprobed", "en", 1, 1, 1000) // no audio stream: its names decide (they say nothing)
	f.add(t, "NoOrig", "", 1, 1, 1000, "ita")
	if err := f.j.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(f.requests(true), ", "), "doraemon S1:3, flash S1:2, untagged S1:1, doraemon S2:1"; got != want {
		t.Fatalf("undub %s\nwant  %s", got, want)
	}
	if got := strings.Join(f.requests(false), ", "); got != "fine S1:1" {
		t.Errorf("upgrades %s; want the Fine season only (Flash was searched for its dubs)", got)
	}
	if !strings.Contains(f.out.String(), "language: dubbed 7 episodes in 4 seasons, 0 films; replaced 4; no non-dubbed release 3") {
		t.Errorf("summary:\n%s", f.out.String())
	}
	tries, _ := f.db.HealthTries()
	for _, k := range []string{"undub:Doraemon:S01", "undub:Flash:S01", "undub:Untagged:S01", "undub:Doraemon:S02"} {
		if tries[k].LastTry == 0 {
			t.Errorf("%s not stamped (%v)", k, tries)
		}
	}
	if r, _ := f.db.ReplacedFrom(); len(r["ep:doraemon_s01e01"]) != 1 {
		t.Errorf("the dub replaced is not remembered: %v", r)
	}
	if len(f.asked) != 11 {
		t.Errorf("asked Jellyfin for %d stubs", len(f.asked))
	}

	// The next run: every season was stamped, the answers are stored, and only the unprobed
	// stub (no audio stream, so nothing stored) is asked again. A release gone from the library
	// leaves the table.
	f.asked, f.fixture.tv.seasons = nil, nil
	f.items["tv"] = f.items["tv"][1:]
	f.c.add(day)
	f.j.Run(context.Background())
	if len(f.requests(true)) != 0 || len(f.asked) != 1 {
		t.Errorf("second run: searched %v, asked %v", f.requests(true), f.asked)
	}
	stored, _ := f.db.AudioTracks()
	if len(stored) != 9 {
		t.Errorf("stored %d answers, want 9 (the gone one pruned)", len(stored))
	}
	// A week on, the seasons are searched again.
	f.fixture.tv.seasons = nil
	f.c.add(7 * day)
	f.j.Run(context.Background())
	if len(f.requests(true)) == 0 {
		t.Error("the stamps never expire")
	}
}

// The undub pass spends the upgrade_episodes budget and the shared seasons cap; a dry run plans,
// stamps nothing and remembers nothing.
func TestUndubBudgetAndDryRun(t *testing.T) {
	f := newUndubFixture(t)
	f.cfg.UpgradeSeasonsPerRun = 1
	f.add(t, "Flash", "en", 1, 1, 1000, "pol")
	f.add(t, "Flash", "en", 2, 1, 1000, "pol")
	f.cfg.Caps.UpgradeEpisodes = 0
	f.j.Run(context.Background())
	if len(f.requests(true)) != 0 || !strings.Contains(f.out.String(), "upgrade budget left today 0") {
		t.Fatalf("searched %v with no upgrade budget:\n%s", f.requests(true), f.out.String())
	}
	f.cfg.Caps.UpgradeEpisodes = 2000
	f.cfg.DryRun = true
	f.j.Run(context.Background())
	if got := f.requests(true); len(got) != 1 {
		t.Fatalf("searched %v, want one season (the cap)", got)
	}
	if tries, _ := f.db.HealthTries(); len(tries) != 0 {
		t.Errorf("a dry run stamped %v", tries)
	}
	if r, _ := f.db.ReplacedFrom(); len(r) != 0 {
		t.Errorf("a dry run remembered %v", r)
	}
	if !strings.Contains(f.out.String(), "would replace the dub with torrent Good.1080p") ||
		!strings.Contains(f.out.String(), "replaced 1; no non-dubbed release 0 (dry run)") {
		t.Errorf("log:\n%s", f.out.String())
	}
}

// Left out of the undub pass: unhealthy releases, range stubs, shows in an episode group's
// order, rows the numbering rule locks.
func TestUndubLeavesOut(t *testing.T) {
	f := newUndubFixture(t)
	f.cfg.UpgradeSeasonsPerRun = 10
	f.add(t, "Dead", "en", 1, 1, 1000, "pol")
	f.db.AddScrapes(f.c.now.Add(-4*day), map[string]metadb.ScrapeCount{f.items["tv"][0].Hash: {}})
	f.db.AddScrapes(f.c.now, map[string]metadb.ScrapeCount{f.items["tv"][0].Hash: {}})
	f.add(t, "Locked", "en", 1, 1, 1000, "pol")
	f.fixture.tv.locked = map[string]string{"locked_s01e01": "its file is numbered S01E02"}
	f.add(t, "Group", "ja", 1, 1, 1000, "pol")
	engines.SetEpisodeGroups(func(context.Context) (map[string]bool, error) { return map[string]bool{"Group": true}, nil })
	t.Cleanup(func() { engines.SetEpisodeGroups(nil) })
	f.j.Run(context.Background())
	if got := f.requests(true); len(got) != 0 {
		t.Errorf("searched %v", got)
	}
	for _, why := range []string{"unhealthy:1", "numbering locked:1", "episode group order:1"} {
		if !strings.Contains(f.out.String(), why) {
			t.Errorf("%q not reported:\n%s", why, f.out.String())
		}
	}
}

// Films: a dubbed film is searched as an undub request (with the upgrade budget), stamped and
// remembered when replaced; one whose original language is unknown is not judged. A dead film's
// replacement may take a dub; a thin one's may not.
func TestUndubFilms(t *testing.T) {
	f := newUndubFixture(t)
	mv := &dubMovies{fakeMovies: &fakeMovies{res: engines.FilmResult{Replaced: true}}, films: map[string][2]string{
		"tt1": {"/lib/movies/A_2020_1080p_x.mkv", hashN(60)},
		"tt2": {"/lib/movies/B_2020_1080p_y.mkv", hashN(61)},
		"tt3": {"/lib/movies/C_2020_1080p_z.mkv", hashN(62)},
	}}
	f.j.d.Movies = mv
	for imdb, ph := range mv.films {
		f.items["movie"] = append(f.items["movie"], library.Item{Path: ph[0], Hash: ph[1], IMDB: imdb, FileIndex: 1})
	}
	f.audio["/lib/movies/A_2020_1080p_x.mkv"] = mediaserver.AudioInfo{OriginalLanguage: "en", Tracks: []mediaserver.AudioTrack{{Language: "ukr"}}}
	f.audio["/lib/movies/B_2020_1080p_y.mkv"] = mediaserver.AudioInfo{OriginalLanguage: "ko", Tracks: []mediaserver.AudioTrack{{Language: "kor"}}}
	f.audio["/lib/movies/C_2020_1080p_z.mkv"] = mediaserver.AudioInfo{Tracks: []mediaserver.AudioTrack{{Language: "ita"}}}
	f.j.Run(context.Background())
	if len(mv.reqs) != 1 || mv.reqs[0].IMDB != "tt1" || !mv.reqs[0].Undub || mv.reqs[0].Replace {
		t.Fatalf("requests %+v", mv.reqs)
	}
	if tries, _ := f.db.HealthTries(); tries["undub:film:tt1"].LastTry == 0 {
		t.Errorf("not stamped: %v", tries)
	}
	if r, _ := f.db.ReplacedFrom(); len(r["film:tt1"]) != 1 {
		t.Errorf("replaced from %v", r)
	}
	if !strings.Contains(f.out.String(), "language: dubbed 0 episodes in 0 seasons, 1 films; replaced 1; no non-dubbed release 0") {
		t.Errorf("summary:\n%s", f.out.String())
	}

	// Replacements: a dead film may take a dub, a thin one may not.
	g := newFixture(t, nil)
	fm := &fakeMovies{res: engines.FilmResult{Replaced: true}}
	g.j.d.Movies = fm
	g.items["movie"] = []library.Item{{Path: "/lib/movies/D_2020_1080p_d.mkv", Hash: hashN(70), IMDB: "tt7"},
		{Path: "/lib/movies/T_2020_1080p_t.mkv", Hash: hashN(71), IMDB: "tt8"}}
	g.db.AddScrapes(g.c.now.Add(-4*day), map[string]metadb.ScrapeCount{hashN(70): {}, hashN(71): {Seeders: 1}})
	g.db.AddScrapes(g.c.now, map[string]metadb.ScrapeCount{hashN(70): {}, hashN(71): {Seeders: 1}})
	g.j.Run(context.Background())
	allowed := map[string]bool{}
	for _, r := range fm.reqs {
		allowed[r.IMDB] = r.DubAllowed
	}
	if len(fm.reqs) != 2 || !allowed["tt7"] || allowed["tt8"] {
		t.Errorf("requests %+v", fm.reqs)
	}
}

// A season replacement allows a dub only over its dead rows.
func TestReplacementAllowsDubsOverDeadRowsOnly(t *testing.T) {
	f := newFixture(t, map[string][2]int{"Show": {1, 2}})
	thin := f.items["tv"][1].Hash
	f.db.AddScrapes(f.c.now.Add(-4*day), map[string]metadb.ScrapeCount{thin: {Seeders: 1}})
	counts := map[string]metadb.ScrapeCount{f.items["tv"][0].Hash: {}, thin: {Seeders: 1}}
	f.db.AddScrapes(f.c.Now(), counts)
	if err := f.j.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.tv.seasons) != 1 {
		t.Fatalf("requests %+v", f.tv.seasons)
	}
	da := f.tv.seasons[0].DubAllowed
	if !da["show_s01e01"] || da["show_s01e02"] || len(da) != 2 {
		t.Errorf("DubAllowed %v", da)
	}
}

// Jellyfin not answering leaves the stubs it was asked for unjudged: their names must not stand
// in for tags that may exist.
func TestUndubWaitsForJellyfin(t *testing.T) {
	f := newUndubFixture(t)
	f.cfg.UpgradeSeasonsPerRun = 5
	path := f.add(t, "Show", "en", 1, 1, 1000)
	f.tv.names[path] = true
	f.j.SetAudio(func(context.Context, []string) (map[string]mediaserver.AudioInfo, error) {
		return nil, fmt.Errorf("jellyfin: status 503")
	}, func(context.Context) (map[string]string, error) { return f.series, nil })
	f.j.Run(context.Background())
	if got := f.requests(true); len(got) != 0 {
		t.Errorf("searched %v", got)
	}
	if !strings.Contains(f.out.String(), "they are judged next run") || !strings.Contains(f.out.String(), "not judged:1") {
		t.Errorf("log:\n%s", f.out.String())
	}
}
