package engines

import (
	"io"
	"log"
	"testing"

	"tiramisu/internal/catalog/tmdb"
)

// An absolutely numbered season holds no number within its count: TMDB's own numbers say what
// is out. A relative season stops at its last aired episode.
func TestBeyondAiredAbsoluteSeason(t *testing.T) {
	abs := newSeasonNumbers([]tmdb.Episode{
		{EpisodeNumber: 1089, AirDate: "2024-01-07"}, {EpisodeNumber: 1090, AirDate: "2024-01-14"},
		{EpisodeNumber: 1091, AirDate: "2999-01-01"}})
	e := &TVGoEngine{logger: log.New(io.Discard, "", 0),
		airedEps:    map[int]int{1: 8, 22: 3},
		showNumbers: map[int]*seasonNumbers{22: abs}}
	for _, tc := range []struct {
		season, episode int
		want            bool
	}{{1, 8, false}, {1, 9, true}, {22, 1090, false}, {22, 1091, true}, {22, 1200, true}, {5, 99, false}} {
		if got := e.beyondAired(t.Context(), tc.season, tc.episode); got != tc.want {
			t.Errorf("beyondAired(S%02dE%d) = %v, want %v", tc.season, tc.episode, got, tc.want)
		}
	}
}

// One row past the season's end does not stand in for a missing episode; an absolute season is
// complete once every number of TMDB's is there.
func TestCompleteSeasonNeedsEveryEpisode(t *testing.T) {
	e := &TVGoEngine{logger: log.New(io.Discard, "", 0), registry: map[string]TVEpisodeEntry{
		"show2020_s01e01": {}, "show2020_s01e02": {}, "show2020_s01e04": {},
		"show2020_s02e01": {}, "show2020_s02e02": {},
	}}
	got := e.getCompleteSeasons(t.Context(), "Show", "2020-01-01", &tmdb.TVDetail{Seasons: []tmdb.Season{
		{SeasonNumber: 1, EpisodeCount: 3}, {SeasonNumber: 2, EpisodeCount: 2}}})
	if _, ok := got[1]; ok {
		t.Error("S01 lacks E03 and counts as complete")
	}
	if _, ok := got[2]; !ok {
		t.Error("S02 has both episodes and is not complete")
	}
	abs := newSeasonNumbers([]tmdb.Episode{{EpisodeNumber: 40}, {EpisodeNumber: 41}})
	have := map[int]bool{40: true}
	if abs.every(2, func(ep int) bool { return have[ep] }) {
		t.Error("E41 is missing")
	}
	have[41] = true
	if !abs.every(2, func(ep int) bool { return have[ep] }) {
		t.Error("every TMDB number is there")
	}
}
