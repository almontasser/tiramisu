package engines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/catalog/torrentio"
	"tiramisu/internal/config"
	"tiramisu/internal/library"
	"tiramisu/internal/metadb"
	"tiramisu/internal/prowlarr"
	"tiramisu/internal/usenet"
	"tiramisu/internal/usenetstore"
)

// p12Prowlarr is a Prowlarr with a Usenet indexer (1, "Usenet One") and a torrent indexer
// (2), both tagged. answer gives each indexer's results for a request; usenetReqs counts the
// requests indexer 1 got.
type p12Prowlarr struct {
	srv        *httptest.Server
	mu         sync.Mutex
	usenetReqs []string
	answer     func(ix int, q map[string][]string) []map[string]any
	fail       map[int]bool // indexers that answer HTTP 400
}

func newP12Prowlarr(t *testing.T, answer func(ix int, q map[string][]string) []map[string]any) *p12Prowlarr {
	t.Helper()
	p := &p12Prowlarr{answer: answer}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/tag":
			fmt.Fprint(w, `[{"id":1,"label":"tiramisu"}]`)
		case "/api/v1/indexer":
			fmt.Fprint(w, `[{"id":1,"name":"Usenet One","enable":true,"protocol":"usenet","tags":[1],
				"capabilities":{"movieSearchParams":["q","imdbId"],"tvSearchParams":["q","tvdbId","season","ep"]}},
				{"id":2,"name":"Torrents","enable":true,"protocol":"torrent","tags":[1],
				"capabilities":{"movieSearchParams":["q"],"tvSearchParams":["q","season","ep"]}}]`)
		case "/api/v1/indexerstatus":
			fmt.Fprint(w, `[]`)
		case "/api/v1/search":
			q := r.URL.Query()
			ix := 0
			fmt.Sscan(q.Get("indexerIds"), &ix)
			if ix == 1 {
				p.mu.Lock()
				p.usenetReqs = append(p.usenetReqs, q.Get("query"))
				p.mu.Unlock()
			}
			if p.fail[ix] {
				http.Error(w, "unavailable", http.StatusBadRequest)
				return
			}
			var items []map[string]any
			if p.answer != nil && q.Get("offset") == "0" {
				items = p.answer(ix, q)
			}
			if items == nil {
				items = []map[string]any{}
			}
			json.NewEncoder(w).Encode(items)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *p12Prowlarr) cfg() prowlarr.ConfigProwlarr {
	return prowlarr.ConfigProwlarr{Enabled: true, URL: p.srv.URL, APIKey: "k", Usenet: true}
}

func (p *p12Prowlarr) usenetCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.usenetReqs)
}

func usenetItem(guid, title string, gb float64) map[string]any {
	return map[string]any{"guid": guid, "title": title, "size": int64(gb * (1 << 30)), "protocol": "usenet",
		"indexerId": 1, "indexer": "Usenet One", "downloadUrl": "http://prowlarr/1/download?apikey=k&link=" + guid}
}

func usenetID(guid string) string { id, _ := prowlarr.UsenetID(guid, "Usenet One"); return id }

// scriptedUsenet is the Usenet store: every id in names is a search result; File answers errs.
type scriptedUsenet struct {
	mu    sync.Mutex
	names map[string]string
	errs  map[string]error
	filed map[string]bool
	tries []string
}

func (s *scriptedUsenet) Known(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.names[id]
	return ok
}
func (s *scriptedUsenet) Listed(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.filed[id]
}
func (s *scriptedUsenet) File(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tries = append(s.tries, id)
	if err := s.errs[id]; err != nil {
		return err
	}
	if s.filed == nil {
		s.filed = map[string]bool{}
	}
	s.filed[id] = true
	return nil
}
func (s *scriptedUsenet) Info(id string) (usenetstore.Ref, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.filed[id] {
		return usenetstore.Ref{}, false
	}
	return usenetstore.Ref{ID: id, Name: s.names[id] + ".mkv", Size: 6 << 30}, true
}
func (s *scriptedUsenet) Drop(id string) error    { delete(s.filed, id); return nil }
func (s *scriptedUsenet) Refs() []usenetstore.Ref { return nil }

