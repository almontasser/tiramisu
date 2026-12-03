package engines

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"tiramisu/internal/catalog/mediaserver"
	"tiramisu/internal/catalog/tmdb"
)

// The feed (P12c) files the absent, aired episodes of library shows found in the indexers'
// recent releases, matched by TVDB id; it never replaces an episode on disk, files nothing not
// yet aired, and skips the shows the library does not hold.
func TestFeedFilesAbsentAiredEpisodesOnly(t *testing.T) {
	now := time.Now().UTC()
	feed := []map[string]any{}
	add := func(guid, title string, tvdb int, age time.Duration) {
		it := usenetItem(guid, title, 2)
		it["tvdbId"] = tvdb
		it["publishDate"] = now.Add(-age).Format(time.RFC3339)
		feed = append(feed, it)
	}
	add("f3", "Show.S01E03.1080p.WEB.h264-GRP", 77, time.Minute)
	add("f2", "Show.S01E02.2160p.WEB.h265-GRP", 77, 2*time.Minute) // on disk: never an upgrade
	add("f9", "Show.S01E09.1080p.WEB.h264-GRP", 77, 3*time.Minute) // not aired
	add("fx", "Unknown.S01E01.1080p.WEB.h264-GRP", 99, 4*time.Minute)
	queries := 0
	p := newP12Prowlarr(t, func(ix int, q map[string][]string) []map[string]any {
		if ix != 1 || q["query"][0] != "" || q["categories"][0] != "5000" {
			return nil
		}
		queries++
		return feed
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/find/77":
			fmt.Fprint(w, `{"tv_results":[{"id":1,"name":"Show","first_air_date":"2020-01-01","original_language":"en"}]}`)
		case "/find/99":
			fmt.Fprint(w, `{"tv_results":[]}`)
		case "/tv/1/external_ids":
			fmt.Fprint(w, `{"imdb_id":"tt1","tvdb_id":77}`)
		case "/tv/1":
			fmt.Fprint(w, `{"id":1,"name":"Show","first_air_date":"2020-01-01","number_of_seasons":1,"episode_run_time":[45],
				"seasons":[{"season_number":1,"episode_count":8}],"next_episode_to_air":{"season_number":1,"episode_number":5}}`)
		case "/tv/1/alternative_titles":
			fmt.Fprint(w, `{"results":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	old := tmdb.SetBaseURLForTest(srv.URL)
	defer tmdb.SetBaseURLForTest(old)

	names := map[string]string{}
	for _, it := range feed {
		names[usenetID(it["guid"].(string))] = it["title"].(string)
	}
	store := &scriptedUsenet{names: names, errs: map[string]error{}}
	e := p12TVSync(t, p)
	e.tmdb = tmdb.NewClient("k")
	e.tvDir = t.TempDir()
	e.mediasrv = mediaserver.New("plex", "", "")
	e.gostorm = NewGoStormClient(WithUsenet(p12NoTorrents{}, store), "http://stub")
	show := filepath.Join(e.tvDir, "Show (2020)", "Season.01")
	os.MkdirAll(show, 0o755)
	for ep := 1; ep <= 2; ep++ {
		path := filepath.Join(show, fmt.Sprintf("Show_S01E%02d_aaaaaaaa.mkv", ep))
		os.WriteFile(path, []byte(`{}`), 0o644)
		e.registry[e.episodeKey("Show", "2020-01-01", 1, ep)] = TVEpisodeEntry{FilePath: path, QualityScore: 1, Source: "single"}
	}

	if err := e.runFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.tries) != 1 || store.tries[0] != usenetID("f3") {
		t.Fatalf("filed %v; want S01E03 alone", store.tries)
	}
	if _, ok := e.registry[e.episodeKey("Show", "2020-01-01", 1, 3)]; !ok {
		t.Fatal("S01E03 is not registered")
	}
	stubs, _ := filepath.Glob(filepath.Join(show, "*.mkv"))
	if len(stubs) != 3 {
		t.Errorf("stubs %v", stubs)
	}
	if e.registry[e.episodeKey("Show", "2020-01-01", 1, 2)].QualityScore != 1 {
		t.Error("the feed replaced an episode on disk")
	}

	// The next pass reads from the mark: the first page holds it, so nothing more is paged,
	// and nothing is filed twice.
	store.tries = nil
	if err := e.runFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.tries) != 0 || queries != 2 {
		t.Errorf("second pass: tries %v, %d feed queries", store.tries, queries)
	}
	if m := e.loadFeedMarks()[1]; m.GUID != "f3" {
		t.Errorf("mark %+v; want the newest release, f3", m)
	}
}

// A release without a TVDB id is matched by name, which must be the show's exactly, years
// aside; a spin-off is not the show.
func TestFeedMatchesByNameExactly(t *testing.T) {
	e := p12TVEngine()
	e.tvDir = t.TempDir()
	path := filepath.Join(e.tvDir, "All American (2018)", "Season.08", "All_American_S08E01_aaaaaaaa.mkv")
	e.registry["allamerican2018_s08e01"] = TVEpisodeEntry{FilePath: path}
	folders := e.feedFolders()
	want := tmdb.TVShow{ID: 5, Name: "All American"}
	e.feedFolderShows.Store(filepath.Dir(filepath.Dir(path)), want)
	if got, ok := e.feedShow(context.Background(), usenetStream("All.American.S08E03.1080p.WEB.h264-GRP", 1, false), folders); !ok || got.ID != 5 {
		t.Errorf("All American S08E03: %v %v", got, ok)
	}
	if _, ok := e.feedShow(context.Background(), usenetStream("All.American.Homecoming.S01E03.1080p.WEB.h264-GRP", 1, false), folders); ok {
		t.Error("the spin-off matched All American")
	}
}
