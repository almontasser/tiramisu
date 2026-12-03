package libraryview

import (
	"testing"

	"tiramisu/internal/library"
)

type animeSource map[string][]library.Item

func (s animeSource) List(kind string) ([]library.Item, error) { return s[kind], nil }
func (animeSource) ListAudio(library.AudioListRequest) (*library.AudioListResponse, error) {
	return &library.AudioListResponse{}, nil
}

// The fork files anime in its own tree; the page lists those shows with the tv ones.
func TestOverviewListsAnimeTree(t *testing.T) {
	v := New(Deps{Library: animeSource{
		"tv":    {{Path: "/media/tv/Severance_(2022)/Season.01/a.mkv", FusePath: "tv/Severance_(2022)/Season.01/a.mkv", Season: 1, Episode: 1}},
		"anime": {{Path: "/media/anime/Frieren_(2023)/Season.01/b.mkv", FusePath: "anime/Frieren_(2023)/Season.01/b.mkv", Season: 1, Episode: 1}},
	}})
	ov, err := v.Overview()
	if err != nil {
		t.Fatal(err)
	}
	if ov.Counts.Series != 2 || ov.Counts.Episodes != 2 {
		t.Fatalf("counts = %+v, want 2 series and 2 episodes", ov.Counts)
	}
	if _, _, ok := v.hasShow("Frieren_(2023)"); !ok {
		t.Fatal("the anime show is not in the index")
	}
	if got := showKeyFromPhysical("/media/anime/Frieren_(2023)/Season.01/b.mkv"); got != "Frieren_(2023)" {
		t.Fatalf("showKeyFromPhysical = %q", got)
	}
}

// A season numbered on from the one before starts there, a range stub fills its range, and a
// season numbered from E01 still shows the holes before its first episode on disk.
func TestSeasonNumberingAndRangeStubs(t *testing.T) {
	ep := func(show string, s, e int, name string) library.Item {
		p := "anime/" + show + "/Season.0" + string(rune('0'+s)) + "/" + name
		return library.Item{Path: "/media/" + p, FusePath: p, Season: s, Episode: e}
	}
	v := New(Deps{Library: animeSource{"anime": {
		ep("Shippuden (2007)", 1, 1, "Shippuden_S01E01_a.mkv"), ep("Shippuden (2007)", 1, 2, "Shippuden_S01E02_a.mkv"),
		ep("Shippuden (2007)", 2, 3, "Shippuden_S02E03_a.mkv"), ep("Shippuden (2007)", 2, 4, "Shippuden_S02E04_a.mkv"),
		ep("Pair (2010)", 1, 1, "Pair_S01E01-E02_b.mkv"),
		ep("Usual (2010)", 1, 1, "Usual_S01E01_c.mkv"), ep("Usual (2010)", 1, 2, "Usual_S01E02_c.mkv"),
		ep("Usual (2010)", 1, 3, "Usual_S01E03_c.mkv"), ep("Usual (2010)", 2, 2, "Usual_S02E02_c.mkv"),
		// Sparse per-season show: S02 begins past S01's last episode but is not a continuation.
		ep("Sparse (2003)", 1, 3, "Sparse_S01E03_d.mkv"), ep("Sparse (2003)", 2, 7, "Sparse_S02E07_d.mkv"),
	}}})
	ov, err := v.Overview()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Show{}
	for _, s := range ov.Shows {
		got[s.Name] = s
	}
	if s := got["Shippuden"]; s.Have != 4 || s.Total != 4 || s.Seasons[1].First != 3 {
		t.Errorf("Shippuden: %d of %d, S02 first %d; want 4 of 4 from E03", s.Have, s.Total, s.Seasons[1].First)
	}
	if s := got["Pair"]; s.Have != 2 || s.Total != 2 {
		t.Errorf("range stub: %d of %d, want 2 of 2", s.Have, s.Total)
	}
	if s := got["Sparse"]; s.Total != 10 || s.Seasons[1].First != 0 {
		t.Errorf("Sparse: %d slots, S02 first %d; want 10 from E01", s.Total, s.Seasons[1].First)
	}
	if s := got["Usual"]; s.Have != 4 || s.Total != 5 || s.Seasons[1].First != 0 {
		t.Errorf("Usual: %d of %d, S02 first %d; want 4 of 5 from E01", s.Have, s.Total, s.Seasons[1].First)
	}
}
