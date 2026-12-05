package engines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"tiramisu/internal/catalog/mediaserver"
	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/metadb"
	"tiramisu/internal/prowlarr"
	"tiramisu/internal/usenet"
)

// langTorrents is a torrent engine whose torrents answer at once with the files given.
type langTorrents struct {
	mu    sync.Mutex
	files map[string][]FileStat
	adds  []string
}

var reLangMagnet = regexp.MustCompile(`btih:([0-9a-fA-F]{40})`)

func (b *langTorrents) Add(_ context.Context, link, _ string) (string, bool, error) {
	m := reLangMagnet.FindStringSubmatch(link)
	if m == nil {
		return "", false, errors.New("no hash")
	}
	h := strings.ToLower(m[1])
	b.mu.Lock()
	b.adds = append(b.adds, h)
	b.mu.Unlock()
	return h, true, nil
}
func (b *langTorrents) AddTorrentFile(context.Context, []byte, string) (string, error) {
	return "", errors.New("no files")
}
func (b *langTorrents) Info(_ context.Context, h string) (*TorrentStats, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if fs, ok := b.files[h]; ok {
		return &TorrentStats{Hash: h, FileStats: fs}, nil
	}
	return nil, errors.New("no metadata")
}
func (b *langTorrents) Remove(context.Context, string) error       { return nil }
func (b *langTorrents) Refs(context.Context) ([]TorrentRef, error) { return nil, nil }
func (b *langTorrents) Hydrated(context.Context) ([]string, error) { return nil, nil }

func torrentHash(n int) string { return fmt.Sprintf("%040x", n+1) }

// langShowEngine is the TV sync over the fake TMDB show (8 episodes), a fake Prowlarr whose
// torrent indexer returns items, and torrents that answer with files.
func langShowEngine(t *testing.T, items []map[string]any, files map[string][]FileStat) (*TVGoEngine, *p12Prowlarr, *langTorrents) {
	t.Helper()
	fakeTMDBShow(t)
	p := newP12Prowlarr(t, func(ix int, _ map[string][]string) []map[string]any {
		if ix == 2 {
			return items
		}
		return nil
	})
	b := &langTorrents{files: files}
	e := p12TVSync(t, p)
	e.tmdb = tmdb.NewClient("k")
	e.tvDir = t.TempDir()
	e.mediasrv = mediaserver.New("plex", "", "")
	e.gostorm = NewGoStormClient(b, "http://stub")
	e.deadPackHashes = map[string]bool{}
	return e, p, b
}

func episodeFiles(name string, eps ...int) []FileStat {
	var out []FileStat
	for i, ep := range eps {
		out = append(out, FileStat{ID: i + 1, Path: fmt.Sprintf(name, ep), Length: 2 << 30})
	}
	return out
}

// Two passes: a non-dubbed single is filed before a dubbed pack of its season, and the dubbed
// pack then fills only the episodes still absent, after a Strict search. Without Strict the
// dubbed pass files nothing.
func TestDubbedPackOnlyAfterNonDubbedSingles(t *testing.T) {
	items := []map[string]any{
		torrentItem(1, "Show.S01.iTALiAN.1080p.WEB.h264-GRP", 16),
		torrentItem(2, "Show.S01E01.1080p.WEB.h264-GRP", 2),
	}
	files := map[string][]FileStat{
		torrentHash(1): episodeFiles("Show.S01E%02d.iTALiAN.1080p.WEB.h264-GRP.mkv", 1, 2, 3, 4, 5, 6, 7, 8),
		torrentHash(2): episodeFiles("Show.S01E%02d.1080p.WEB.h264-GRP.mkv", 1),
	}
	show := tmdb.TVShow{ID: 1, Name: "Show", FirstAirDate: "2020-01-01"}

	e, _, b := langShowEngine(t, items, files)
	searched := e.processShow(context.Background(), show, 1)
	if !searched[1].Strict {
		t.Fatalf("the season was not searched Strict: %+v", searched)
	}
	if len(b.adds) != 2 || b.adds[0] != torrentHash(2) || b.adds[1] != torrentHash(1) {
		t.Fatalf("adds %v; want the single, then the dubbed pack", b.adds)
	}
	if got := e.registry[e.episodeKey("Show", "2020-01-01", 1, 1)].Hash; got != torrentHash(2) {
		t.Errorf("S01E01 from %s, want the non-dubbed single", got)
	}
	for ep := 2; ep <= 8; ep++ {
		if got := e.registry[e.episodeKey("Show", "2020-01-01", 1, ep)].Hash; got != torrentHash(1) {
			t.Errorf("S01E%02d from %q, want the dubbed pack", ep, got)
		}
	}

	e, p, b := langShowEngine(t, items, files)
	p.fail = map[int]bool{1: true} // the Usenet indexer does not answer: not Strict
	e.processShow(context.Background(), show, 1)
	if len(b.adds) != 1 || len(e.registry) != 1 {
		t.Errorf("a dub was filed after a search that was not Strict: adds %v, rows %d", b.adds, len(e.registry))
	}
}

