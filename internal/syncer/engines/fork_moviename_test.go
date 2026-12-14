package engines

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"tiramisu/internal/catalog/tmdb"
)

// Upstream's filename check in a Strict (Prowlarr) search of a dead film: a file named for
// another film counts as tried, and with nothing else the stub is dropped, as the search's own
// name rule drops a film whose releases are another film's. A file whose name differs by the
// year alone may be the film's own, so the stub stays (TestDeadFilmKeptWhenOnlyTheYearDiffers).
func TestDeadFilmNameRefusalDropsOnlyAnotherFilm(t *testing.T) {
	for _, tc := range []struct {
		file string
		kept bool
	}{
		{"Aridia.Part.Three.2019.2160p.mkv", true},
		{"Unrelated.Picture.2026.2160p.mkv", false},
	} {
		t.Run(tc.file, func(t *testing.T) {
			newMovieMatchFixture(t, 200, 200, false)
			p := newP12Prowlarr(t, func(ix int, _ map[string][]string) []map[string]any {
				if ix == 2 {
					return []map[string]any{torrentItem(1, "Aridia.Part.Three.2026.2160p.WEB-DL.x265-GRP", 12)}
				}
				return nil
			})
			hash := torrentItem(1, "", 0)["infoHash"].(string)
			b := &movieMatchBackend{files: map[string][]FileStat{hash: {{ID: 1, Path: tc.file, Length: 12 << 30}}}}
			dir := t.TempDir()
			stub := filepath.Join(dir, "Aridia_Part_Three_2026_2160p_abcdef12.mkv")
			if err := os.WriteFile(stub, []byte(`{}`), 0o644); err != nil {
				t.Fatal(err)
			}
			e := p12MovieSync(t, p, &scriptedUsenet{names: map[string]string{}, errs: map[string]error{}}, dir)
			e.gostorm = NewGoStormClient(b, "http://stub")
			e.tmdb = tmdb.NewClient("test")
			e.movieFilenameCheck = "enforce"
			e.usenetRun = false
			e.deadTitles["tt0000001"] = true
			e.evaluateTitle(context.Background(), "tt0000001", "Aridia: Part Three", "2026-12-18", 2026, movieFile{path: stub, hash: "abcdef12"}, map[string]bool{})
			if len(b.added) != 1 {
				t.Fatalf("candidate not tried: added=%v", b.added)
			}
			if _, err := os.Stat(stub); (err == nil) != tc.kept {
				t.Fatalf("stub kept=%v, want %v", err == nil, tc.kept)
			}
		})
	}
}
