package engines

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"tiramisu/internal/catalog/mediaserver"
	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/library"
	"tiramisu/internal/metadb"
)

// fakeTorrents is an engine whose torrents hold one file each, named for the release that
// carries the hash; it records the torrents removed.
type fakeTorrents struct {
	mu      sync.Mutex
	files   map[string][]FileStat
	removed []string
}

func (f *fakeTorrents) Add(_ context.Context, link, _ string) (string, bool, error) {
	m := magnetHash.FindStringSubmatch(link)
	if len(m) < 2 {
		return "", false, errors.New("no hash")
	}
	return strings.ToLower(m[1]), true, nil
}
func (f *fakeTorrents) AddTorrentFile(context.Context, []byte, string) (string, error) {
	return "", errors.New("no files")
}
func (f *fakeTorrents) Info(_ context.Context, hash string) (*TorrentStats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fs, ok := f.files[strings.ToLower(hash)]
	if !ok {
		return nil, errors.New("unknown torrent")
	}
	return &TorrentStats{Hash: hash, FileStats: fs}, nil
}
func (f *fakeTorrents) Remove(_ context.Context, hash string) error {
	f.mu.Lock()
	f.removed = append(f.removed, strings.ToLower(hash))
	f.mu.Unlock()
	return nil
}
func (f *fakeTorrents) Refs(context.Context) ([]TorrentRef, error) { return nil, nil }
func (f *fakeTorrents) Hydrated(context.Context) ([]string, error) { return nil, nil }

func (f *fakeTorrents) wasRemoved(hash string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, h := range f.removed {
		if h == hash {
			return true
		}
	}
	return false
}

// withProbe installs a candidate probe that finds the hashes in slow slow and records each
// call.
func withProbe(t *testing.T, slow map[string]bool) *[]string {
	t.Helper()
	var mu sync.Mutex
	calls := &[]string{}
	SetCandidateProbe(func(_ context.Context, hash string, _ int, _ int64) (string, error) {
		mu.Lock()
		*calls = append(*calls, hash)
		mu.Unlock()
		if slow[hash] {
			return "reads waited 40% of the time", nil
		}
		return "", nil
	})
	t.Cleanup(func() { SetCandidateProbe(nil) })
	return calls
}

// healthTVTorrents is healthTVFixture with torrent candidates (the fake's second indexer) as
// well as Usenet ones, over fakeTorrents.
func healthTVTorrents(t *testing.T, torrents, nntp []map[string]any) (*HealthTV, *fakeTorrents, *scriptedUsenet, string, string) {
	t.Helper()
	fakeTMDBShow(t)
	p := newP12Prowlarr(t, func(ix int, _ map[string][]string) []map[string]any {
		if ix == 2 {
			return torrents
		}
		return nntp
	})
	names := map[string]string{}
	for _, it := range nntp {
		names[usenetID(it["guid"].(string))] = it["title"].(string)
	}
	store := &scriptedUsenet{names: names, errs: map[string]error{}, filed: map[string]bool{usenetID("inc"): true}}
	tor := &fakeTorrents{files: map[string][]FileStat{}}
	for _, it := range torrents {
		h := it["infoHash"].(string)
		tor.files[h] = []FileStat{{ID: 1, Path: it["title"].(string) + ".mkv", Length: 2 << 30}}
	}
	e := p12TVSync(t, p)
	e.tmdb = tmdb.NewClient("k")
	e.tvDir = t.TempDir()
	e.mediasrv = mediaserver.New("plex", "", "")
	e.gostorm = NewGoStormClient(WithUsenet(tor, store), "http://stub")
	e.deadPackHashes = map[string]bool{}
	e.weights.Res720p = 100
	old := library.StubChanged
	library.StubChanged = func(string) {}
	t.Cleanup(func() { library.StubChanged = old })

	inc := usenetID("inc")
	path := filepath.Join(e.tvDir, "Show (2020)", "Season.01", "Show_S01E01_"+inc[:8]+".mkv")
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, []byte(fmt.Sprintf(`{"url":"http://stub/stream?link=%s&index=1&play"}`, inc)), 0o644)
	key := e.episodeKey("Show", "2020-01-01", 1, 1)
	e.registry[key] = TVEpisodeEntry{Hash: inc, FilePath: path, Source: "api", QualityScore: 1 << 30}
	return &HealthTV{e: e}, tor, store, key, path
}