// A dubbed release never passes a live row, whatever its score: the dubbed pass files over
// absent rows only.
func TestDubbedPackNeverUpgradesALiveRow(t *testing.T) {
	items := []map[string]any{torrentItem(1, "Show.S01.iTALiAN.2160p.WEB.DV.h265-GRP", 40)}
	files := map[string][]FileStat{torrentHash(1): episodeFiles("Show.S01E%02d.iTALiAN.2160p.WEB.DV.h265-GRP.mkv", 1, 2)}
	e, _, _ := langShowEngine(t, items, files)
	e.weights.Res4K = 5000
	key := e.episodeKey("Show", "2020-01-01", 1, 1)
	e.registry[key] = TVEpisodeEntry{Hash: "live", FilePath: "/x.mkv", QualityScore: 1, Source: "single"}
	e.processShow(context.Background(), tmdb.TVShow{ID: 1, Name: "Show", FirstAirDate: "2020-01-01"}, 1)
	if e.registry[key].Hash != "live" {
		t.Error("a dub replaced a live row")
	}
	if e.registry[e.episodeKey("Show", "2020-01-01", 1, 2)].Hash != torrentHash(1) {
		t.Error("the absent episode was not filed from the dub")
	}
}

// In a health replacement, a dub is filed only over a row whose verdict allows it (dead); a
// thin row keeps its release.
func TestHealthReplacementFilesADubOnlyWhereAllowed(t *testing.T) {
	items := []map[string]any{usenetItem("dub", "Show.S01E01.iTALiAN.1080p.WEB.h264-GRP", 2)}
	h, store, key, old, _ := healthTVFixture(t, items)
	req := SeasonRequest{Season: 1, Replace: true, DubAllowed: map[string]bool{key: false},
		Entries: []metadb.EpisodeEntry{{EpisodeKey: key, FilePath: old, Hash: usenetID("inc"), ShowIMDB: "tt1"}}}
	res, err := h.Season(context.Background(), req)
	if err != nil || len(res.Replaced) != 0 || len(store.tries) != 0 {
		t.Fatalf("a thin row was replaced by a dub: %+v %v (tries %v)", res, err, store.tries)
	}
	req.DubAllowed = map[string]bool{key: true}
	res, err = h.Season(context.Background(), req)
	if err != nil || res.Replaced[key] != usenetID("dub") {
		t.Fatalf("a dead row was not replaced by the only release, a dub: %+v %v (tries %v)", res, err, store.tries)
	}
}