type p12NoTorrents struct{}

func (p12NoTorrents) Add(context.Context, string, string) (string, bool, error) {
	return "", false, errors.New("no torrents here")
}
func (p12NoTorrents) AddTorrentFile(context.Context, []byte, string) (string, error) {
	return "", errors.New("no torrents here")
}
func (p12NoTorrents) Info(context.Context, string) (*TorrentStats, error) {
	return nil, errors.New("no torrents here")
}
func (p12NoTorrents) Remove(context.Context, string) error       { return nil }
func (p12NoTorrents) Refs(context.Context) ([]TorrentRef, error) { return nil, nil }
func (p12NoTorrents) Hydrated(context.Context) ([]string, error) { return nil, nil }

// p12MovieSync is the movie sync over a fake Prowlarr and Usenet store, filing into dir.
func p12MovieSync(t *testing.T, p *p12Prowlarr, store *scriptedUsenet, dir string) *MovieGoEngine {
	e := NewMovieSearcher(SearchConfig{Logger: log.New(io.Discard, "", 0),
		MovieWeights: config.DefaultMovieWeights(), ProwlarrCfg: p.cfg()}).engine
	e.torrentio = torrentio.NewClient("", torrentioOptions)
	e.gostorm = NewGoStormClient(WithUsenet(p12NoTorrents{}, store), "http://stub")
	e.moviesDir = dir
	e.noStreamsCache, e.recheckCache, e.addFailCache, e.noMKVCache = map[string]CacheEntry{}, map[string]CacheEntry{}, map[string]CacheEntry{}, map[string]CacheEntry{}
	e.deadTitles = map[string]bool{}
	e.usenetRun = true
	return e
}

// Gating (P12 item 1): the movie sync asks the Usenet indexers only for a film without a file
// or with a dead one, and leaves them out of the request itself.
func TestMovieSyncAsksUsenetOnlyForMissingOrDeadFilms(t *testing.T) {
	p := newP12Prowlarr(t, nil)
	dir := t.TempDir()
	e := p12MovieSync(t, p, &scriptedUsenet{}, dir)
	healthy := filepath.Join(dir, "Film_2020_1080p_abcdef12.mkv")
	os.WriteFile(healthy, []byte(`{}`), 0o644)
	e.evaluateTitle(context.Background(), "tt1", "Film", "2020", 2020, movieFile{path: healthy, hash: "abcdef12", score: 225}, map[string]bool{})
	if n := p.usenetCount(); n != 0 {
		t.Fatalf("a film with a healthy file reached Usenet %d times", n)
	}
	e.evaluateTitle(context.Background(), "tt2", "Other", "2020", 2020, movieFile{}, map[string]bool{})
	if p.usenetCount() == 0 {
		t.Fatal("a missing film never reached Usenet")
	}
	before := p.usenetCount()
	e.deadTitles["tt3"] = true
	e.evaluateTitle(context.Background(), "tt3", "Dead", "2020", 2020, movieFile{path: healthy, hash: "abcdef12"}, map[string]bool{})
	if p.usenetCount() == before {
		t.Fatal("a dead film never reached Usenet")
	}
	before = p.usenetCount()
	e.usenetRun = false // usenet.movies off
	e.evaluateTitle(context.Background(), "tt4", "Gone", "2020", 2020, movieFile{}, map[string]bool{})
	if p.usenetCount() != before {
		t.Fatal("usenet.movies off still reached Usenet")
	}
}

