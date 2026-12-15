package health

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"tiramisu/internal/library"
	"tiramisu/internal/metadb"
	"tiramisu/internal/syncer/engines"
)

// fakeTV records the seasons the job asks for and answers from a script.
type fakeTV struct {
	mu      sync.Mutex
	seasons []engines.SeasonRequest
	answer  func(req engines.SeasonRequest) engines.SeasonResult
	locked  map[string]string
	dropped []string
	holes   int
	budget  *Budget // reserves as the engine does for each replacement
}

func (f *fakeTV) Begin(context.Context) (func(), error) { return func() {}, nil }
func (f *fakeTV) Season(_ context.Context, req engines.SeasonRequest) (engines.SeasonResult, error) {
	f.mu.Lock()
	f.seasons = append(f.seasons, req)
	f.mu.Unlock()
	res := engines.SeasonResult{Show: "Show", Replaced: map[string]string{}, Planned: map[string]string{}, Offered: map[string]bool{}, Usenet: map[string]bool{}}
	if f.answer != nil {
		res = f.answer(req)
	}
	if f.budget != nil && !req.DryRun {
		for range res.Replaced {
			f.budget.Reserve(metadb.BudgetEpisodes)
		}
	}
	return res, nil
}
func (f *fakeTV) RowLocked(key string) string    { return f.locked[key] }
func (f *fakeTV) NoteRefile(string, int, string) {}
func (f *fakeTV) Drop(_ context.Context, key string) error {
	f.dropped = append(f.dropped, key)
	return nil
}
func (f *fakeTV) FillHoles(context.Context, []metadb.EpisodeEntry, []int, []string, bool) (int, bool, error) {
	f.holes++
	return 0, false, nil
}

// fixture is a job over a state DB with episodes filed from dead releases: for each show, its
// seasons and episodes per season, one release per episode.
type fixture struct {
	j     *Job
	db    *metadb.DB
	c     *clock
	tv    *fakeTV
	out   *bytes.Buffer
	cfg   Config
	items map[string][]library.Item
}

func newFixture(t *testing.T, shows map[string][2]int) *fixture {
	t.Helper()
	db := testDB(t)
	f := &fixture{db: db, c: &clock{now: time.Date(2026, 12, 5, 9, 0, 0, 0, time.Local)}, tv: &fakeTV{},
		out: &bytes.Buffer{}, items: map[string][]library.Item{},
		cfg: Config{DryRun: false, Caps: metadb.BudgetCaps{Episodes: 2000, Films: 200, UpgradeEpisodes: 2000, UpgradeFilms: 200}}}
	n := 0
	for show, size := range shows {
		for s := 1; s <= size[0]; s++ {
			for e := 1; e <= size[1]; e++ {
				n++
				h := hashN(n)
				path := fmt.Sprintf("/lib/tv/%s/Season.%02d/%s_S%02dE%02d_%s.mkv", show, s, show, s, e, h[:8])
				key := fmt.Sprintf("%s_s%02de%02d", strings.ToLower(show), s, e)
				db.UpsertEpisode(key, metadb.EpisodeEntry{EpisodeKey: key, Hash: h, FilePath: path, Source: "api"})
				f.items["tv"] = append(f.items["tv"], library.Item{Path: path, Hash: h})
				// Dead: no seeders now nor four days ago.
				db.AddScrapes(f.c.now.Add(-4*day), map[string]metadb.ScrapeCount{h: {}})
			}
		}
	}
	f.j = New(Deps{DB: db, Config: func() Config { return f.cfg },
		Library:  func(kind string) ([]library.Item, error) { return f.items[kind], nil },
		Trackers: []Tracker{}, Now: f.c.Now, Out: f.out, TV: f.tv})
	f.tv.budget = f.j.Budget()
	return f
}

// run is one job run with every tracker answering 0 seeders (no tracker at all: the stored
// scrapes decide, so add one at now).
func (f *fixture) run(t *testing.T) {
	t.Helper()
	counts := map[string]metadb.ScrapeCount{}
	for _, it := range f.items["tv"] {
		counts[it.Hash] = metadb.ScrapeCount{}
	}
	f.db.AddScrapes(f.c.Now(), counts)
	if err := f.j.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) seasonOrder() []string {
	var out []string
	for _, r := range f.tv.seasons {
		out = append(out, fmt.Sprintf("%s S%d", strings.Split(r.Entries[0].EpisodeKey, "_")[0], r.Season))
	}
	return out
}

