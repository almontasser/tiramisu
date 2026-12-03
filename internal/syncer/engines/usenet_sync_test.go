package engines

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/catalog/torrentio"
	"tiramisu/internal/config"
	"tiramisu/internal/easynews"
)

// noTorrents is an engine with no torrent at all: every release the tests file is a Usenet one.
type noTorrents struct{}

func (noTorrents) Add(context.Context, string, string) (string, bool, error) {
	return "", false, errors.New("no torrents here")
}
func (noTorrents) AddTorrentFile(context.Context, []byte, string) (string, error) {
	return "", errors.New("no torrents here")
}
func (noTorrents) Info(context.Context, string) (*TorrentStats, error) {
	return nil, errors.New("no torrents here")
}
func (noTorrents) Remove(context.Context, string) error       { return nil }
func (noTorrents) Refs(context.Context) ([]TorrentRef, error) { return nil, nil }
func (noTorrents) Hydrated(context.Context) ([]string, error) { return nil, nil }

// fakePost is one Easynews post: its hash is "post<n>", n its place in the list.
type fakePost struct {
	name string
	size int64
	gone bool // reads answer 404, as for a post taken down
}

// postID is the id Tiramisu files the n-th fake post under.
func postID(n int) string { return easynews.Item{Hash: fmt.Sprintf("post%d", n)}.ID() }

// withEasynewsPost makes a fake Easynews the active service, with one post.
func withEasynewsPost(t *testing.T, name string, size int64) *atomic.Int32 {
	return withEasynewsPosts(t, fakePost{name: name, size: size})
}

// withEasynewsPosts makes a fake Easynews the active service: every video search lists posts,
// and any range of a post not gone reads as zeros. It returns the searches made.
func withEasynewsPosts(t *testing.T, posts ...fakePost) *atomic.Int32 {
	return withEasynewsPostsAt(t, "", posts...)
}