// Fork 3e13757, Sonarr's grab loop: refused releases are cached 12 h and the next is tried,
// with no cap; an unavailable indexer stops the film's Usenet tries.
func TestMovieUsenetGrabLoop(t *testing.T) {
	names := map[string]string{}
	var items []map[string]any
	for i, grp := range []string{"AAA", "BBB", "CCC", "DDD", "EEE"} {
		guid := fmt.Sprintf("guid-%d", i)
		title := "Film.2020.1080p.BluRay.DTS.x264-" + grp
		names[usenetID(guid)] = title
		items = append(items, usenetItem(guid, title, 6))
	}
	gone := fmt.Errorf("usenet: article <x> is on no server (%w)", usenet.ErrNoArticle)
	p := newP12Prowlarr(t, func(ix int, _ map[string][]string) []map[string]any {
		if ix == 1 {
			return items
		}
		return nil
	})
	store := &scriptedUsenet{names: names, errs: map[string]error{}}
	for i := 0; i < 4; i++ {
		store.errs[usenetID(fmt.Sprintf("guid-%d", i))] = gone
	}
	dir := t.TempDir()
	e := p12MovieSync(t, p, store, dir)
	if !e.evaluateTitle(context.Background(), "tt1", "Film", "2020", 2020, movieFile{}, map[string]bool{}) {
		t.Fatalf("the playable release was not filed (tries %v)", store.tries)
	}
	refused := 0
	for _, c := range e.noMKVCache {
		if c.Reason == "usenet_refused" {
			refused++
		}
	}
	if refused != 4 || len(store.tries) != 5 {
		t.Errorf("want 4 refusals cached and 5 tries, got %d and %v", refused, store.tries)
	}
	stubs, _ := filepath.Glob(filepath.Join(dir, "*.mkv"))
	if len(stubs) != 1 || !strings.HasSuffix(stubs[0], "_"+library.HashSuffix(usenetID("guid-4"))+".mkv") {
		t.Errorf("stubs %v", stubs)
	}
	// Refused within 12 h: the next run does not try them again.
	store.tries = nil
	e.evaluateTitle(context.Background(), "tt9", "Film", "2020", 2020, movieFile{}, map[string]bool{})
	for _, id := range store.tries {
		if store.errs[id] != nil {
			t.Errorf("refused release %s tried again", id)
		}
	}

	// Unavailable: one try, nothing cached as refused.
	store2 := &scriptedUsenet{names: names, errs: map[string]error{}}
	for id := range names {
		store2.errs[id] = fmt.Errorf("nzb: download answered status 429: %w", prowlarr.ErrNZBUnavailable)
	}
	e2 := p12MovieSync(t, p, store2, t.TempDir())
	if e2.evaluateTitle(context.Background(), "tt1", "Film", "2020", 2020, movieFile{}, map[string]bool{}) {
		t.Fatal("nothing can be filed")
	}
	if len(store2.tries) != 1 || len(e2.noMKVCache) != 0 {
		t.Errorf("tries %v, cached %v", store2.tries, e2.noMKVCache)
	}
}

// A Usenet answer never drops a dead stub: the film's only candidates were Usenet ones, all
// refused, and the stub stays.
func TestUsenetAnswerNeverDropsADeadFilm(t *testing.T) {
	guid := "guid-dead"
	names := map[string]string{usenetID(guid): "Film.2020.1080p.BluRay.DTS.x264-GRP"}
	p := newP12Prowlarr(t, func(ix int, _ map[string][]string) []map[string]any {
		if ix == 1 {
			return []map[string]any{usenetItem(guid, names[usenetID(guid)], 6)}
		}
		return nil
	})
	store := &scriptedUsenet{names: names, errs: map[string]error{usenetID(guid): fmt.Errorf("gone: %w", usenet.ErrNoArticle)}}
	dir := t.TempDir()
	stub := filepath.Join(dir, "Film_2020_1080p_abcdef12.mkv")
	os.WriteFile(stub, []byte(`{}`), 0o644)
	e := p12MovieSync(t, p, store, dir)
	e.deadTitles["tt1"] = true
	e.evaluateTitle(context.Background(), "tt1", "Film", "2020", 2020, movieFile{path: stub, hash: "abcdef12"}, map[string]bool{})
	if _, err := os.Stat(stub); err != nil {
		t.Errorf("the dead stub was dropped on a Usenet answer: %v", err)
	}
}

