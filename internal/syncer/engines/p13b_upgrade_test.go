package engines

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/config"
	"tiramisu/internal/metadb"
)

// recommendedTV is release-selection.md's TV profile ("Apply body") over a 1080p base of 1000.
func recommendedTV() config.TVWeights {
	w := config.DefaultTVWeights()
	w.Res1080p, w.Res4K, w.HDR, w.DolbyVision, w.Atmos, w.Audio51, w.PreferredLanguage = 1000, -1000, 0, -500, 0, 0, 0
	w.SeasonSkipScore = 1000
	return w
}

// The backfill on a fixture of real release and file names gives release-selection.md's
// classes: 1080p 1000, 1080p DV 500, 720p and SD 0, 2160p -1000, and an unknown resolution
// left for Jellyfin's video size. The release name stands in for a file name that states none,
// and each row keeps the number its own file carries.
func TestBackfillScoresRealNames(t *testing.T) {
	e := p12TVEngine()
	e.weights = recommendedTV()
	dir := t.TempDir()
	type row struct{ release, file string }
	rows := []row{
		{"The.Office.US.S04.1080p.BluRay.x264-SiNNERS", "The.Office.US.S04E03.1080p.BluRay.x264-SiNNERS.mkv"},
		{"Black.Mirror.S06.1080p.NF.WEB-DL.DDP5.1.Atmos.DV.HDR.H.265-FLUX", "Black.Mirror.S06E01.Joan.Is.Awful.1080p.NF.WEB-DL.DDP5.1.Atmos.DV.HDR.H.265-FLUX.mkv"},
		{"MythBusters.S2008.720p.WEB-DL.AAC2.0.H.264", "MythBusters.S2008E05.720p.WEB-DL.AAC2.0.H.264.mkv"},
		{"Doraemon.1979.S01.DVDRip.x264", "Doraemon - 001 [DVDRip].mkv"},
		{"Severance.S02.2160p.ATVP.WEB-DL.DDP5.1.HDR.H.265-NTb", "Severance.S02E01.2160p.ATVP.WEB-DL.DDP5.1.HDR.H.265-NTb.mkv"},
		{"[SubsPlease] Sousou no Frieren - 29 (1080p) [ABCD1234]", "[SubsPlease] Sousou no Frieren - 29 (1080p) [ABCD1234].mkv"},
		{"Detective.Conan.S01.WEB.x264", "Detective Conan - 0532.mkv"},
		{"Star.Trek.Voyager.S03.1080p.AMZN.WEB-DL.DDP5.1.H.264-NTb", "S03E07 - Flashback.mkv"},
	}
	files := map[string][]FileStat{}
	e.releaseFiles = func(h string) (string, []FileStat, bool) {
		for i, r := range rows {
			if h == fmt.Sprintf("%040x", i+1) {
				return r.release, files[h], true
			}
		}
		return "", nil, false
	}
	h := &HealthTV{e: e}
	var got []RowScore
	for i, r := range rows {
		hash := fmt.Sprintf("%040x", i+1)
		files[hash] = []FileStat{{ID: 1, Path: r.file}}
		p := filepath.Join(dir, fmt.Sprint(i), "Season.01", "x.mkv")
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(fmt.Sprintf(`{"url":"http://x/stream?link=%s&index=1&play"}`, hash)), 0o644)
		got = append(got, h.ScoreRow(p))
	}
	want := []struct {
		score    int
		resolved bool
		se       string
	}{
		{1000, true, "S04E03"}, {500, true, "S06E01"}, {0, true, "S2008E05"}, {0, true, "S01E01"},
		{-1000, true, "S02E01"}, {1000, true, "S01E29"}, {0, false, "S01E532"}, {1000, true, "S03E07"},
	}
	for i, w := range want {
		g := got[i]
		if g.Score != w.score || g.Resolved != w.resolved || !g.Readable || g.SourceSE != w.se {
			t.Errorf("%s: %+v, want score %d resolved %v source %s", rows[i].file, g, w.score, w.resolved, w.se)
		}
	}
	bar := h.UpgradeBar()
	if bar < 833 || bar > 834 {
		t.Errorf("TV upgrade bar %.1f, want 1000/1.2", bar)
	}
	// Jellyfin's height stands in for the unknown one.
	p := filepath.Join(dir, "6", "Season.01", "x.mkv")
	if got := h.ScoreAt(p, "1080p"); got != 1000 {
		t.Errorf("unknown resolution scored as 1080p: %d", got)
	}
	if got := h.ScoreAt(p, "480p"); got != 0 {
		t.Errorf("unknown resolution scored as SD: %d", got)
	}
}