// A Naruto-sized backlog takes one season per round: the other shows are searched between
// its seasons, the biggest show first (a tie by name). Every season is a replacement (Replace), with the
// unusable releases excluded.
func TestRotationAcrossShows(t *testing.T) {
	f := newFixture(t, map[string][2]int{"Naruto": {4, 5}, "Alpha": {1, 2}, "Beta": {2, 1}})
	f.run(t)
	got := strings.Join(f.seasonOrder(), ", ")
	want := "naruto S1, alpha S1, beta S1, naruto S2, beta S2, naruto S3, naruto S4"
	if got != want {
		t.Fatalf("order %s\nwant  %s", got, want)
	}
	for _, r := range f.tv.seasons {
		if !r.Replace || len(r.Exclude) < len(r.Entries) {
			t.Errorf("request %+v", r)
		}
	}
}

// The day's episode cap counts episodes: a season past what is left is cut to fit, and the rest
// waits for the next day.
func TestEpisodeCap(t *testing.T) {
	f := newFixture(t, map[string][2]int{"Show": {3, 4}})
	f.cfg.Caps.Episodes = 6
	f.tv.answer = func(req engines.SeasonRequest) engines.SeasonResult {
		res := engines.SeasonResult{Replaced: map[string]string{}, Offered: map[string]bool{}}
		for _, en := range req.Entries {
			res.Replaced[en.EpisodeKey] = "new" + en.Hash[3:]
		}
		return res
	}
	f.run(t)
	n := 0
	for _, r := range f.tv.seasons {
		n += len(r.Entries)
	}
	if n != 6 || len(f.tv.seasons) != 2 {
		t.Fatalf("searched %d episodes in %d seasons, want 6 in 2", n, len(f.tv.seasons))
	}
	if used, _ := f.db.ChangesUsed(dayOf(f.c.Now())); used[metadb.BudgetEpisodes] != 6 {
		t.Errorf("used %v", used)
	}
	if !strings.Contains(f.out.String(), "refile: episodes 6 replaced (0 from Usenet) of 6 tried; films 0 replaced of 0 tried") {
		t.Errorf("summary missing:\n%s", f.out.String())
	}
	// The defaults are the settled caps.
	if c := (metadb.BudgetCaps{Episodes: 2000, Films: 200}); c.Cap(metadb.BudgetEpisodes) != 2000 || c.Cap(metadb.BudgetFilms) != 200 {
		t.Error("caps")
	}
}

// A dry run asks for plans and writes no stamp, ownership, memory or budget; its summary says so.
func TestDryRunWritesNothing(t *testing.T) {
	f := newFixture(t, map[string][2]int{"Show": {1, 2}})
	f.cfg.DryRun = true
	f.tv.answer = func(req engines.SeasonRequest) engines.SeasonResult {
		res := engines.SeasonResult{Planned: map[string]string{}, Offered: map[string]bool{}, Usenet: map[string]bool{},
			Strict: true, Complete: true, RawSeen: true}
		res.Planned[req.Entries[0].EpisodeKey] = "usenet Show.S01E01.1080p (score 1000)"
		res.Usenet[req.Entries[0].EpisodeKey] = true
		return res
	}
	f.run(t)
	if len(f.tv.seasons) != 1 || !f.tv.seasons[0].DryRun {
		t.Fatalf("requests %+v", f.tv.seasons)
	}
	tries, _ := f.db.HealthTries()
	replaced, _ := f.db.ReplacedFrom()
	used, _ := f.db.ChangesUsed(dayOf(f.c.Now()))
	if len(tries) != 0 || len(replaced) != 0 || len(used) != 0 || f.db.OwnedOn(dayOf(f.c.Now()), hashN(1)) {
		t.Errorf("a dry run wrote: tries %v, replaced %v, budget %v", tries, replaced, used)
	}
	lr, _ := f.j.Last()
	if !lr.DryRun || len(lr.Summary) != 3 || lr.Summary[1] != "refile: episodes 1 replaced (1 from Usenet) of 2 tried; films 0 replaced of 0 tried (dry run)" {
		t.Errorf("last run %+v", lr)
	}
	if len(f.tv.dropped) != 0 {
		t.Errorf("dropped %v", f.tv.dropped)
	}
}