func p12TVSync(t *testing.T, p *p12Prowlarr) *TVGoEngine {
	e := p12TVEngine()
	e.prowlarr = newProwlarrClient(p.cfg())
	e.torrentio = torrentio.NewClient("", torrentioOptions)
	e.usenet = func(bool) bool { return true }
	e.deadEpisodeKeys = map[string]bool{}
	return e
}

// Gating for TV: a complete season sends no Usenet request; a season with an absent episode,
// or one the health job marks unhealthy, does.
func TestTVSyncAsksUsenetOnlyForSeasonsLackingSomething(t *testing.T) {
	p := newP12Prowlarr(t, nil)
	e := p12TVSync(t, p)
	details := &tmdb.TVDetail{Name: "Show", FirstAirDate: "2020-01-01", NumberOfSeasons: 2,
		Seasons: []tmdb.Season{{SeasonNumber: 1, EpisodeCount: 2}, {SeasonNumber: 2, EpisodeCount: 2}}}
	for _, k := range [][2]int{{1, 1}, {1, 2}, {2, 1}} {
		e.registry[e.episodeKey("Show", "2020-01-01", k[0], k[1])] = TVEpisodeEntry{}
	}
	key := library.ShowKey("Show", "2020-01-01")
	ctx := context.Background()
	gate, _ := e.usenetGateFor(ctx, tmdb.TVShow{ID: 1}, details, key, 1, 2, map[int]bool{})
	if gate.off || len(gate.seasons) != 1 || gate.seasons[0] != 2 {
		t.Fatalf("gate %+v; want season 2 alone", gate)
	}
	e.getStreams(ctx, "tt1", 77, 1, "Show", details, usenetGate{seasons: []int{}}, 1)
	if n := p.usenetCount(); n != 0 {
		t.Fatalf("a complete season reached Usenet %d times", n)
	}
	e.getStreams(ctx, "tt1", 77, 1, "Show", details, gate, 1, 2)
	if got := p.usenetReqs; len(got) != 1 || got[0] != "{TvdbId:77}{Season:2}" {
		t.Fatalf("Usenet requests %q; want season 2 alone", got)
	}

	SetHealthSource(fakeHealth{key + "_s01e02"})
	defer SetHealthSource(nil)
	gate, _ = e.usenetGateFor(ctx, tmdb.TVShow{ID: 1}, details, key, 1, 2, map[int]bool{})
	if len(gate.seasons) != 2 {
		t.Errorf("an unhealthy episode does not open its season to Usenet: %+v", gate)
	}
	SetHealthSource(nil)

	// A health job search (its upgrade pass) asks Usenet for a complete, healthy season too.
	e.hp = &tvHealthPass{}
	if gate, _ = e.usenetGateFor(ctx, tmdb.TVShow{ID: 1}, details, key, 1, 1, map[int]bool{}); gate.off || len(gate.seasons) != 1 || gate.seasons[0] != 1 {
		t.Errorf("a health search of a complete season does not reach Usenet: %+v", gate)
	}
	e.usenet = func(bool) bool { return false }
	if gate, _ = e.usenetGateFor(ctx, tmdb.TVShow{ID: 1}, details, key, 1, 2, map[int]bool{}); !gate.off {
		t.Errorf("usenet.tv off for a health search: %+v", gate)
	}
	e.hp = nil
	if gate, _ = e.usenetGateFor(ctx, tmdb.TVShow{ID: 1}, details, key, 1, 2, map[int]bool{}); !gate.off {
		t.Errorf("usenet.tv off: %+v", gate)
	}
}

type fakeHealth []string

func (f fakeHealth) UnhealthyEpisodes(showKey string, season int) []string {
	var out []string
	for _, k := range f {
		if strings.HasPrefix(k, fmt.Sprintf("%s_s%02de", showKey, season)) {
			out = append(out, k)
		}
	}
	return out
}

