package engines

import "testing"

// With the anime job on, each series job follows only the library shows of its own tree.
func TestFollowsFolderSplitsByTree(t *testing.T) {
	tv, anime := "/media/tv/Severance_(2022)", "/media/anime/Frieren_(2023)"
	for _, c := range []struct {
		mode      TVSyncMode
		tv, anime bool
	}{{TVModeTV, true, false}, {TVModeAnime, false, true}, {TVModeAll, true, true}} {
		e := &TVGoEngine{tvDir: "/media/tv", animeDir: "/media/anime", mode: func() TVSyncMode { return c.mode }}
		if e.followsFolder(tv) != c.tv || e.followsFolder(anime) != c.anime {
			t.Errorf("mode %q: tv %v anime %v, want %v %v", c.mode, e.followsFolder(tv), e.followsFolder(anime), c.tv, c.anime)
		}
	}
}
