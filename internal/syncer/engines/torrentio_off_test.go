package engines

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/time/rate"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/catalog/torrentio"
	"tiramisu/internal/config"
)

// With Prowlarr off and torrentio_url empty, a film search asks nobody. A flagged title must
// keep its stub and stay out of the negative caches: an empty answer would condemn it.
func TestNoTorrentIndexerCondemnsNothing(t *testing.T) {
	stub := filepath.Join(t.TempDir(), "Film_2020_1080p_abcdef12.mkv")
	if err := os.WriteFile(stub, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e := &MovieGoEngine{
		torrentio:      torrentio.NewClient("", torrentioOptions),
		logger:         log.New(io.Discard, "", 0),
		noStreamsCache: map[string]CacheEntry{},
		recheckCache:   map[string]CacheEntry{},
		addFailCache:   map[string]CacheEntry{},
		deadTitles:     map[string]bool{"tt1": true},
	}
	if e.evaluateTitle(context.Background(), "tt1", "Film", "2020", 2020, movieFile{path: stub, hash: "abcdef12"}, nil) {
		t.Fatal("a search that asked nobody created something")
	}
	if _, err := os.Stat(stub); err != nil {
		t.Errorf("the dead stub was removed: %v", err)
	}
	if len(e.noStreamsCache)+len(e.recheckCache)+len(e.addFailCache) != 0 {
		t.Errorf("caches written: no streams %v, recheck %v, add fail %v", e.noStreamsCache, e.recheckCache, e.addFailCache)
	}
	if !e.deadTitles["tt1"] {
		t.Error("the title lost its dead flag without a search")
	}
}

// A film search with Torrentio off and no Prowlarr answers from Usenet alone, complete when
// the indexer answered.
func TestFilmSearchWithTorrentioOffIsUsenetOnly(t *testing.T) {
	withIndexer(t, &fakeIndexer{answer: func(q map[string]string) ([]string, int) {
		return []string{"Film.2020.1080p.BluRay.x264-GRP"}, 0
	}})
	w := config.DefaultMovieWeights()
	w.Min1080pGB = 1 // the fake indexer lists every release at 2 GB
	s := NewMovieSearcher(SearchConfig{StateDir: t.TempDir(), Logger: log.New(io.Discard, "", 0), MovieWeights: w})
	out, err := s.Search(context.Background(), "tt1", "Film", 2020)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Complete {
		t.Error("the indexer answered: the search is complete")
	}
	if _, ok := out.RawBy["torrentio"]; ok {
		t.Errorf("raw_by names Torrentio: %v", out.RawBy)
	}
	if out.RawBy["nzbgeek"] != 1 || len(out.Candidates) != 1 {
		t.Errorf("want the indexer's release, got raw_by %v and %d candidates", out.RawBy, len(out.Candidates))
	}
}

// A show search with Torrentio off sends no torrent request, and each season is complete when
// the indexer answered for it rather than incomplete for good.
func TestShowSearchWithTorrentioOffIsUsenetOnly(t *testing.T) {
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/tv/1"):
			w.Write([]byte(`{"id":1,"name":"Show","first_air_date":"2020-01-01","number_of_seasons":1,
				"seasons":[{"season_number":1,"episode_count":2,"air_date":"2020-01-01"}]}`))
		case strings.HasSuffix(r.URL.Path, "/tv/1/external_ids"):
			w.Write([]byte(`{"tvdb_id":99}`))
		case strings.HasSuffix(r.URL.Path, "/tv/1/alternative_titles"):
			w.Write([]byte(`{"results":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(tmdbSrv.Close)
	old := tmdb.SetBaseURLForTest(tmdbSrv.URL)
	t.Cleanup(func() { tmdb.SetBaseURLForTest(old) })

	withIndexer(t, &fakeIndexer{answer: func(q map[string]string) ([]string, int) {
		if q["t"] != "tvsearch" {
			return nil, 0
		}
		return []string{"Show.S01E01.1080p.WEB.h264-GRP", "Show.S01E02.1080p.WEB.h264-GRP"}, 0
	}})
	s := NewShowSearcher(SearchConfig{TMDBAPIKey: "k", StateDir: t.TempDir(), Logger: log.New(io.Discard, "", 0), TVWeights: config.DefaultTVWeights()})
	s.engine.limiter = rate.NewLimiter(rate.Inf, 1)
	out, err := s.Search(context.Background(), "tt1", 1)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Complete || !out.Seasons[1].Complete {
		t.Errorf("the indexer answered for season 1: want complete, got %v and %+v", out.Complete, out.Seasons[1])
	}
	if len(out.Candidates) != 2 {
		t.Errorf("want the indexer's two episodes, got %d candidates", len(out.Candidates))
	}
}

// The TV sync with Torrentio off leaves the seasons Prowlarr did not cover unsearched, as after
// a 429, so nothing reads them as searched and condemns their episodes.
func TestTorrentioOffLeavesSeasonsUnsearched(t *testing.T) {
	e := &TVGoEngine{
		torrentio: torrentio.NewClient("", torrentioOptions),
		limiter:   rate.NewLimiter(rate.Inf, 1),
		logger:    log.New(io.Discard, "", 0),
	}
	_, searched := e.getStreams(context.Background(), "tt1", 1, "Show", twoSeasons, nil)
	for _, s := range []int{1, 2} {
		if searched[s].Complete {
			t.Errorf("season %d reads as searched with Torrentio off", s)
		}
	}
}
