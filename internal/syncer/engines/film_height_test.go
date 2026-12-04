package engines

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"tiramisu/internal/config"
)

// recommendedMovies is release-selection.md's apply body for the movie profile.
func recommendedMovies() config.MovieWeights {
	w := config.DefaultMovieWeights()
	w.Res1080p, w.Res4K, w.HDR, w.DolbyVision, w.Atmos, w.Audio51, w.StereoPenalty, w.Remux, w.PreferredLanguage =
		1000, -1000, 0, -500, 0, 0, 0, -1000, 0
	w.MinSeeders, w.Max1080pGB = 8, 15
	return w
}

// A film whose release name states no resolution is scored at the resolution of the video
// Jellyfin probed; without a size its stub name's score stands, never 0.
func TestFilmIncumbentResolutionFromJellyfin(t *testing.T) {
	m := p12MovieEngine()
	m.weights = recommendedMovies()
	m.releaseFiles = func(string) (string, []FileStat, bool) { return "Inside Out 2 (2024)", nil, true }
	stub := movieFile{path: "/m/Inside_Out_2_2024_1080p_aaaaaaaa.mkv", hash: "h", score: 777}
	for _, tc := range []struct {
		size [2]int
		want int
	}{
		{[2]int{1920, 804}, 1000},
		{[2]int{1440, 1080}, 1000},
		{[2]int{3840, 1600}, -1000 + recommendedMovies().UnknownSize4KPenalty},
		{[2]int{720, 304}, 0},
		{[2]int{}, 777},
	} {
		stub.size = tc.size
		if got := m.incumbentScore(stub); got != tc.want {
			t.Errorf("size %v: scored %d, want %d", tc.size, got, tc.want)
		}
	}
}

// The film upgrades the first dry run planned for 1080p films whose stored release names carry
// no resolution: with Jellyfin's 1080p size each scores 1000, at or above the upgrade bar, so
// the health job lists none of them and the movie sync's margin blocks a 1080p candidate. The
// sizes are asked in one batch.
func TestFilm1080pIncumbentsAreNotUpgraded(t *testing.T) {
	stubs := []string{"A_Minecraft_Movie_2025_1080p_5.1", "Avatar_The_Way_of_Water_2022_1080p_5.1", "Nosferatu_2024_1080p",
		"Top_Gun_Maverick_2022_1080p_5.1", "Inside_Out_2_2024_1080p", "Detective_Conan_Fallen_Angel_of_the_Highway_2026_1080p",
		"Forbidden_Fruits_2026_1080p", "Hope_2026_1080p"}
	dir := t.TempDir()
	names := map[string]string{}
	for i, s := range stubs {
		hash := fmt.Sprintf("%040x", i+1)
		os.WriteFile(filepath.Join(dir, s+"_"+hash[32:]+".mkv"),
			[]byte(fmt.Sprintf(`{"url":"http://stub/stream?link=%s&index=1&play","imdb":"tt%d"}`, hash, i+1)), 0o644)
		title, year := titleFromStubName(s + "_" + hash[32:] + ".mkv")
		names[hash] = fmt.Sprintf("%s (%d)", title, year) // no resolution in the release's name
	}
	calls := 0
	SetVideoSizes(func(_ context.Context, paths []string) (map[string][2]int, error) {
		calls++
		out := map[string][2]int{}
		for _, p := range paths {
			out[p] = [2]int{1920, 800}
		}
		return out, nil
	})
	t.Cleanup(func() { SetVideoSizes(nil) })
	e := p12MovieEngine()
	e.moviesDir = dir
	e.weights = recommendedMovies()
	e.releaseFiles = func(h string) (string, []FileStat, bool) { n, ok := names[h]; return n, nil, ok }
	h := &HealthMovies{e: e}
	end, err := h.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	if calls != 1 {
		t.Errorf("Jellyfin asked %d times, want one batch", calls)
	}
	bar := h.UpgradeBar()
	cand, _ := e.classifyMovieStream(torrentStream("Film.2024.1080p.WEB-DL.DDP5.1.H.264-GRP", "1080p", 200, 6))
	for imdb, f := range h.Films() {
		score, _ := h.Score(imdb)
		if float64(score) < bar {
			t.Errorf("%s scored %d, below the upgrade bar %.0f", filepath.Base(f[0]), score, bar)
		}
		if blocked, _ := candidateBlocked(false, cand.QualityScore, score); !blocked {
			t.Errorf("%s (score %d) would be upgraded by a 1080p release (%d)", filepath.Base(f[0]), score, cand.QualityScore)
		}
	}
	if len(h.Films()) != len(stubs) {
		t.Errorf("%d films indexed", len(h.Films()))
	}
}