// Design Q2 rule 2: a season only Usenet answers stays not Complete, and the reaper keeps the
// dead pack that covers it.
func TestUsenetOnlySeasonStaysIncompleteAndKeepsItsPack(t *testing.T) {
	p := newP12Prowlarr(t, func(ix int, _ map[string][]string) []map[string]any {
		if ix == 1 {
			return []map[string]any{usenetItem("g1", "Show.S01E01.1080p.WEB.h264-GRP", 2)}
		}
		return nil // the torrent indexer answers, with nothing
	})
	e := p12TVSync(t, p)
	details := &tmdb.TVDetail{Name: "Show", FirstAirDate: "2020-01-01", NumberOfSeasons: 1, Seasons: []tmdb.Season{{SeasonNumber: 1, EpisodeCount: 2}}}
	streams, searched := e.getStreams(context.Background(), "tt1", 77, 1, "Show", details, usenetGate{}, 1)
	if len(streams) != 1 || streams[0].Source != "usenet" {
		t.Fatalf("streams %+v", streams)
	}
	if st := searched[1]; st.Complete || st.RawSeen || !st.Strict {
		t.Fatalf("season 1 %+v; want not complete, not seen, strict", st)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "Show (2020)", "Season.01", "Show_S01E01_deadbeef.mkv")
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, []byte(`{}`), 0o644)
	key := e.episodeKey("Show", "2020-01-01", 1, 1)
	hash := "deadbeef00000000000000000000000000000000"
	e.registry[key] = TVEpisodeEntry{Hash: hash, FilePath: path, Source: "fullpack"}
	e.dropReplacedPack(context.Background(), deadPack{Hash: hash, Seasons: []int{1},
		Episodes: []metadb.EpisodeEntry{{EpisodeKey: key, FilePath: path, Hash: hash}}}, searched)
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the pack was dropped on a Usenet-only season: %v", err)
	}
	// Strict is needed too: a complete but not strict search keeps it.
	e.dropReplacedPack(context.Background(), deadPack{Hash: hash, Seasons: []int{1},
		Episodes: []metadb.EpisodeEntry{{EpisodeKey: key, FilePath: path, Hash: hash}}},
		map[int]seasonSearch{1: {Complete: true, RawSeen: true}})
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the pack was dropped without a strict search: %v", err)
	}
}