// Until the backfill scores an API row it keeps its protected score in every comparison, so the
// routine sync never upgrades it; once scored it compares at its real score; a row with no
// resolution anywhere stays protected; and the season skip keeps the protected score.
func TestComparedScoreAndSeasonSkip(t *testing.T) {
	for _, tc := range []struct {
		e    metadb.EpisodeEntry
		want int
	}{
		{metadb.EpisodeEntry{Source: "api", QualityScore: 0}, apiEpisodeScore},
		{metadb.EpisodeEntry{Source: "api", QualityScore: 0, ScoreSrc: "none"}, apiEpisodeScore},
		{metadb.EpisodeEntry{Source: "api", QualityScore: 500, ScoreSrc: "height"}, 500},
		{metadb.EpisodeEntry{Source: "api", QualityScore: 1000, ScoreSrc: "name"}, 1000},
		{metadb.EpisodeEntry{Source: "single", QualityScore: 300}, 300},
		{metadb.EpisodeEntry{Source: "fullpack", QualityScore: 1000, ScoreSrc: "sync"}, 1000},
	} {
		if got := tvEntryOf(tc.e).QualityScore; got != tc.want {
			t.Errorf("%+v compared at %d, want %d", tc.e, got, tc.want)
		}
	}
	e := p12TVEngine()
	e.weights = recommendedTV()
	e.deadEpisodeKeys = map[string]bool{}
	key := func(ep int) string { return fmt.Sprintf("show_s01e%02d", ep) }
	e.registry[key(1)] = tvEntryOf(metadb.EpisodeEntry{Source: "api", QualityScore: 0, ScoreSrc: "name"})
	e.registry[key(2)] = tvEntryOf(metadb.EpisodeEntry{Source: "api", QualityScore: 0, ScoreSrc: "name"})
	got := e.getCompleteSeasons(t.Context(), "Show", "", &tmdbDetailOneSeason)
	if got[1] < float64(e.weights.SeasonSkipScore) {
		t.Errorf("a season of scored API rows at 0 is no longer skipped: avg %.0f", got[1])
	}
	if e.registry[key(1)].QualityScore != 0 {
		t.Errorf("the comparison does not use the stored score: %d", e.registry[key(1)].QualityScore)
	}
}

// A film is compared from its own release name: an SD one scores 0, so a 1080p release
// upgrades it; a 1080p one keeps its score.
func TestFilmIncumbentSD(t *testing.T) {
	e := p12MovieEngine()
	names := map[string]string{"sd": "Film.1999.DVDRip.XviD-GRP", "hd": "Film.1999.1080p.BluRay.x264-GRP", "mixed": "Film.1999.DVDRip.1080p.Upscale"}
	e.releaseFiles = func(h string) (string, []FileStat, bool) { return names[h], nil, true }
	if got := e.incumbentScore(movieFile{path: "/m/x.mkv", hash: "sd"}); got != 0 {
		t.Errorf("SD incumbent scored %d", got)
	}
	if got := e.incumbentScore(movieFile{path: "/m/x.mkv", hash: "hd"}); got <= 0 {
		t.Errorf("1080p incumbent scored %d", got)
	}
	if got := e.incumbentScore(movieFile{path: "/m/x.mkv", hash: "mixed"}); got <= 0 {
		t.Errorf("a name stating 1080p scored %d", got)
	}
}

var tmdbDetailOneSeason = tmdb.TVDetail{Seasons: []tmdb.Season{{SeasonNumber: 1, EpisodeCount: 2}}}
