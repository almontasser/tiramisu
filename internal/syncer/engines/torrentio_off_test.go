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
	"tiramisu/internal/metadb"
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

// The TV sync with Torrentio and Prowlarr both off asks nobody: no season reads as searched, so
// nothing condemns their episodes.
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

func showDetails(seasons ...tmdb.Season) *tmdb.TVDetail {
	return &tmdb.TVDetail{Name: "Show", FirstAirDate: "2020-01-01", NumberOfSeasons: len(seasons), Seasons: seasons}
}

// With Torrentio off, Prowlarr is the only source: a season with aired episodes that it answered
// in full and that no release names was searched and has nothing, as Torrentio's empty answer
// meant. RawSeen stays false, so the reaper keeps a dead pack on it.
func TestTorrentioOffEmptySeasonReadsSearched(t *testing.T) {
	p := newP12Prowlarr(t, nil) // every indexer answers, with nothing
	e := p12TVSync(t, p)
	details := showDetails(tmdb.Season{SeasonNumber: 1, EpisodeCount: 3}, tmdb.Season{SeasonNumber: 2, EpisodeCount: 1})
	_, searched := e.getStreams(context.Background(), "tt1", 77, 1, "Show", details, usenetGate{}, 1, 2)
	for _, s := range []int{1, 2} {
		if st := searched[s]; !st.Complete || st.RawSeen || !st.Strict {
			t.Errorf("season %d %+v; want complete, not seen, strict", s, st)
		}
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
		t.Errorf("the dead pack was dropped on a season nothing names: %v", err)
	}
}

// A torrent indexer that fails leaves the search partial: no season reads as searched.
func TestTorrentioOffFailedIndexerSearchesNothing(t *testing.T) {
	p := newP12Prowlarr(t, nil)
	p.fail = map[int]bool{2: true}
	e := p12TVSync(t, p)
	_, searched := e.getStreams(context.Background(), "tt1", 77, 1, "Show",
		showDetails(tmdb.Season{SeasonNumber: 1, EpisodeCount: 3}), usenetGate{off: true}, 1)
	if searched[1].Complete {
		t.Errorf("season 1 reads as searched after its torrent indexer failed: %+v", searched[1])
	}
}

// A season with no aired episode has nothing to search yet, and one a release names but none
// covers (its link failed) is not empty: both keep Complete false.
func TestTorrentioOffNamedOrUnairedSeasonStaysUnsearched(t *testing.T) {
	p := newP12Prowlarr(t, func(ix int, _ map[string][]string) []map[string]any {
		if ix != 2 {
			return nil
		}
		item := torrentItem(1, "Show.S02.1080p.WEB.h264-GRP", 4)
		delete(item, "infoHash")
		item["downloadUrl"] = "http://127.0.0.1:1/missing.torrent" // nothing listens: the link fails
		return []map[string]any{item}
	})
	e := p12TVSync(t, p)
	details := showDetails(tmdb.Season{SeasonNumber: 1, EpisodeCount: 2}, tmdb.Season{SeasonNumber: 2, EpisodeCount: 2},
		tmdb.Season{SeasonNumber: 3, EpisodeCount: 8})
	details.NextEpisodeToAir = &tmdb.NextEpisode{SeasonNumber: 3, EpisodeNumber: 1}
	_, searched := e.getStreams(context.Background(), "tt1", 77, 1, "Show", details, usenetGate{off: true}, 1, 2, 3)
	if !searched[1].Complete {
		t.Errorf("season 1, which nothing names, %+v; want searched", searched[1])
	}
	if searched[2].Complete {
		t.Errorf("season 2, named by a release whose link failed, reads as searched: %+v", searched[2])
	}
	if searched[3].Complete {
		t.Errorf("season 3, not aired yet, reads as searched: %+v", searched[3])
	}
}
