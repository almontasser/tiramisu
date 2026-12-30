package engines

import (
	"testing"

	"tiramisu/internal/catalog/tmdb"
)

// An absolutely numbered season is no longer skipped as complete: the numbering guard decides
// which releases may fill it (P12). Its completeness counts rows as any season's does.
func TestAbsolutelyNumberedSeasonIsCountedNotSkipped(t *testing.T) {
	e := &TVGoEngine{registry: map[string]TVEpisodeEntry{
		// ONE PIECE's season 23 is filed by TMDB's absolute numbers.
		"onepiece1999_s23e1156": {FilePath: "a"},
		// An ordinary season, 1 of 10 filed.
		"onepiece1999_s22e01": {FilePath: "b"},
	}}
	details := &tmdb.TVDetail{Seasons: []tmdb.Season{
		{SeasonNumber: 22, EpisodeCount: 10},
		{SeasonNumber: 23, EpisodeCount: 23},
	}}
	complete := e.getCompleteSeasons(t.Context(), "One Piece", "1999-10-20", details)
	if _, ok := complete[23]; ok {
		t.Errorf("season 23 has 1 of 23 episodes and counts as complete: %v", complete[23])
	}
	if _, ok := complete[22]; ok {
		t.Error("season 22 has 1 of 10 episodes and counts as complete")
	}
	if !e.registryPastCount("onepiece1999", 23, 23) || e.registryPastCount("onepiece1999", 22, 10) {
		t.Error("registryPastCount: want season 23 suspect, season 22 not")
	}
}