// withEasynewsPostsAt is withEasynewsPosts with the posts' download server at down, when set.
func withEasynewsPostsAt(t *testing.T, down string, posts ...fakePost) *atomic.Int32 {
	t.Helper()
	var searches atomic.Int32
	var base string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/2.0/search/solr-search") {
			searches.Add(1)
			var data []string
			for i, p := range posts {
				data = append(data, fmt.Sprintf(`{"0":"post%d","10":%q,"11":"mkv","rawSize":%d,"type":"VIDEO"}`, i, p.name, p.size))
			}
			fmt.Fprintf(w, `{"downURL":%q,"dlFarm":"f","dlPort":"1","data":[%s]}`, base, strings.Join(data, ","))
			return
		}
		size := int64(0)
		for i, p := range posts {
			if strings.Contains(r.URL.Path, fmt.Sprintf("/post%d.mkv/", i)) {
				if p.gone {
					http.NotFound(w, r)
					return
				}
				size = p.size
			}
		}
		var a, b int64
		fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &a, &b)
		if size == 0 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", a, b, size))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(make([]byte, b-a+1))
	}))
	t.Cleanup(srv.Close)
	base = srv.URL
	if down != "" {
		base = down
	}
	old := easynews.SetMembersURLForTest(srv.URL)
	t.Cleanup(func() { easynews.SetMembersURLForTest(old) })
	t.Setenv("EASYNEWS_USERNAME", "u")
	t.Setenv("EASYNEWS_PASSWORD", "p")
	sv, err := easynews.Start(t.TempDir(), easynews.ClientFromEnv(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	oldActive := easynews.Active
	easynews.Active = sv
	t.Cleanup(func() { easynews.Active = oldActive })
	return &searches
}

// usenetMovieEngine is the movie sync with Torrentio off and no Prowlarr, filing into dir.
func usenetMovieEngine(t *testing.T, dir string) *MovieGoEngine {
	e := NewMovieSearcher(SearchConfig{StateDir: t.TempDir(), Logger: log.New(io.Discard, "", 0), MovieWeights: config.DefaultMovieWeights()}).engine
	e.torrentio = torrentio.NewClient("", torrentioOptions)
	e.gostorm = NewGoStormClient(WithEasynews(noTorrents{}), "http://stub")
	e.moviesDir = dir
	e.noStreamsCache, e.recheckCache, e.addFailCache, e.noMKVCache = map[string]CacheEntry{}, map[string]CacheEntry{}, map[string]CacheEntry{}, map[string]CacheEntry{}
	e.deadTitles = map[string]bool{}
	return e
}

// With no torrent indexer, the movie sync files a film the library lacks from Usenet, and the
// next run neither searches nor files it again: the stub carries the IMDb id and the hash.
func TestMovieSyncFilesAMissingFilmFromUsenet(t *testing.T) {
	searches := withEasynewsPost(t, "Film.2020.1080p.BluRay.x264-GRP", 6<<30)
	dir := t.TempDir()
	e := usenetMovieEngine(t, dir)

	if !e.evaluateTitle(context.Background(), "tt1", "Film", "2020", 2020, movieFile{}, map[string]bool{}) {
		t.Fatal("the film was not filed")
	}
	stubs, _ := filepath.Glob(filepath.Join(dir, "*.mkv"))
	if len(stubs) != 1 {
		t.Fatalf("want one stub, got %v", stubs)
	}
	data, _ := os.ReadFile(stubs[0])
	id := postID(0)
	if !strings.Contains(string(data), "link="+id) || !strings.HasSuffix(stubs[0], "_"+id[len(id)-8:]+".mkv") {
		t.Errorf("stub %s does not point at the post %s: %s", filepath.Base(stubs[0]), id, data)
	}
	if !easynews.Active.Kept(id) {
		t.Error("the post was not filed with the Easynews service")
	}

	// The next run: the index finds the stub, so the film is in the library and alive.
	index, disk := e.buildExistingMovieIndex()
	before := searches.Load()
	if e.evaluateTitle(context.Background(), "tt1", "Film", "2020", 2020, index["tt1"], disk) {
		t.Error("a film already filed was filed again")
	}
	if searches.Load() != before {
		t.Error("a film the library holds alive was searched on Usenet")
	}
}

// A dead stub is searched on Usenet, but a Usenet search alone never removes it: it is partial.
func TestUsenetSearchNeverCondemnsADeadFilm(t *testing.T) {
	withEasynewsPost(t, "Another.Film.1999.1080p.BluRay.x264-GRP", 6<<30) // not this film
	dir := t.TempDir()
	stub := filepath.Join(dir, "Film_2020_1080p_abcdef12.mkv")
	if err := os.WriteFile(stub, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e := usenetMovieEngine(t, dir)
	e.deadTitles["tt1"] = true
	if e.evaluateTitle(context.Background(), "tt1", "Film", "2020", 2020, movieFile{path: stub, hash: "abcdef12"}, map[string]bool{}) {
		t.Fatal("nothing matching the film should be filed")
	}
	if _, err := os.Stat(stub); err != nil {
		t.Errorf("the dead stub was removed on a Usenet search alone: %v", err)
	}
}

// A Usenet search that failed and found nothing caches nothing: a resting indexer must not hide
// every film for a day.
func TestFailedUsenetSearchCachesNothing(t *testing.T) {
	withIndexer(t, &fakeIndexer{answer: func(map[string]string) ([]string, int) { return nil, http.StatusServiceUnavailable }})
	e := usenetMovieEngine(t, t.TempDir())
	if e.evaluateTitle(context.Background(), "tt1", "Film", "2020", 2020, movieFile{}, map[string]bool{}) {
		t.Fatal("nothing should be filed")
	}
	if len(e.noStreamsCache)+len(e.recheckCache) != 0 {
		t.Errorf("caches written after a failed search: %v %v", e.noStreamsCache, e.recheckCache)
	}
}

// Easynews and NZBGeek both answering with nothing, with no torrent indexer set up, is a whole
// answer: the film rests a day in the no-streams cache instead of being searched every run.
func TestEmptyUsenetAnswerRestsTheFilm(t *testing.T) {
	withIndexer(t, &fakeIndexer{answer: func(map[string]string) ([]string, int) { return nil, 0 }})
	e := usenetMovieEngine(t, t.TempDir())
	if e.evaluateTitle(context.Background(), "tt1", "Film", "2020", 2020, movieFile{}, map[string]bool{}) {
		t.Fatal("nothing should be filed")
	}
	if _, ok := e.noStreamsCache["tt1"]; !ok {
		t.Errorf("an empty answer from every source was not cached: %v", e.noStreamsCache)
	}
}

// A Usenet release Tiramisu refuses is cached for 12 h and the next one is tried, with no cap,
// as Sonarr's grab loop does.
func TestRefusedUsenetReleasesAreCachedAndPassed(t *testing.T) {
	posts := []fakePost{
		{name: "Film.2020.1080p.BluRay.x264-AAA", size: 6 << 30, gone: true},
		{name: "Film.2020.1080p.BluRay.x264-BBB", size: 6 << 30, gone: true},
		{name: "Film.2020.1080p.BluRay.x264-CCC", size: 6 << 30, gone: true},
		{name: "Film.2020.1080p.BluRay.x264-DDD", size: 6 << 30, gone: true},
		{name: "Film.2020.1080p.BluRay.x264-EEE", size: 6 << 30},
	}
	withEasynewsPosts(t, posts...)
	dir := t.TempDir()
	e := usenetMovieEngine(t, dir)
	if !e.evaluateTitle(context.Background(), "tt1", "Film", "2020", 2020, movieFile{}, map[string]bool{}) {
		t.Fatal("the playable release was not filed")
	}
	if len(e.noMKVCache) != 4 {
		t.Errorf("want the 4 refused releases cached, got %v", e.noMKVCache)
	}
	for id, c := range e.noMKVCache {
		if c.Reason != "usenet_refused" {
			t.Errorf("%s cached as %q", id, c.Reason)
		}
	}
	stubs, _ := filepath.Glob(filepath.Join(dir, "*.mkv"))
	if len(stubs) != 1 {
		t.Fatalf("want one stub, got %v", stubs)
	}
	if data, _ := os.ReadFile(stubs[0]); !strings.Contains(string(data), "link="+postID(4)) {
		t.Errorf("want the EEE post filed: %s", data)
	}
}

// Usenet unavailable (here the members site down for reads) stops the Usenet tries for the
// film: no other release is tried, and none is cached as refused.
func TestUnavailableUsenetStopsTheTries(t *testing.T) {
	withEasynewsPostsAt(t, "http://127.0.0.1:1", // the search answers; reads fail to connect
		fakePost{name: "Film.2020.1080p.BluRay.x264-AAA", size: 6 << 30},
		fakePost{name: "Film.2020.1080p.BluRay.x264-BBB", size: 6 << 30})
	e := usenetMovieEngine(t, t.TempDir())
	var logs strings.Builder
	e.logger = log.New(&logs, "", 0)
	if e.evaluateTitle(context.Background(), "tt1", "Film", "2020", 2020, movieFile{}, map[string]bool{}) {
		t.Fatal("nothing can be filed")
	}
	if len(e.noMKVCache) != 0 {
		t.Errorf("releases cached as refused while Usenet was down: %v", e.noMKVCache)
	}
	if n := strings.Count(logs.String(), "Usenet unavailable"); n != 1 {
		t.Errorf("want one Usenet try, got %d:\n%s", n, logs.String())
	}
}

// A dead stub is replaced by a Usenet release, and the old stub goes once the new one exists.
func TestDeadFilmIsReplacedFromUsenet(t *testing.T) {
	withEasynewsPost(t, "Film.2020.1080p.BluRay.x264-GRP", 6<<30)
	dir := t.TempDir()
	old := filepath.Join(dir, "Film_2020_1080p_abcdef12.mkv")
	if err := os.WriteFile(old, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e := usenetMovieEngine(t, dir)
	e.deadTitles["tt1"] = true
	if !e.evaluateTitle(context.Background(), "tt1", "Film", "2020", 2020, movieFile{path: old, hash: "abcdef12"}, map[string]bool{}) {
		t.Fatal("the dead film was not replaced")
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("the dead stub is still there: %v", err)
	}
	stubs, _ := filepath.Glob(filepath.Join(dir, "*.mkv"))
	if len(stubs) != 1 || e.deadTitles["tt1"] {
		t.Errorf("want one live stub and no dead flag, got %v, dead=%v", stubs, e.deadTitles["tt1"])
	}
}

func TestUsenetRefusedIsAboutTheRelease(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{errors.New("usenet: the NZB holds 2 RAR sets, not one (a pack)"), true},
		{context.Canceled, false},
		{fmt.Errorf("nzbgeek: %w", errors.New("x")), true},
	} {
		if got := usenetRefused(tc.err); got != tc.want {
			t.Errorf("usenetRefused(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// The TV sync asks Easynews only for seasons with aired episodes missing or dead, as Sonarr's
// missing search does: a complete season sends no search.
func TestTVSyncSearchesEasynewsOnlyForMissingEpisodes(t *testing.T) {
	searches := withEasynewsPost(t, "Show.S02E02.1080p.WEB.h264-GRP", 2<<30)
	e := &TVGoEngine{
		logger:          log.New(io.Discard, "", 0),
		registry:        map[string]TVEpisodeEntry{},
		deadEpisodeKeys: map[string]bool{},
		knownTitles:     map[int][]string{1: {"Show"}},
		easynewsOn:      true,
	}
	details := &tmdb.TVDetail{
		Name:         "Show",
		FirstAirDate: "2020-01-01",
		Seasons: []tmdb.Season{
			{SeasonNumber: 1, EpisodeCount: 2, AirDate: "2020-01-01"},
			{SeasonNumber: 2, EpisodeCount: 2, AirDate: "2021-01-01"},
		},
	}
	for _, k := range [][2]int{{1, 1}, {1, 2}, {2, 1}} {
		e.registry[e.episodeKey("Show", details.FirstAirDate, k[0], k[1])] = TVEpisodeEntry{}
	}
	ctx := context.Background()

	if got := e.easynewsFocus(ctx, 1, "Show", details, []int{1}, map[int]bool{}); got != nil || searches.Load() != 0 {
		t.Fatalf("a complete season was searched: %d searches, %v", searches.Load(), got)
	}
	got := e.easynewsFocus(ctx, 1, "Show", details, []int{1, 2}, map[int]bool{})
	if searches.Load() == 0 || len(got) != 1 || firstLine(got[0].Title) != "Show.S02E02.1080p.WEB.h264-GRP" {
		t.Errorf("S02E02 is missing: want its post, got %d searches and %v", searches.Load(), got)
	}
}

// The movie sync's filings of 3 December 2026: two CAM rips and a Wacken concert for the film
// Behemoth. None is filed now; the WEB-DL beside the CAM is.
func TestMovieSyncRefusesCamsAndOtherTitles(t *testing.T) {
	withEasynewsPosts(t,
		fakePost{name: "Paper.Tiger.2026.1080p.CAM.H264-CinemaCity", size: 5 << 30},
		fakePost{name: "Paper.Tiger.2026.1080p.WEB-DL.DDP5.1.H.264-GRP", size: 4 << 30})
	dir := t.TempDir()
	e := usenetMovieEngine(t, dir)
	if !e.evaluateTitle(context.Background(), "tt1", "Paper Tiger", "2026", 2026, movieFile{}, map[string]bool{}) {
		t.Fatal("the WEB-DL was not filed")
	}
	stubs, _ := filepath.Glob(filepath.Join(dir, "*.mkv"))
	if len(stubs) != 1 {
		t.Fatalf("want one stub, got %v", stubs)
	}
	if data, _ := os.ReadFile(stubs[0]); !strings.Contains(string(data), "link="+postID(1)) {
		t.Errorf("want the WEB-DL filed, not the CAM: %s", data)
	}

	for _, name := range []string{
		"Josephine 2026 1080p HC CAM x264-NLSubs-SJK",
		"misthytmin_x_nergal_(perform_behemoths_sventevith)-live_at_wacken_open_air_(2026)-ddc-1080p-h264-2026-srp",
	} {
		withEasynewsPost(t, name, 5<<30)
		dir := t.TempDir()
		e := usenetMovieEngine(t, dir)
		title := "Josephine"
		if strings.Contains(name, "wacken") {
			title = "Behemoth"
		}
		if e.evaluateTitle(context.Background(), "tt2", title, "2026", 2026, movieFile{}, map[string]bool{}) {
			t.Errorf("%s was filed for %s", name, title)
		}
	}
}