func replaceReq(key, path string, dead bool) SeasonRequest {
	return SeasonRequest{Season: 1, Replace: true, DubAllowed: map[string]bool{key: dead},
		Entries: []metadb.EpisodeEntry{{EpisodeKey: key, FilePath: path, Hash: usenetID("inc"), ShowIMDB: "tt1"}}}
}

// A health replacement files a torrent only once its speed probe passed: the slow candidate is
// passed over, and dropped, for the next one that is fast enough.
func TestHealthReplacementPassesOverASlowTorrent(t *testing.T) {
	torrents := []map[string]any{
		torrentItem(1, "Show.S01E01.1080p.WEB.h264-SLOW", 2),
		torrentItem(2, "Show.S01E01.720p.WEB.h264-FAST", 1),
	}
	h, tor, _, key, path := healthTVTorrents(t, torrents, nil)
	calls := withProbe(t, map[string]bool{torrentHash(1): true})
	res, err := h.Season(context.Background(), replaceReq(key, path, true))
	if err != nil {
		t.Fatal(err)
	}
	if res.Replaced[key] != torrentHash(2) {
		t.Fatalf("replaced %v; want the fast one (probes %v)", res.Replaced, *calls)
	}
	if fmt.Sprint(*calls) != fmt.Sprint([]string{torrentHash(1), torrentHash(2)}) {
		t.Errorf("probes %v; want the slow one, then the fast one", *calls)
	}
	if !tor.wasRemoved(torrentHash(1)) {
		t.Error("the slow torrent was kept")
	}
}

// When every torrent probes slow, a dead episode takes the best of them rather than nothing; an
// episode whose release still plays (slow on its own probes) keeps it.
func TestSlowFallbackOnlyForDeadEpisodes(t *testing.T) {
	torrents := []map[string]any{
		torrentItem(1, "Show.S01E01.1080p.WEB.h264-SLOW", 2),
		torrentItem(2, "Show.S01E01.720p.WEB.h264-SLOWER", 1),
	}
	slow := map[string]bool{torrentHash(1): true, torrentHash(2): true}

	h, _, _, key, path := healthTVTorrents(t, torrents, nil)
	withProbe(t, slow)
	res, err := h.Season(context.Background(), replaceReq(key, path, true))
	if err != nil {
		t.Fatal(err)
	}
	if res.Replaced[key] != torrentHash(1) {
		t.Fatalf("a dead episode: replaced %v; want the best slow one", res.Replaced)
	}

	h, _, _, key, path = healthTVTorrents(t, torrents, nil)
	calls := withProbe(t, slow)
	res, err = h.Season(context.Background(), replaceReq(key, path, false))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Replaced) != 0 || strings.ToLower(h.e.registry[key].Hash) != usenetID("inc") {
		t.Fatalf("a live episode: replaced %v by a slow torrent", res.Replaced)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the live stub went: %v", err)
	}
	if len(*calls) != 2 {
		t.Errorf("probes %v; want both candidates", *calls)
	}
	if !res.Offered[key] {
		t.Error("the slow candidates do not count as offered: the job would drop the episode")
	}
}

