package engines

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/library"
)

// A pack named for a TMDB season whose files are numbered in a season TMDB doesn't list
// (Bleach's Thousand-Year Blood War: an S02 pack of S17E14-E26 files) files nothing, and the
// next candidate fills the season.
func TestPackFilesInASeasonTMDBDoesNotListAreLeftOut(t *testing.T) {
	items := []map[string]any{
		torrentItem(1, "Show.S01.1080p.WEB.h264-ODD", 40),
		torrentItem(2, "Show.S01.1080p.WEB.h264-GRP", 10),
	}
	files := map[string][]FileStat{
		torrentHash(1): episodeFiles("Show.S17E%02d.1080p.WEB.h264-ODD.mkv", 1, 2, 3, 4, 5, 6, 7, 8),
		torrentHash(2): episodeFiles("Show.S01E%02d.1080p.WEB.h264-GRP.mkv", 1, 2, 3, 4, 5, 6, 7, 8),
	}
	e, _, _ := langShowEngine(t, items, files)
	e.processShow(context.Background(), tmdb.TVShow{ID: 1, Name: "Show", FirstAirDate: "2020-01-01"}, 1)
	for k, row := range e.registry {
		if row.Hash == torrentHash(1) {
			t.Errorf("%s filed from the pack numbered in season 17", k)
		}
	}
	for ep := 1; ep <= 8; ep++ {
		if got := e.registry[e.episodeKey("Show", "2020-01-01", 1, ep)].Hash; got != torrentHash(2) {
			t.Errorf("S01E%02d from %q, want the pack numbered in TMDB's season", ep, got)
		}
	}
}

func TestTMDBSeasonUnknownListRefusesNothing(t *testing.T) {
	e := &TVGoEngine{}
	if !e.tmdbSeason(17) {
		t.Error("with no TMDB season list, a season was refused")
	}
	e.showSeasons = tmdbSeasons(&tmdb.TVDetail{Seasons: []tmdb.Season{{SeasonNumber: 0}, {SeasonNumber: 1}}})
	if !e.tmdbSeason(0) || !e.tmdbSeason(1) || e.tmdbSeason(17) {
		t.Errorf("seasons %v: want 0 and 1 only", e.showSeasons)
	}
}

// A show keeps the tree it was filed in, whatever TMDB's genres and language say now; a show
// in neither tree, or in both, goes where the anime rule says.
func TestShowDirKeepsTheTreeAShowWasFiledIn(t *testing.T) {
	root := t.TempDir()
	e := &TVGoEngine{tvDir: filepath.Join(root, "tv"), animeDir: filepath.Join(root, "anime"), animeEnabled: true,
		animeGenreIDs: map[int]bool{16: true}, animeLanguages: map[string]bool{"ja": true}}
	tvShow := tmdb.TVShow{Name: "Rick and Morty: The Anime", FirstAirDate: "2024-08-15", Language: "en", GenreIDs: []int{16}}
	animeShow := tmdb.TVShow{Name: "Frieren", FirstAirDate: "2023-09-29", Language: "ja", GenreIDs: []int{16}}
	if e.showDir(tvShow) != e.tvDir || e.showDir(animeShow) != e.animeDir {
		t.Fatal("new shows don't follow the anime rule")
	}
	os.MkdirAll(library.ShowDir(e.animeDir, tvShow.Name, tvShow.FirstAirDate), 0o755)
	os.MkdirAll(library.ShowDir(e.tvDir, animeShow.Name, animeShow.FirstAirDate), 0o755)
	if got := e.showDir(tvShow); got != e.animeDir {
		t.Errorf("a show filed as anime went to %s", got)
	}
	if got := e.showDir(animeShow); got != e.tvDir {
		t.Errorf("a show filed as TV went to %s", got)
	}
	os.MkdirAll(library.ShowDir(e.tvDir, tvShow.Name, tvShow.FirstAirDate), 0o755)
	if got := e.showDir(tvShow); got != e.tvDir {
		t.Errorf("a show in both trees went to %s, want the anime rule's", got)
	}
}