// A dead episode with no replacement is dropped only after two Strict searches that found
// nothing, at least a day apart; an inconclusive search counts for nothing, a locked row is
// never dropped, and a thin one never either.
func TestDropAfterTwoStrictEmptyRuns(t *testing.T) {
	f := newFixture(t, map[string][2]int{"Show": {1, 2}})
	strict := false
	f.tv.locked = map[string]string{"show_s01e02": "its file carries no episode number"}
	f.tv.answer = func(req engines.SeasonRequest) engines.SeasonResult {
		return engines.SeasonResult{Offered: map[string]bool{}, Strict: strict, Complete: true, RawSeen: true}
	}
	f.run(t) // not strict: counts for nothing
	f.c.add(8 * day)
	strict = true
	f.run(t) // the first empty strict search
	if len(f.tv.dropped) != 0 {
		t.Fatalf("dropped after one empty search: %v", f.tv.dropped)
	}
	f.c.add(8 * day) // a week passes before the row is searched again
	f.run(t)
	if strings.Join(f.tv.dropped, ",") != "show_s01e01" {
		t.Fatalf("dropped %v, want the unlocked dead row only", f.tv.dropped)
	}
	if used, _ := f.db.ChangesUsed(dayOf(f.c.Now())); used[metadb.BudgetEpisodes] != 1 {
		t.Errorf("the drop did not reserve: %v", used)
	}
	// Ownership: the run took its releases for the day.
	if !f.db.OwnedOn(dayOf(f.c.Now()), hashN(2)) {
		t.Error("the run did not take its unhealthy releases")
	}
}