// Owner decision 3: a season whose incumbents carry another number than their key, or none,
// files nothing automatically. Frieren S02E01 is refused: TMDB files the new cour as S01E29
// on, and the library's rows say so.
func TestNumberingGuardLocksSeasonsWhoseRowsDiffer(t *testing.T) {
	e := p12TVEngine()
	dir := t.TempDir()
	write := func(name string, ep int, hash string) string {
		p := filepath.Join(dir, "Frieren (2023)", "Season.01", name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(fmt.Sprintf(`{"url":"http://x/stream?link=%s&index=%d&play"}`, hash, ep)), 0o644)
		return p
	}
	files := map[string][]FileStat{
		"aaaa000000000000000000000000000000000000": {{ID: 1, Path: "Frieren S01E28.mkv"}},
		"bbbb000000000000000000000000000000000000": {{ID: 1, Path: "[SubsPlease] Sousou no Frieren - 29 (1080p).mkv"}},
		"cccc000000000000000000000000000000000000": {{ID: 1, Path: "Sousou no Frieren S02E01 (1080p).mkv"}},
		"dddd000000000000000000000000000000000000": {{ID: 1, Path: "Frieren special.mkv"}},
	}
	e.releaseFiles = func(h string) (string, []FileStat, bool) { f, ok := files[h]; return "", f, ok }
	key := library.ShowKey("Frieren", "2023-09-29")
	e.registry[key+"_s01e28"] = TVEpisodeEntry{FilePath: write("a.mkv", 1, "aaaa000000000000000000000000000000000000")}
	e.registry[key+"_s01e29"] = TVEpisodeEntry{FilePath: write("b.mkv", 1, "bbbb000000000000000000000000000000000000")}
	if why := e.seasonNumberingDiffers(key, 1, nil); why != "" {
		t.Fatalf("rows that agree (S01E28, - 29) lock the season: %s", why)
	}
	e.registry[key+"_s01e30"] = TVEpisodeEntry{FilePath: write("c.mkv", 1, "cccc000000000000000000000000000000000000")}
	if why := e.seasonNumberingDiffers(key, 1, nil); !strings.Contains(why, "S02E01") {
		t.Fatalf("S01E30 filed from an S02E01 file: %q", why)
	}
	delete(e.registry, key+"_s01e30")
	e.registry[key+"_s01e31"] = TVEpisodeEntry{FilePath: write("d.mkv", 1, "dddd000000000000000000000000000000000000")}
	if why := e.seasonNumberingDiffers(key, 1, nil); !strings.Contains(why, "no episode number") {
		t.Fatalf("a row with no number: %q", why)
	}
	// TMDB has one season: a release named S02E01 is outside every searched season.
	nb := tvNumbering{details: &tmdb.TVDetail{Seasons: []tmdb.Season{{SeasonNumber: 1, EpisodeCount: 38}}}, showKey: key}
	e.showNumbers = map[int]*seasonNumbers{}
	if got := e.classifyAndFilter([]prowlarr.Stream{torrentStream("Sousou.no.Frieren.S02E01.1080p.WEB.h264-GRP", "1080p", 200, 1.5)}, 1, 1, map[int]int{1: 38}, nb); len(got) != 0 {
		t.Errorf("Frieren S02E01 kept: %+v", got)
	}
	// The lock is listed for the series drawer.
	noteRefile("Frieren (2023)", 1, "S01E31's file carries no episode number")
	if r := RefileSeasons("Frieren (2023)"); r[1] == "" {
		t.Errorf("refile list %v", r)
	}
	noteRefile("Frieren (2023)", 1, "")
	if r := RefileSeasons("Frieren (2023)"); len(r) != 0 {
		t.Errorf("refile list not cleared: %v", r)
	}
}

