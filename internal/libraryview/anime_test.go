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
