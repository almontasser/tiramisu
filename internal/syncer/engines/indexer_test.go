package engines

import (
	"slices"
	"testing"

	"tiramisu/internal/catalog/tmdb"
)

// The indexer is asked, as Sonarr's missing search asks, for the aired episodes not on disk or
// whose release died: the count picks a season or an episode query.
func TestAiredMissingCountsOnlyAiredEpisodesNotOnDisk(t *testing.T) {
	e := &TVGoEngine{registry: map[string]TVEpisodeEntry{}, deadEpisodeKeys: map[string]bool{}}
	details := &tmdb.TVDetail{
		FirstAirDate: "2014-01-08",
		Seasons: []tmdb.Season{
			{SeasonNumber: 1, EpisodeCount: 4, AirDate: "2014-01-08"},
			{SeasonNumber: 2, EpisodeCount: 6, AirDate: "2015-01-07"},
			{SeasonNumber: 3, EpisodeCount: 10, AirDate: "2099-01-01"},
		},
		NextEpisodeToAir: &tmdb.NextEpisode{SeasonNumber: 2, EpisodeNumber: 5},
	}
	key := func(s, ep int) string { return e.episodeKey("Chicago PD", details.FirstAirDate, s, ep) }
	for _, ep := range []int{1, 2, 3} {
		e.registry[key(1, ep)] = TVEpisodeEntry{}
	}
	e.registry[key(1, 4)] = TVEpisodeEntry{}
	e.deadEpisodeKeys[key(1, 4)] = true
	for _, ep := range []int{1, 3, 4} {
		e.registry[key(2, ep)] = TVEpisodeEntry{}
	}
	for _, tc := range []struct {
		season int
		want   []int
	}{
		{1, []int{4}}, // dead: one episode, so an episode query
		{2, []int{2}}, // 5 and 6 have not aired
		{3, nil},      // the season has not aired
		{4, nil},      // TMDB has no such season
	} {
		if got := e.airedMissing("Chicago PD", details, tc.season); !slices.Equal(got, tc.want) {
			t.Errorf("S%02d: %v, want %v", tc.season, got, tc.want)
		}
	}
}
