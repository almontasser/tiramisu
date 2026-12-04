package engines

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tiramisu/internal/catalog/mediaserver"
	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/library"
	"tiramisu/internal/metadb"
)

// fakeTMDBShow serves one show, Show (2020), id 1, one season of 8 episodes, off the air.
func fakeTMDBShow(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/find/tt1":
			fmt.Fprint(w, `{"tv_results":[{"id":1,"name":"Show","first_air_date":"2020-01-01","original_language":"en"}]}`)
		case "/search/tv":
			fmt.Fprint(w, `{"results":[{"id":1,"name":"Show","first_air_date":"2020-01-01","original_language":"en"}]}`)
		case "/tv/1/external_ids":
			fmt.Fprint(w, `{"imdb_id":"tt1","tvdb_id":77}`)
		case "/tv/1":
			fmt.Fprint(w, `{"id":1,"name":"Show","first_air_date":"2020-01-01","last_air_date":"2020-03-01","number_of_seasons":1,
				"episode_run_time":[45],"seasons":[{"season_number":1,"episode_count":8}]}`)
		case "/tv/1/alternative_titles":
			fmt.Fprint(w, `{"results":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	old := tmdb.SetBaseURLForTest(srv.URL)
	t.Cleanup(func() { tmdb.SetBaseURLForTest(old) })
}

// changed records the stub changes P5's watch-state carry follows: writes through
// library.StubChanged, removals through the engine's InvalidatePath (main's FUSE invalidation,
// which reports them to library.StubChanged).
type changed struct {
	mu    sync.Mutex
	paths []string
}

func (c *changed) add(p string) { c.mu.Lock(); c.paths = append(c.paths, p); c.mu.Unlock() }
func (c *changed) has(p string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, x := range c.paths {
		if x == p {
			return true
		}
	}
	return false
}

// healthTVFixture is the health job's TV engine over a fake TMDB, Prowlarr and Usenet store,
// with one dead episode, S01E01, filed from the Usenet release "inc".
func healthTVFixture(t *testing.T, items []map[string]any) (*HealthTV, *scriptedUsenet, string, string, *changed) {
	t.Helper()
	fakeTMDBShow(t)
	p := newP12Prowlarr(t, func(ix int, _ map[string][]string) []map[string]any {
		if ix == 1 {
			return items
		}
		return nil
	})
	names := map[string]string{}
	for _, it := range items {
		names[usenetID(it["guid"].(string))] = it["title"].(string)
	}
	store := &scriptedUsenet{names: names, errs: map[string]error{}, filed: map[string]bool{usenetID("inc"): true}}
	e := p12TVSync(t, p)
	e.tmdb = tmdb.NewClient("k")
	e.tvDir = t.TempDir()
	e.mediasrv = mediaserver.New("plex", "", "")
	e.gostorm = NewGoStormClient(WithUsenet(p12NoTorrents{}, store), "http://stub")
	e.deadPackHashes = map[string]bool{}
	ch := &changed{}
	e.invalidatePath = ch.add
	old := library.StubChanged
	library.StubChanged = ch.add
	t.Cleanup(func() { library.StubChanged = old })

	inc := usenetID("inc")
	path := filepath.Join(e.tvDir, "Show (2020)", "Season.01", "Show_S01E01_"+inc[:8]+".mkv")
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, []byte(fmt.Sprintf(`{"url":"http://stub/stream?link=%s&index=1&play"}`, inc)), 0o644)
	key := e.episodeKey("Show", "2020-01-01", 1, 1)
	// Scored far above any candidate: a replacement must not need the upgrade margin.
	e.registry[key] = TVEpisodeEntry{Hash: inc, FilePath: path, Source: "api", QualityScore: 1 << 30}
	return &HealthTV{e: e}, store, key, path, ch
}

// Design P13b section 3: a dead episode takes the first healthy candidate in profile order that
// is not its own release, a blacklisted one or a failing one, with no upgrade margin; the new
// stub is written before the old one goes, and both changes reach P5's carry.
func TestHealthReplacesADeadEpisode(t *testing.T) {
	items := []map[string]any{
		usenetItem("inc", "Show.S01E01.1080p.WEB.h264-INC", 2),
		usenetItem("fail", "Show.S01E01.1080p.WEB.h264-FAIL", 2),
		usenetItem("bl", "Show.S01E01.1080p.WEB.h264-BL", 2),
		usenetItem("good", "Show.S01E01.1080p.WEB.h264-GOOD", 2),
	}
	h, store, key, old, ch := healthTVFixture(t, items)
	h.e.blacklist.Hashes = map[string]string{usenetID("bl"): "x"}
	res, err := h.Season(context.Background(), SeasonRequest{Season: 1, Replace: true,
		Entries: []metadb.EpisodeEntry{{EpisodeKey: key, FilePath: old, Hash: usenetID("inc"), ShowIMDB: "tt1"}},
		Exclude: []string{usenetID("fail")}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Replaced[key] != usenetID("good") || !res.Usenet[key] && !store.filed[usenetID("good")] {
		t.Fatalf("replaced %v (tries %v)", res.Replaced, store.tries)
	}
	for _, id := range store.tries {
		if id != usenetID("good") {
			t.Errorf("tried %s, which is the incumbent, blacklisted or failing", id)
		}
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("the dead stub is still there: %v", err)
	}
	if !ch.has(old) || !ch.has(h.e.registry[key].FilePath) {
		t.Errorf("P5's carry did not see both changes: %v", ch.paths)
	}
	if res.Show != "Show (2020)" {
		t.Errorf("show %q", res.Show)
	}
}

// A dry run plans the replacement and files, removes and reserves nothing.
func TestHealthDryRunChangesNothing(t *testing.T) {
	h, store, key, old, _ := healthTVFixture(t, []map[string]any{usenetItem("good", "Show.S01E01.1080p.WEB.h264-GOOD", 2)})
	db := stateDB(t)
	withBudget(t, &dbBudget{db: db, caps: metadb.BudgetCaps{Episodes: 5}})
	res, err := h.Season(context.Background(), SeasonRequest{Season: 1, Replace: true, DryRun: true,
		Entries: []metadb.EpisodeEntry{{EpisodeKey: key, FilePath: old, Hash: usenetID("inc"), ShowIMDB: "tt1"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Planned[key], "GOOD") || len(res.Replaced) != 0 || len(store.tries) != 0 {
		t.Fatalf("planned %v, replaced %v, tries %v", res.Planned, res.Replaced, store.tries)
	}
	if _, err := os.Stat(old); err != nil {
		t.Errorf("the stub went in a dry run: %v", err)
	}
	if used, _ := db.ChangesUsed(budgetDay); len(used) != 0 && used[metadb.BudgetEpisodes] != 0 {
		t.Errorf("a dry run reserved %v", used)
	}
}

// Ported from the fork (TestDeadFilmIsReplacedFromUsenet): a dead film whose only candidate is
// a Usenet release of the same quality is replaced. The 1.1 margin is for upgrades only (design
// P13b section 3, step 2), so the health job's replacement passes it by; the old stub goes once
// the new one exists.
func TestDeadFilmIsReplacedFromUsenet(t *testing.T) {
	guid := "guid-1"
	names := map[string]string{usenetID(guid): "Film.2020.1080p.BluRay.x264-GRP"}
	p := newP12Prowlarr(t, func(ix int, _ map[string][]string) []map[string]any {
		if ix == 1 {
			return []map[string]any{usenetItem(guid, names[usenetID(guid)], 6)}
		}
		return nil
	})
	dir := t.TempDir()
	old := filepath.Join(dir, "Film_2020_1080p_abcdef12.mkv")
	os.WriteFile(old, []byte(`{"url":"http://stub/stream?link=abcdef1200000000000000000000000000000000&index=1&play","imdb":"tt1"}`), 0o644)
	e := p12MovieSync(t, p, &scriptedUsenet{names: names, errs: map[string]error{}}, dir)
	h := &HealthMovies{e: e}
	h.index, h.disk = e.buildExistingMovieIndex()
	res, err := h.Film(context.Background(), FilmRequest{IMDB: "tt1", Replace: true})
	if err != nil || !res.Replaced {
		t.Fatalf("the dead film was not replaced: %+v %v", res, err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("the dead stub is still there: %v", err)
	}
	stubs, _ := filepath.Glob(filepath.Join(dir, "*.mkv"))
	if len(stubs) != 1 || e.deadTitles["tt1"] {
		t.Errorf("want one live stub and no dead flag, got %v, dead=%v", stubs, e.deadTitles["tt1"])
	}

	// As an upgrade the same candidate does not clear the margin, and the film stays.
	os.WriteFile(old, []byte(`{"url":"http://stub/stream?link=abcdef1200000000000000000000000000000000&index=1&play","imdb":"tt2"}`), 0o644)
	h.index, h.disk = e.buildExistingMovieIndex()
	res, _ = h.Film(context.Background(), FilmRequest{IMDB: "tt2"})
	if res.Replaced {
		t.Error("an equal-quality release passed as an upgrade")
	}
}

// An upgrade compares a row at the score the backfill stored after Begin loaded the registry
// (Scores), not at the protected score the load gave it; without it nothing clears the margin.
// Each search starts afresh, so a season searched twice is searched twice.
func TestHealthUpgradeUsesBackfilledScore(t *testing.T) {
	h, store, key, old, _ := healthTVFixture(t, []map[string]any{usenetItem("good", "Show.S01E01.1080p.WEB.h264-GOOD", 2)})
	req := SeasonRequest{Season: 1, Entries: []metadb.EpisodeEntry{{EpisodeKey: key, FilePath: old, Hash: usenetID("inc"), ShowIMDB: "tt1"}}}
	res, err := h.Season(context.Background(), req)
	if err != nil || len(res.Replaced) != 0 || len(store.tries) != 0 {
		t.Fatalf("a protected row was upgraded: %+v %v (tries %v)", res, err, store.tries)
	}
	req.Scores = map[string]int{key: 0}
	res, err = h.Season(context.Background(), req)
	if err != nil || res.Replaced[key] != usenetID("good") {
		t.Fatalf("the row scored 0 was not upgraded: %+v %v (tries %v)", res, err, store.tries)
	}
}

// The release an episode was replaced from is never filed for it again, by any caller.
func TestReplacedReleaseNeverFiledAgain(t *testing.T) {
	h, store, key, old, _ := healthTVFixture(t, []map[string]any{
		usenetItem("was", "Show.S01E01.1080p.WEB.h264-WAS", 2),
		usenetItem("good", "Show.S01E01.720p.WEB.h264-GOOD", 2),
	})
	h.e.weights.Res720p = 100
	db := stateDB(t)
	withBudget(t, &dbBudget{db: db, caps: metadb.BudgetCaps{Episodes: 5}})
	db.RecordReplaced("ep:"+key, usenetID("was"), time.Now())
	res, err := h.Season(context.Background(), SeasonRequest{Season: 1, Replace: true,
		Entries: []metadb.EpisodeEntry{{EpisodeKey: key, FilePath: old, Hash: usenetID("inc"), ShowIMDB: "tt1"}}})
	if err != nil || res.Replaced[key] != usenetID("good") {
		t.Fatalf("replaced %v %v, tries %v", res.Replaced, err, store.tries)
	}
	for _, id := range store.tries {
		if id == usenetID("was") {
			t.Error("the release the episode was replaced from was filed again")
		}
	}
}

// Begin reads the registry as stored: a row whose stub is gone stays in the state DB (a dry
// run writes nothing), and Drop records the gap with the show's id.
func TestHealthBeginAndDrop(t *testing.T) {
	h, _, key, old, _ := healthTVFixture(t, nil)
	db := stateDB(t)
	h.e.db = db
	db.UpsertEpisode("ghost_s01e01", metadb.EpisodeEntry{EpisodeKey: "ghost_s01e01", Hash: "h", FilePath: "/gone.mkv", Source: "api"})
	db.UpsertEpisode(key, metadb.EpisodeEntry{EpisodeKey: key, Hash: usenetID("inc"), FilePath: old, Source: "api", ShowIMDB: "tt1"})
	end, err := h.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	if _, ok, _ := db.GetEpisode("ghost_s01e01"); !ok {
		t.Error("Begin deleted a row")
	}
	if err := h.Drop(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	gaps, _ := db.EpisodeGaps()
	if len(gaps) != 1 || gaps[0].ShowIMDB != "tt1" || gaps[0].DeadHash != usenetID("inc") {
		t.Errorf("gaps %+v", gaps)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("the stub is still there: %v", err)
	}
}

// A replace a person starts (Find missing's replace mode, replace_show_releases) files as the
// sync does but spends none of the day's change budget (P13b section 6).
func TestPersonStartedReplaceSpendsNoBudget(t *testing.T) {
	h, store, key, old, _ := healthTVFixture(t, []map[string]any{usenetItem("good", "Show.S01E01.1080p.WEB.h264-GOOD", 2)})
	db := stateDB(t)
	withBudget(t, &dbBudget{db: db, caps: metadb.BudgetCaps{Episodes: 5, UpgradeEpisodes: 5}})
	e := h.e
	e.runFocus(context.Background(), FocusRequest{Key: "Show (2020)", Name: "Show", Replace: true, Seasons: []int{1},
		Entries: []metadb.EpisodeEntry{{EpisodeKey: key, FilePath: old, Hash: usenetID("inc"), ShowIMDB: "tt1"}}})
	if got := strings.ToLower(e.registry[key].Hash); got != usenetID("good") {
		t.Fatalf("not replaced: %s (tries %v)", got, store.tries)
	}
	if used, _ := db.ChangesUsed(budgetDay); len(used) != 0 && (used[metadb.BudgetEpisodes] != 0 || used[metadb.BudgetUpgradeEpisodes] != 0) {
		t.Errorf("a person's replace spent the budget: %v", used)
	}
	if e.personStarted {
		t.Error("the flag outlived the request")
	}
}

// Find missing's replace mode leaves a show ordered by an episode group as it is, and refuses
// when the order cannot be read.
func TestPersonReplaceLeavesEpisodeGroupShows(t *testing.T) {
	for _, tc := range []struct {
		groups map[string]bool
		err    error
	}{{map[string]bool{"Show (2020)": true}, nil}, {nil, errors.New("jellyfin: status 503")}} {
		h, store, key, old, _ := healthTVFixture(t, []map[string]any{usenetItem("good", "Show.S01E01.1080p.WEB.h264-GOOD", 2)})
		SetEpisodeGroups(func(context.Context) (map[string]bool, error) { return tc.groups, tc.err })
		h.e.runFocus(context.Background(), FocusRequest{Key: "Show (2020)", Name: "Show", Replace: true, Seasons: []int{1},
			Entries: []metadb.EpisodeEntry{{EpisodeKey: key, FilePath: old, Hash: usenetID("inc"), ShowIMDB: "tt1"}}})
		SetEpisodeGroups(nil)
		if len(store.tries) != 0 || strings.ToLower(h.e.registry[key].Hash) != usenetID("inc") {
			t.Errorf("%v %v: replaced (tries %v)", tc.groups, tc.err, store.tries)
		}
	}
}