// A season searched without a replacement waits a week; range stubs and bad hashes are left out.
func TestRetryAfterAWeekAndKeepOut(t *testing.T) {
	f := newFixture(t, map[string][2]int{"Show": {1, 3}})
	f.items["tv"][1].Path = strings.Replace(f.items["tv"][1].Path, "_S01E02_", "_S01E02-E03_", 1)
	f.db.UpsertEpisode("show_s01e02", metadb.EpisodeEntry{EpisodeKey: "show_s01e02", Hash: hashN(2), FilePath: f.items["tv"][1].Path, Source: "api"})
	f.cfg.BadHashesFile = t.TempDir() + "/bad.txt"
	writeFile(t, f.cfg.BadHashesFile, strings.ToUpper(hashN(3))+"\n")
	f.run(t)
	if len(f.tv.seasons) != 1 || len(f.tv.seasons[0].Entries) != 1 || f.tv.seasons[0].Entries[0].EpisodeKey != "show_s01e01" {
		t.Fatalf("requests %+v", f.tv.seasons)
	}
	excluded := map[string]bool{}
	for _, h := range f.tv.seasons[0].Exclude {
		excluded[h] = true
	}
	if !excluded[hashN(3)] {
		t.Error("a bad hash may be filed")
	}
	f.c.add(3 * day)
	f.run(t)
	if len(f.tv.seasons) != 1 {
		t.Fatalf("searched again within the week: %d", len(f.tv.seasons))
	}
	f.c.add(5 * day)
	f.run(t)
	if len(f.tv.seasons) != 2 {
		t.Fatalf("not searched again after a week: %d", len(f.tv.seasons))
	}
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeMovies answers every film with res.
type fakeMovies struct {
	reqs    []engines.FilmRequest
	res     engines.FilmResult
	dropped []string
}

func (f *fakeMovies) Begin(context.Context) (func(), error) { return func() {}, nil }
func (f *fakeMovies) Film(_ context.Context, req engines.FilmRequest) (engines.FilmResult, error) {
	f.reqs = append(f.reqs, req)
	return f.res, nil
}
func (f *fakeMovies) Drop(_ context.Context, imdb string) error {
	f.dropped = append(f.dropped, imdb)
	return nil
}
func (f *fakeMovies) Score(string) (int, bool) { return 0, false }

// Films: a dead one is replaced with the margin off (Replace), its old release remembered; with
// nothing found it is dropped after two Strict empty searches a day apart, within the cap.
func TestFilms(t *testing.T) {
	f := newFixture(t, nil)
	mv := &fakeMovies{res: engines.FilmResult{Replaced: true}}
	f.j.d.Movies = mv
	f.items["movie"] = []library.Item{{Path: "/lib/movies/A_2020_1080p_x.mkv", Hash: hashN(50), IMDB: "tt1"},
		{Path: "/lib/movies/B_2020_1080p_y.mkv", Hash: hashN(51), IMDB: "tt2"}, {Path: "/lib/movies/C_2020_1080p_z.mkv", Hash: hashN(52)}}
	for _, it := range f.items["movie"] {
		f.db.AddScrapes(f.c.now.Add(-4*day), map[string]metadb.ScrapeCount{it.Hash: {}})
		f.db.AddScrapes(f.c.now, map[string]metadb.ScrapeCount{it.Hash: {}})
	}
	f.cfg.Caps.Films = 1
	if err := f.j.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(mv.reqs) != 1 || !mv.reqs[0].Replace || mv.reqs[0].IMDB != "tt1" {
		t.Fatalf("requests %+v", mv.reqs)
	}
	if r, _ := f.db.ReplacedFrom(); len(r["film:tt1"]) != 1 || r["film:tt1"][0] != hashN(50) {
		t.Errorf("replaced from %v", r)
	}
	mv.res = engines.FilmResult{Strict: true}
	f.cfg.Caps.Films = 10
	f.c.add(day)
	f.j.Run(context.Background())
	f.c.add(8 * day)
	for _, it := range f.items["movie"] {
		f.db.AddScrapes(f.c.now, map[string]metadb.ScrapeCount{it.Hash: {}})
	}
	f.j.Run(context.Background())
	if strings.Join(mv.dropped, ",") != "tt1,tt2" {
		t.Errorf("dropped %v", mv.dropped)
	}
	if !strings.Contains(f.out.String(), "no IMDb id") {
		t.Error("the film without an IMDb id is not reported")
	}
}

// Holes of shows off the air: up to 5 shows a run, each again only after 6 hours (upstream's gap
// pacing).
func TestHolesPacing(t *testing.T) {
	f := newFixture(t, nil)
	var shows []HoleShow
	for i := range 7 {
		shows = append(shows, HoleShow{Key: fmt.Sprintf("S%d", i), Name: fmt.Sprintf("S%d", i), Seasons: []int{1}})
	}
	f.j.SetHoles(func() ([]HoleShow, error) { return shows, nil })
	f.j.Run(context.Background())
	if f.tv.holes != 5 {
		t.Fatalf("searched %d shows, want 5", f.tv.holes)
	}
	f.c.add(time.Hour)
	f.j.Run(context.Background())
	if f.tv.holes != 7 {
		t.Fatalf("searched %d shows, want the 2 left", f.tv.holes)
	}
	f.c.add(time.Hour)
	f.j.Run(context.Background())
	if f.tv.holes != 7 {
		t.Fatalf("a show was searched again within 6 hours: %d", f.tv.holes)
	}
	f.c.add(5 * time.Hour)
	f.j.Run(context.Background())
	if f.tv.holes != 12 {
		t.Fatalf("searched %d, want 5 more after 6 hours", f.tv.holes)
	}
}

// Shows ordered by an episode group (Apothecary Diaries) are left out of replacement, drops,
// upgrades and the holes pass, and counted; with the order unknown, no episode is touched.
func TestEpisodeGroupShowsLeftOut(t *testing.T) {
	f := newFixture(t, map[string][2]int{"Grouped": {1, 2}, "Plain": {1, 1}})
	tv := &scoringTV{fakeTV: f.tv, rows: map[string]engines.RowScore{}}
	f.j.d.TV = tv
	f.cfg.UpgradeSeasonsPerRun = 5
	upsert(t, f.db, "grouped_s02e01", hashN(90), "/lib/tv/Grouped/Season.02/g.mkv", "api", 0, "name")
	upsert(t, f.db, "plain_s02e01", hashN(91), "/lib/tv/Plain/Season.02/p.mkv", "api", 0, "name")
	f.j.SetHoles(func() ([]HoleShow, error) {
		return []HoleShow{{Key: "Grouped", Name: "Grouped", Seasons: []int{1}}}, nil
	})
	groups := map[string]bool{"Grouped": true}
	var gerr error
	engines.SetEpisodeGroups(func(context.Context) (map[string]bool, error) { return groups, gerr })
	defer engines.SetEpisodeGroups(nil)
	f.run(t)
	for _, r := range f.tv.seasons {
		for _, en := range r.Entries {
			if strings.HasPrefix(en.EpisodeKey, "grouped") {
				t.Errorf("searched %s", en.EpisodeKey)
			}
		}
	}
	if len(f.tv.seasons) != 2 || f.tv.holes != 0 {
		t.Fatalf("searched %d seasons (want Plain's replacement and upgrade), %d holes", len(f.tv.seasons), f.tv.holes)
	}
	for _, want := range []string{`map[episode group order:2]`, `episode group order:1`} {
		if !strings.Contains(f.out.String(), want) {
			t.Errorf("left-out reason %q not logged:\n%s", want, f.out.String())
		}
	}
	gerr = errors.New("jellyfin: status 503")
	f.tv.seasons = nil
	f.c.add(8 * day)
	f.run(t)
	if len(f.tv.seasons) != 0 || !strings.Contains(f.out.String(), "episode order of the shows is unknown") {
		t.Errorf("searched %d seasons with the order unknown", len(f.tv.seasons))
	}
}

// An episode the search never tried (Deferred) is searched again on the next run and never
// counts towards the two empty searches that drop a dead one; its neighbour, tried, waits a week.
func TestDeferredEpisodeIsNeitherStampedNorDropped(t *testing.T) {
	f := newFixture(t, map[string][2]int{"Show": {1, 2}})
	f.tv.answer = func(req engines.SeasonRequest) engines.SeasonResult {
		return engines.SeasonResult{Offered: map[string]bool{"show_s01e02": true}, Strict: true, Complete: true, RawSeen: true,
			Deferred: map[string]bool{"show_s01e01": true}}
	}
	for range 3 {
		f.run(t)
		f.c.add(2 * day)
	}
	if len(f.tv.dropped) != 0 {
		t.Fatalf("dropped %v", f.tv.dropped)
	}
	if len(f.tv.seasons) != 3 || len(f.tv.seasons[1].Entries) != 1 || f.tv.seasons[1].Entries[0].EpisodeKey != "show_s01e01" {
		t.Fatalf("requests %+v; want S01E01 alone again on each run", f.tv.seasons)
	}
	if !strings.Contains(f.out.String(), "1 not tried, for the next run") {
		t.Errorf("not logged:\n%s", f.out.String())
	}
}

// Past ReplaceMinutes no further season is searched, and the rest is not stamped.
func TestReplacementStopsAfterItsTime(t *testing.T) {
	f := newFixture(t, map[string][2]int{"Show": {3, 2}})
	f.cfg.ReplaceMinutes = 180
	f.tv.answer = func(req engines.SeasonRequest) engines.SeasonResult {
		f.c.add(2 * time.Hour)
		return engines.SeasonResult{Offered: map[string]bool{}}
	}
	f.run(t)
	if len(f.tv.seasons) != 2 || f.tv.seasons[0].Until.IsZero() {
		t.Fatalf("searched %d seasons, want 2, each with an end", len(f.tv.seasons))
	}
	if tries, _ := f.db.HealthTries(); len(tries) != 4 {
		t.Errorf("%d episodes stamped, want the 4 searched", len(tries))
	}
	if !strings.Contains(f.out.String(), "2 episode(s) wait for the next run") {
		t.Errorf("not logged:\n%s", f.out.String())
	}
}