// An undub request replaces a filed dub with an equal-quality release, past the protected
// score of a Library API row, spending the upgrade budget; it never files a dub.
func TestHealthUndubEpisode(t *testing.T) {
	items := []map[string]any{
		usenetItem("dub2", "Show.S01E01.POLISH.1080p.WEB.h264-GRP", 2),
		usenetItem("good", "Show.S01E01.1080p.WEB.h264-GOOD", 2),
	}
	h, store, key, old, _ := healthTVFixture(t, items)
	db := stateDB(t)
	withBudget(t, &dbBudget{db: db, caps: metadb.BudgetCaps{Episodes: 5, UpgradeEpisodes: 5}})
	res, err := h.Season(context.Background(), SeasonRequest{Season: 1, Undub: true,
		Entries: []metadb.EpisodeEntry{{EpisodeKey: key, FilePath: old, Hash: usenetID("inc"), ShowIMDB: "tt1"}}})
	if err != nil || res.Replaced[key] != usenetID("good") {
		t.Fatalf("the dub was not replaced: %+v %v (tries %v)", res, err, store.tries)
	}
	for _, id := range store.tries {
		if id == usenetID("dub2") {
			t.Error("an undub request tried a dub")
		}
	}
	used, _ := db.ChangesUsed(budgetDay)
	if used[metadb.BudgetUpgradeEpisodes] != 1 || used[metadb.BudgetEpisodes] != 0 {
		t.Errorf("budget used %v; want one upgrade", used)
	}
	if len(h.e.undubKeys) != 0 {
		t.Error("the undub keys outlived the request")
	}

	// Only dubs: nothing is filed.
	h, store, key, old, _ = healthTVFixture(t, items[:1])
	res, _ = h.Season(context.Background(), SeasonRequest{Season: 1, Undub: true,
		Entries: []metadb.EpisodeEntry{{EpisodeKey: key, FilePath: old, Hash: usenetID("inc"), ShowIMDB: "tt1"}}})
	if len(res.Replaced) != 0 || len(store.tries) != 0 {
		t.Errorf("an undub request filed a dub: %+v (tries %v)", res, store.tries)
	}
}