// UsenetFirst tries the Usenet release before a torrent that ranks above it: no probe is spent.
func TestUsenetFirstForProbeSlowReplacements(t *testing.T) {
	torrents := []map[string]any{torrentItem(1, "Show.S01E01.1080p.WEB.h264-TOR", 2)}
	nntp := []map[string]any{usenetItem("good", "Show.S01E01.720p.WEB.h264-GOOD", 1)}
	h, _, _, key, path := healthTVTorrents(t, torrents, nntp)
	calls := withProbe(t, nil)
	req := replaceReq(key, path, false)
	req.UsenetFirst = true
	res, err := h.Season(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Replaced[key] != usenetID("good") || len(*calls) != 0 {
		t.Fatalf("replaced %v, probes %v; want the Usenet release and no probe", res.Replaced, *calls)
	}

	// Without it the torrent, ranked first, is probed and filed.
	h, _, _, key, path = healthTVTorrents(t, torrents, nntp)
	calls = withProbe(t, nil)
	res, err = h.Season(context.Background(), replaceReq(key, path, false))
	if err != nil {
		t.Fatal(err)
	}
	if res.Replaced[key] != torrentHash(1) || len(*calls) != 1 {
		t.Fatalf("replaced %v, probes %v; want the torrent, probed", res.Replaced, *calls)
	}
}

// healthFilm is the health job's movie engine over torrent candidates, with one filed film.
func healthFilm(t *testing.T, torrents []map[string]any) (*HealthMovies, *fakeTorrents, string, string) {
	t.Helper()
	p := newP12Prowlarr(t, func(ix int, _ map[string][]string) []map[string]any {
		if ix == 2 {
			return torrents
		}
		return nil
	})
	dir := t.TempDir()
	old := filepath.Join(dir, "Film_2020_1080p_abcdef12.mkv")
	os.WriteFile(old, []byte(`{"url":"http://stub/stream?link=abcdef1200000000000000000000000000000000&index=1&play","imdb":"tt1"}`), 0o644)
	e := p12MovieSync(t, p, &scriptedUsenet{names: map[string]string{}, errs: map[string]error{}}, dir)
	tor := &fakeTorrents{files: map[string][]FileStat{}}
	for _, it := range torrents {
		tor.files[it["infoHash"].(string)] = []FileStat{{ID: 1, Path: it["title"].(string) + ".mkv", Length: 8 << 30}}
	}
	e.gostorm = NewGoStormClient(tor, "http://stub")
	h := &HealthMovies{e: e}
	h.index, h.disk = e.buildExistingMovieIndex()
	return h, tor, dir, old
}

var reStubLink = regexp.MustCompile(`link=([a-fA-F0-9]{40})`)

func filmHashes(t *testing.T, dir string) []string {
	t.Helper()
	stubs, _ := filepath.Glob(filepath.Join(dir, "*.mkv"))
	var out []string
	for _, s := range stubs {
		b, _ := os.ReadFile(s)
		if m := reStubLink.FindStringSubmatch(string(b)); len(m) == 2 {
			out = append(out, strings.ToLower(m[1]))
		}
	}
	return out
}

// A film's torrent candidates must pass a probe; a dead film takes the best slow one when none
// does, a film whose release still plays keeps it, and the slow ones are not left added.
func TestFilmProbeGate(t *testing.T) {
	torrents := []map[string]any{
		torrentItem(1, "Film.2020.1080p.BluRay.x264-SLOW", 8),
		torrentItem(2, "Film.2020.1080p.WEB-DL.x264-FAST", 7),
		torrentItem(3, "Film.2020.1080p.WEB-DL.x264-SLOWER", 6),
	}
	h, tor, dir, _ := healthFilm(t, torrents)
	withProbe(t, map[string]bool{torrentHash(1): true})
	res, err := h.Film(context.Background(), FilmRequest{IMDB: "tt1", Replace: true, DubAllowed: true})
	if err != nil || !res.Replaced {
		t.Fatalf("not replaced: %+v %v", res, err)
	}
	if got := filmHashes(t, dir); len(got) != 1 || got[0] != torrentHash(2) {
		t.Fatalf("filed %v; want the fast one", got)
	}
	if !tor.wasRemoved(torrentHash(1)) {
		t.Error("the slow torrent held for the fallback was kept")
	}

	all := map[string]bool{torrentHash(1): true, torrentHash(2): true, torrentHash(3): true}
	h, tor, dir, _ = healthFilm(t, torrents)
	withProbe(t, all)
	res, err = h.Film(context.Background(), FilmRequest{IMDB: "tt1", Replace: true, DubAllowed: true})
	if err != nil || !res.Replaced {
		t.Fatalf("a dead film with only slow candidates: %+v %v", res, err)
	}
	if got := filmHashes(t, dir); len(got) != 1 || got[0] != torrentHash(1) {
		t.Fatalf("filed %v; want the best slow one", got)
	}
	if !tor.wasRemoved(torrentHash(2)) || !tor.wasRemoved(torrentHash(3)) || tor.wasRemoved(torrentHash(1)) {
		t.Errorf("removed %v; want the slow ones not filed", tor.removed)
	}

	h, tor, dir, old := healthFilm(t, torrents)
	withProbe(t, all)
	res, err = h.Film(context.Background(), FilmRequest{IMDB: "tt1", Replace: true})
	if err != nil || res.Replaced {
		t.Fatalf("a live film with only slow candidates was replaced: %+v %v", res, err)
	}
	if _, err := os.Stat(old); err != nil {
		t.Errorf("the live stub went: %v", err)
	}
	if !tor.wasRemoved(torrentHash(1)) || !res.Offered {
		t.Errorf("removed %v, offered %v; want the held one removed and the search offered", tor.removed, res.Offered)
	}
	_ = dir
}

// The syncs probe a torrent before they file it too: a slow one is passed over for the next
// candidate, and an absent episode takes the best slow one when every candidate is slow.
func TestSyncFilesOnlyAFastTorrent(t *testing.T) {
	items := []map[string]any{
		torrentItem(1, "Show.S01E01.1080p.WEB.h264-SLOW", 2),
		torrentItem(2, "Show.S01E01.720p.WEB.h264-FAST", 1),
	}
	files := map[string][]FileStat{
		torrentHash(1): episodeFiles("Show.S01E%02d.1080p.WEB.h264-SLOW.mkv", 1),
		torrentHash(2): episodeFiles("Show.S01E%02d.720p.WEB.h264-FAST.mkv", 1),
	}
	show := tmdb.TVShow{ID: 1, Name: "Show", FirstAirDate: "2020-01-01"}
	key := library.EpisodeKey("Show", "2020-01-01", 1, 1)

	e, _, _ := langShowEngine(t, items, files)
	e.weights.Res720p = 100
	calls := withProbe(t, map[string]bool{torrentHash(1): true})
	e.processShow(context.Background(), show, 1)
	if got := strings.ToLower(e.registry[key].Hash); got != torrentHash(2) {
		t.Fatalf("filed %q (probes %v); want the fast one", got, *calls)
	}

	e, _, _ = langShowEngine(t, items, files)
	e.weights.Res720p = 100
	calls = withProbe(t, map[string]bool{torrentHash(1): true, torrentHash(2): true})
	e.processShow(context.Background(), show, 1)
	if got := strings.ToLower(e.registry[key].Hash); got != torrentHash(1) {
		t.Fatalf("every candidate slow: filed %q (probes %v); want the best slow one", got, *calls)
	}
	if len(*calls) != 2 {
		t.Errorf("probes %v; want each candidate once, none for the fallback", *calls)
	}
}

// A season pack is probed once, not once per episode it files.
func TestPackProbedOnce(t *testing.T) {
	items := []map[string]any{torrentItem(1, "Show.S01.1080p.WEB.h264-GRP", 16)}
	files := map[string][]FileStat{
		torrentHash(1): episodeFiles("Show.S01E%02d.1080p.WEB.h264-GRP.mkv", 1, 2, 3, 4, 5, 6, 7, 8),
	}
	e, _, _ := langShowEngine(t, items, files)
	calls := withProbe(t, nil)
	e.processShow(context.Background(), tmdb.TVShow{ID: 1, Name: "Show", FirstAirDate: "2020-01-01"}, 1)
	filed := 0
	for _, ent := range e.registry {
		if strings.EqualFold(ent.Hash, torrentHash(1)) {
			filed++
		}
	}
	if filed != 8 || len(*calls) != 1 {
		t.Fatalf("%d episodes filed with %d probes (%v); want 8 with one", filed, len(*calls), *calls)
	}
}

// The movie sync never swaps a film that plays for a torrent its probe found slow; an absent
// film takes the best slow one.
func TestMovieSyncProbeGate(t *testing.T) {
	torrents := []map[string]any{
		torrentItem(1, "Film.2020.1080p.BluRay.x264-SLOW", 8),
		torrentItem(2, "Film.2020.1080p.WEB-DL.x264-SLOWER", 7),
	}
	all := map[string]bool{torrentHash(1): true, torrentHash(2): true}

	h, _, dir, old := healthFilm(t, torrents)
	withProbe(t, all)
	if h.e.evaluateTitle(context.Background(), "tt1", "Film", "2020", 2020, movieFile{path: old, hash: "abcdef12"}, map[string]bool{}) {
		t.Fatal("a film that plays was upgraded to a slow torrent")
	}
	if got := filmHashes(t, dir); len(got) != 1 || !strings.HasPrefix(got[0], "abcdef12") {
		t.Fatalf("stubs %v; want the old one alone", got)
	}

	h, _, dir, old = healthFilm(t, torrents)
	os.Remove(old)
	withProbe(t, all)
	if !h.e.evaluateTitle(context.Background(), "tt1", "Film", "2020", 2020, movieFile{}, map[string]bool{}) {
		t.Fatal("an absent film with only slow candidates got nothing")
	}
	if got := filmHashes(t, dir); len(got) != 1 || got[0] != torrentHash(1) {
		t.Fatalf("filed %v; want the best slow one", got)
	}
}

// The incident's shape, a season pack its probe finds slow: the sync files the fast single of
// the one episode it covers and the slow pack only for the episodes nothing else serves, with
// one probe for the pack and none for the fallback. The pack is not left added in between.
func TestSlowPackSync(t *testing.T) {
	items := []map[string]any{
		torrentItem(1, "Show.S01.1080p.WEB.h264-SLOW", 16),
		torrentItem(2, "Show.S01E01.720p.WEB.h264-FAST", 1),
	}
	files := map[string][]FileStat{
		torrentHash(1): episodeFiles("Show.S01E%02d.1080p.WEB.h264-SLOW.mkv", 1, 2, 3, 4, 5, 6, 7, 8),
		torrentHash(2): episodeFiles("Show.S01E%02d.720p.WEB.h264-FAST.mkv", 1),
	}
	e, _, _ := langShowEngine(t, items, files)
	e.weights.Res720p = 100
	calls := withProbe(t, map[string]bool{torrentHash(1): true})
	e.processShow(context.Background(), tmdb.TVShow{ID: 1, Name: "Show", FirstAirDate: "2020-01-01"}, 1)
	for ep := 1; ep <= 8; ep++ {
		want := torrentHash(1)
		if ep == 1 {
			want = torrentHash(2)
		}
		if got := strings.ToLower(e.registry[library.EpisodeKey("Show", "2020-01-01", 1, ep)].Hash); got != want {
			t.Errorf("E%02d filed from %q; want %q", ep, got, want)
		}
	}
	if fmt.Sprint(*calls) != fmt.Sprint([]string{torrentHash(1), torrentHash(2)}) {
		t.Errorf("probes %v; want the pack once, then the single", *calls)
	}
}

// A health pass never swaps a live episode for a season pack its probe found slow.
func TestSlowPackHealthKeepsLiveEpisode(t *testing.T) {
	torrents := []map[string]any{torrentItem(1, "Show.S01.1080p.WEB.h264-SLOW", 16)}
	h, tor, _, key, path := healthTVTorrents(t, torrents, nil)
	tor.files[torrentHash(1)] = episodeFiles("Show.S01E%02d.1080p.WEB.h264-SLOW.mkv", 1, 2, 3)
	calls := withProbe(t, map[string]bool{torrentHash(1): true})
	res, err := h.Season(context.Background(), replaceReq(key, path, false))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Replaced) != 0 || strings.ToLower(h.e.registry[key].Hash) != usenetID("inc") {
		t.Fatalf("replaced %v: E01 is %s", res.Replaced, h.e.registry[key].Hash)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the live stub went: %v", err)
	}
	if len(*calls) != 1 {
		t.Errorf("probes %v; want the pack once", *calls)
	}
}