// A daily show searches on Usenet only the episodes aired since its last search, none the
// first time (no backfill, owner decision 6), and its torrent indexers keep their season search.
func TestDailyShowSearchesOnlyNewEpisodesOnUsenet(t *testing.T) {
	p := newP12Prowlarr(t, nil)
	e := p12TVSync(t, p)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"episodes":[{"season_number":20,"episode_number":45,"air_date":"2026-11-10"},`+
			`{"season_number":20,"episode_number":46,"air_date":"2026-11-17"},{"season_number":20,"episode_number":47,"air_date":"2099-11-24"}]}`)
	}))
	defer srv.Close()
	old := tmdb.SetBaseURLForTest(srv.URL)
	defer tmdb.SetBaseURLForTest(old)
	e.tmdb = tmdb.NewClient("k")
	details := &tmdb.TVDetail{Name: "WWE NXT", Type: "Talk Show", NumberOfSeasons: 20, Seasons: []tmdb.Season{{SeasonNumber: 20, EpisodeCount: 52}}}
	ctx := context.Background()
	gate, st := e.usenetGateFor(ctx, tmdb.TVShow{ID: 9}, details, "wwenxt2010", 20, 20, map[int]bool{})
	if !gate.off || st == nil || !st.Dated {
		t.Fatalf("first search: gate %+v state %+v; want no Usenet", gate, st)
	}
	e.recordDaily(9, st, gate, map[int]seasonSearch{20: {Complete: true, Strict: true}})
	saved := e.loadDaily(9)
	if saved.Last.IsZero() {
		t.Fatal("the first search set no time")
	}
	saved.Last = time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
	e.saveDaily(9, saved)
	gate, _ = e.usenetGateFor(ctx, tmdb.TVShow{ID: 9}, details, "wwenxt2010", 20, 20, map[int]bool{})
	if gate.off || len(gate.daily) != 1 || gate.daily[0].Format("2006-01-02") != "2026-11-17" {
		t.Fatalf("gate %+v; want 2026-11-17 alone", gate)
	}
	e.getStreams(ctx, "tt1", 144541, 9, "WWE NXT", details, gate, 20)
	if got := p.usenetReqs; len(got) != 1 || got[0] != "{TvdbId:144541}{Season:2026}{Episode:11/17}" {
		t.Errorf("Usenet requests %q", got)
	}
}

// Fork 3e13757: a Usenet search that failed while nothing was found caches nothing, so a
// resting indexer does not hide every missing film for a day; every source answering with
// nothing rests the film 24 h.
func TestFailedUsenetSearchCachesNothing(t *testing.T) {
	p := newP12Prowlarr(t, nil)
	p.fail = map[int]bool{1: true}
	e := p12MovieSync(t, p, &scriptedUsenet{}, t.TempDir())
	if e.evaluateTitle(context.Background(), "tt1", "Film", "2020", 2020, movieFile{}, map[string]bool{}) {
		t.Fatal("nothing should be filed")
	}
	if len(e.noStreamsCache)+len(e.recheckCache) != 0 {
		t.Errorf("caches written after a failed Usenet search: %v %v", e.noStreamsCache, e.recheckCache)
	}
	p.fail = nil
	e.evaluateTitle(context.Background(), "tt2", "Film", "2020", 2020, movieFile{}, map[string]bool{})
	if _, ok := e.noStreamsCache["tt2"]; !ok {
		t.Errorf("an empty answer from every source was not cached: %v", e.noStreamsCache)
	}
}

// A daily show's incumbents are named by air date: they agree with TMDB's numbers and lock
// nothing. A file with no number of its own in a release of one video is read by the release.
func TestDatedAndUnnamedIncumbentsDoNotLock(t *testing.T) {
	e := p12TVEngine()
	dir := t.TempDir()
	stub := func(name, hash string) string {
		p := filepath.Join(dir, "WWE NXT (2010)", "Season.20", name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(fmt.Sprintf(`{"url":"http://x/stream?link=%s&index=1&play"}`, hash)), 0o644)
		return p
	}
	rel := map[string][2]string{
		"aaaa000000000000000000000000000000000000": {"WWE.NXT.2026.11.10.1080p.WEB.h264-HEEL", "WWE.NXT.2026.11.10.1080p.WEB.h264-HEEL.mkv"},
		"bbbb000000000000000000000000000000000000": {"WWE.NXT.S20E46.1080p.WEB.h264-HEEL", "heel-nxt.mkv"},
	}
	e.releaseFiles = func(h string) (string, []FileStat, bool) {
		r, ok := rel[h]
		return r[0], []FileStat{{ID: 1, Path: r[1]}}, ok
	}
	key := "wwenxt2010"
	e.registry[key+"_s20e45"] = TVEpisodeEntry{FilePath: stub("a.mkv", "aaaa000000000000000000000000000000000000")}
	e.registry[key+"_s20e46"] = TVEpisodeEntry{FilePath: stub("b.mkv", "bbbb000000000000000000000000000000000000")}
	nums := newSeasonNumbers([]tmdb.Episode{{EpisodeNumber: 45, AirDate: "2026-11-10"}, {EpisodeNumber: 46, AirDate: "2026-11-17"}})
	if why := e.seasonNumberingDiffers(key, 20, nums); why != "" {
		t.Errorf("dated and unnamed incumbents lock the season: %s", why)
	}
	rel["aaaa000000000000000000000000000000000000"] = [2]string{"WWE.NXT.2026.11.17.1080p", "WWE.NXT.2026.11.17.1080p.mkv"}
	e.resetNumbering()
	if why := e.seasonNumberingDiffers(key, 20, nums); !strings.Contains(why, "dated 2026-11-17") {
		t.Errorf("S20E45 filed from the 2026-11-17 episode: %q", why)
	}
}
