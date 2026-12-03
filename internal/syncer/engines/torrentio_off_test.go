package engines

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/time/rate"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/catalog/torrentio"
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

var twoSeasons = &tmdb.TVDetail{NumberOfSeasons: 2, Seasons: []tmdb.Season{
	{SeasonNumber: 1, EpisodeCount: 3},
	{SeasonNumber: 2, EpisodeCount: 1},
}}

// The TV sync with Torrentio off leaves the seasons Prowlarr did not cover unsearched, as after
// a 429, so nothing reads them as searched and condemns their episodes.
func TestTorrentioOffLeavesSeasonsUnsearched(t *testing.T) {
	e := &TVGoEngine{
		torrentio: torrentio.NewClient("", torrentioOptions),
		limiter:   rate.NewLimiter(rate.Inf, 1),
		logger:    log.New(io.Discard, "", 0),
	}
	_, searched := e.getStreams(context.Background(), "tt1", 0, 1, "Show", twoSeasons, usenetGate{})
	for _, s := range []int{1, 2} {
		if searched[s].Complete {
			t.Errorf("season %d reads as searched with Torrentio off", s)
		}
	}
}