// The feed never files a dub: the daily sync decides after a full search.
func TestFeedNeverFilesADub(t *testing.T) {
	now := time.Now().UTC()
	it := usenetItem("f3", "Show.S01E03.iTALiAN.1080p.WEB.h264-GRP", 2)
	it["tvdbId"] = 77
	it["publishDate"] = now.Add(-time.Minute).Format(time.RFC3339)
	p := newP12Prowlarr(t, func(ix int, q map[string][]string) []map[string]any {
		if ix != 1 || q["query"][0] != "" {
			return nil
		}
		return []map[string]any{it}
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/find/77":
			fmt.Fprint(w, `{"tv_results":[{"id":1,"name":"Show","first_air_date":"2020-01-01","original_language":"en"}]}`)
		case "/search/tv":
			fmt.Fprint(w, `{"results":[{"id":1,"name":"Show","first_air_date":"2020-01-01","original_language":"en"}]}`)
		case "/tv/1/external_ids":
			fmt.Fprint(w, `{"imdb_id":"tt1","tvdb_id":77}`)
		case "/tv/1":
			fmt.Fprint(w, `{"id":1,"name":"Show","first_air_date":"2020-01-01","number_of_seasons":1,"episode_run_time":[45],
				"original_language":"en","seasons":[{"season_number":1,"episode_count":8}]}`)
		case "/tv/1/alternative_titles":
			fmt.Fprint(w, `{"results":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	old := tmdb.SetBaseURLForTest(srv.URL)
	defer tmdb.SetBaseURLForTest(old)
	store := &scriptedUsenet{names: map[string]string{usenetID("f3"): it["title"].(string)}, errs: map[string]error{}}
	e := p12TVSync(t, p)
	e.tmdb = tmdb.NewClient("k")
	e.tvDir = t.TempDir()
	e.mediasrv = mediaserver.New("plex", "", "")
	e.gostorm = NewGoStormClient(WithUsenet(p12NoTorrents{}, store), "http://stub")
	dir := filepath.Join(e.tvDir, "Show (2020)", "Season.01")
	os.MkdirAll(dir, 0o755)
	path := filepath.Join(dir, "Show_S01E01_aaaaaaaa.mkv")
	os.WriteFile(path, []byte(`{}`), 0o644)
	e.registry[e.episodeKey("Show", "2020-01-01", 1, 1)] = TVEpisodeEntry{FilePath: path, QualityScore: 1, Source: "single"}
	if err := e.runFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.tries) != 0 {
		t.Errorf("the feed tried a dub: %v", store.tries)
	}
}

// langFilmSync is the movie sync over Usenet releases named as given; refused ones are gone.
func langFilmSync(t *testing.T, titles map[string]string, refused ...string) (*MovieGoEngine, *scriptedUsenet, *p12Prowlarr, string) {
	t.Helper()
	var items []map[string]any
	names := map[string]string{}
	for _, guid := range []string{"a", "b", "c", "d"} {
		if title, ok := titles[guid]; ok {
			items = append(items, usenetItem(guid, title, 6))
			names[usenetID(guid)] = title
		}
	}
	p := newP12Prowlarr(t, func(ix int, _ map[string][]string) []map[string]any {
		if ix == 1 {
			return items
		}
		return nil
	})
	store := &scriptedUsenet{names: names, errs: map[string]error{}}
	for _, g := range refused {
		store.errs[usenetID(g)] = fmt.Errorf("gone: %w", usenet.ErrNoArticle)
	}
	dir := t.TempDir()
	return p12MovieSync(t, p, store, dir), store, p, dir
}

// Films: dubbed candidates sort last, after a non-dubbed one with fewer seeders; a dub is filed
// for an absent film only once every other candidate failed, and only after a Strict search.
func TestFilmDubIsTheLastResort(t *testing.T) {
	m := p12MovieEngine()
	ref := &filmRef{titles: []string{"Film"}, year: 2020, orig: "en"}
	dub := torrentStream("Film.2020.iTALiAN.1080p.BluRay.x264-AAA", "1080p", 200, 6)
	dub.InfoHash = torrentHash(1)
	plain := torrentStream("Film.2020.1080p.BluRay.x264-BBB", "1080p", 20, 6)
	plain.InfoHash = torrentHash(2)
	order := m.filterMovieStreams([]prowlarr.Stream{dub, plain}, ref)
	if len(order) != 2 || order[0].Dubbed || !order[1].Dubbed {
		t.Fatalf("order %+v", order)
	}

	titles := map[string]string{"a": "Film.2020.1080p.BluRay.x264-AAA", "b": "Film.2020.iTALiAN.1080p.BluRay.x264-BBB"}
	e, store, _, _ := langFilmSync(t, titles, "a")
	if !e.evaluateTitle(context.Background(), "tt1", "Film", "2020", 2020, movieFile{}, map[string]bool{}) {
		t.Fatalf("the dub, the only release left, was not filed (tries %v)", store.tries)
	}
	if len(store.tries) != 2 || store.tries[0] != usenetID("a") || store.tries[1] != usenetID("b") {
		t.Errorf("tries %v; want the non-dubbed release first", store.tries)
	}

	e, store, p, _ := langFilmSync(t, titles, "a")
	p.fail = map[int]bool{2: true} // the torrent indexer does not answer: not Strict
	if e.evaluateTitle(context.Background(), "tt1", "Film", "2020", 2020, movieFile{}, map[string]bool{}) {
		t.Errorf("a dub was filed after a search that was not Strict (tries %v)", store.tries)
	}
}

// A dub never replaces a live film, whatever its score: a 720p incumbent scores 0.
func TestFilmDubNeverUpgrades(t *testing.T) {
	e, store, _, dir := langFilmSync(t, map[string]string{"a": "Film.2020.iTALiAN.1080p.BluRay.x264-AAA"})
	stub := filepath.Join(dir, "Film_2020_1080p_abcdef12.mkv")
	os.WriteFile(stub, []byte(`{}`), 0o644)
	if e.evaluateTitle(context.Background(), "tt1", "Film", "2020", 2020, movieFile{path: stub, hash: "abcdef12", score: 0}, map[string]bool{}) {
		t.Error("a dub upgraded a live film")
	}
	if len(store.tries) != 0 {
		t.Errorf("tries %v", store.tries)
	}
}

// An undub request replaces a dubbed film with an equal-quality release, with no margin, never
// with a dub, and reserves an upgrade. A live film is searched without Usenet, as an upgrade is.
func TestFilmUndub(t *testing.T) {
	items := []map[string]any{
		torrentItem(1, "Film.2020.POLISH.1080p.BluRay.x264-AAA", 6),
		torrentItem(2, "Film.2020.1080p.BluRay.x264-BBB", 6),
	}
	p := newP12Prowlarr(t, func(ix int, _ map[string][]string) []map[string]any {
		if ix == 2 {
			return items
		}
		return nil
	})
	b := &langTorrents{files: map[string][]FileStat{
		torrentHash(1): {{ID: 1, Path: "Film.2020.POLISH.1080p.BluRay.x264-AAA.mkv", Length: 6 << 30}},
		torrentHash(2): {{ID: 1, Path: "Film.2020.1080p.BluRay.x264-BBB.mkv", Length: 6 << 30}},
	}}
	dir := t.TempDir()
	e := p12MovieSync(t, p, &scriptedUsenet{}, dir)
	e.gostorm = NewGoStormClient(b, "http://stub")
	db := stateDB(t)
	withBudget(t, &dbBudget{db: db, caps: metadb.BudgetCaps{Films: 5, UpgradeFilms: 5}})
	old := filepath.Join(dir, "Film_2020_1080p_abcdef12.mkv")
	os.WriteFile(old, []byte(`{"url":"http://stub/stream?link=abcdef1200000000000000000000000000000000&index=1&play","imdb":"tt1"}`), 0o644)
	h := &HealthMovies{e: e}
	h.index, h.disk = e.buildExistingMovieIndex()

	// As an upgrade the equal-quality release does not clear the margin.
	if res, _ := h.Film(context.Background(), FilmRequest{IMDB: "tt1"}); res.Replaced || len(b.adds) != 0 {
		t.Fatalf("an equal-quality release passed as an upgrade: %+v (adds %v)", res, b.adds)
	}
	res, err := h.Film(context.Background(), FilmRequest{IMDB: "tt1", Undub: true})
	if err != nil || !res.Replaced {
		t.Fatalf("the dub was not replaced: %+v %v (adds %v)", res, err, b.adds)
	}
	if len(b.adds) != 1 || b.adds[0] != torrentHash(2) {
		t.Errorf("adds %v; want the non-dubbed release only", b.adds)
	}
	if used, _ := db.ChangesUsed(budgetDay); used[metadb.BudgetUpgradeFilms] != 1 || used[metadb.BudgetFilms] != 0 {
		t.Errorf("budget used %v; want one film upgrade", used)
	}
}

// The Library and MCP search: each candidate says its audio and whether it is dubbed, dubbed
// ones last; the result names the original language. The class is no score.
func TestSearchCandidatesCarryAudio(t *testing.T) {
	titles := map[string]string{"a": "Film.2020.iTALiAN.1080p.BluRay.DTS.x264-AAA", "b": "Film.2020.1080p.BluRay.x264-BBB"}
	e, _, _, _ := langFilmSync(t, titles)
	res, err := (&MovieSearcher{engine: e}).Search(context.Background(), "tt1", "Film", 2020, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candidates) != 2 || res.Candidates[0].Dubbed || !res.Candidates[1].Dubbed {
		t.Fatalf("candidates %+v", res.Candidates)
	}
	if res.Candidates[1].Score <= res.Candidates[0].Score || res.Candidates[1].QualityScore <= res.Candidates[0].QualityScore {
		t.Errorf("the dub's scores were changed: %+v", res.Candidates)
	}
	data, _ := json.Marshal(res.Candidates[0])
	if !strings.Contains(string(data), `"audio":["en"]`) || !strings.Contains(string(data), `"dubbed":false`) {
		t.Errorf("serialized %s", data)
	}
	data, _ = json.Marshal(res)
	if strings.Contains(string(data), "orig_language") {
		t.Errorf("an unknown original language was reported: %s", data)
	}
}

// The health upgrade pass searches excluded-language originals now: their original-language
// releases are no longer refused by name.
func TestHealthUpgradeSearchesExcludedLanguageOriginals(t *testing.T) {
	h, store, key, old, _ := healthTVFixture(t, []map[string]any{usenetItem("good", "Show.S01E01.1080p.WEB.h264-GOOD", 2)})
	// The fake show's TMDB answer names no original language: exclude that too.
	h.e.exclLanguages = map[string]bool{"en": true, "": true}
	res, err := h.Season(context.Background(), SeasonRequest{Season: 1, Scores: map[string]int{key: 0},
		Entries: []metadb.EpisodeEntry{{EpisodeKey: key, FilePath: old, Hash: usenetID("inc"), ShowIMDB: "tt1"}}})
	if err != nil || res.Replaced[key] != usenetID("good") {
		t.Fatalf("not searched: %+v %v (tries %v)", res, err, store.tries)
	}
}

// A stub's names judge it when Jellyfin's tracks cannot: the languages its file's name, its
// folders and its release's name say, all together.
func TestHealthNameDubbed(t *testing.T) {
	e := p12TVEngine()
	dir := t.TempDir()
	rel := map[string][2]string{
		torrentHash(1): {"Show.S01.iTALiAN.1080p.WEB.h264-GRP", "Show.S01E01.1080p.WEB.h264-GRP.mkv"},
		torrentHash(2): {"Show.S01.iTALiAN.1080p.WEB.h264-GRP", "Show.S01E01.ENG.1080p.WEB.h264-GRP.mkv"},
		torrentHash(3): {"Show.S01.1080p.WEB.h264-GRP", "Show.S01E01.1080p.WEB.h264-GRP.mkv"},
		// The folder names the English track the file's name leaves out (Star Trek Voyager, 2026-12-05).
		torrentHash(4): {"Star Trek: Voyager", "StarTrek - Voyager/Star.Trek.Voyager.The.Complete.Third.Season.rus-eng.Babylon5.ru-LostFilm.TV/Star Trek Voyager [3x01] Basics - Babylon5.ru-LostFilm.tv.avi"},
		torrentHash(5): {"Star Trek: Voyager", "StarTrek - Voyager/Star Trek Voyager - Season 2 - RUS/Star Trek Voyager [2x01] The 37s.avi"},
	}
	e.releaseFiles = func(h string) (string, []FileStat, bool) {
		r, ok := rel[h]
		return r[0], []FileStat{{ID: 1, Path: r[1]}}, ok
	}
	h := &HealthTV{e: e}
	for n, want := range map[int]bool{1: true, 2: false, 3: false, 4: false, 5: true} {
		p := filepath.Join(dir, fmt.Sprint(n), "x.mkv")
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(fmt.Sprintf(`{"url":"http://x/stream?link=%s&index=1&play"}`, torrentHash(n))), 0o644)
		if got := h.NameDubbed(p, "en"); got != want {
			t.Errorf("%v: dubbed %v", rel[torrentHash(n)], got)
		}
	}

	m := p12MovieEngine()
	m.releaseFiles = func(string) (string, []FileStat, bool) { return "Film.2020.1080p.POLISH.WEB-DL.x264-GRP", nil, true }
	stub := filepath.Join(dir, "Film_2020_1080p_abcdef12.mkv")
	os.WriteFile(stub, []byte(`{"url":"http://stub/stream?link=abcdef1200000000000000000000000000000000&index=1&play","imdb":"tt1"}`), 0o644)
	m.moviesDir = dir
	hm := &HealthMovies{e: m}
	hm.index, hm.disk = m.buildExistingMovieIndex()
	if !hm.NameDubbed(stub, "en") || hm.NameDubbed(stub, "pl") {
		t.Error("the film's release name does not judge it")
	}
}

// The discovery gate is unchanged: an Arabic original (SA) is still left out of both
// discovery lists.
func TestDiscoveryStillDropsExcludedOriginals(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"page":1,"total_pages":1,"results":[{"id":1,"title":"A","original_language":"ar"},{"id":2,"title":"B","original_language":"en"}]}`)
	}))
	defer srv.Close()
	old := tmdb.SetBaseURLForTest(srv.URL)
	defer tmdb.SetBaseURLForTest(old)
	m := p12MovieEngine()
	m.tmdb = tmdb.NewClient("k")
	m.exclLanguages = ExcludedLanguageSet([]string{"SA"})
	movies, err := m.discoverMovies(context.Background())
	if err != nil || len(movies) != 1 || movies[0].ID != 2 {
		t.Errorf("movies %+v %v", movies, err)
	}
	tv := p12TVEngine()
	tv.exclLanguages = ExcludedLanguageSet([]string{"SA"})
	if tv.passesShowFilters(tmdb.TVShow{ID: 1, Name: "A", Language: "ar"}) {
		t.Error("an Arabic-original show passed discovery")
	}
}
