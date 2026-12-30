package library

import (
	"os"
	"path/filepath"
	"testing"
)

// The library holds an episode filed in the anime tree, or as part of a range stub.
func TestHasEpisodeAnimeTreeAndRange(t *testing.T) {
	root := t.TempDir()
	m := &Manager{cfg: Config{TVDir: filepath.Join(root, "tv"), AnimeDir: filepath.Join(root, "anime")}}
	dir := filepath.Join(root, "anime", "Show (2020)", "Season.01")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, EpisodeRangeFilename("Show", 1, 1, 2, "abcd1234")), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	for ep, want := range map[int]bool{1: true, 2: true, 3: false} {
		if has, err := m.HasEpisode("Show", "2020-01-01", "", 1, ep); err != nil || has != want {
			t.Errorf("HasEpisode(E%02d) = %v, %v; want %v", ep, has, err, want)
		}
	}
}
