package health

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"tiramisu/internal/metadb"
	"tiramisu/internal/syncer/engines"
)

// scoringTV is fakeTV with the scorer the backfill and upgrades use: scores by stub path.
type scoringTV struct {
	*fakeTV
	rows map[string]engines.RowScore
}

func (s *scoringTV) ScoreRow(path string) engines.RowScore { return s.rows[path] }
func (s *scoringTV) ScoreAt(path, res string) int {
	if res == "1080p" {
		return 1000
	}
	return 0
}
func (s *scoringTV) UpgradeBar() float64 { return 1000 / 1.2 }

func upsert(t *testing.T, db *metadb.DB, key, hash, path, source string, score int, src string) {
	t.Helper()
	if err := db.UpsertEpisode(key, metadb.EpisodeEntry{EpisodeKey: key, Hash: hash, FilePath: path, Source: source,
		QualityScore: score, ScoreSrc: src}); err != nil {
		t.Fatal(err)
	}
}

// The backfill scores each unscored row from its names, else Jellyfin's video size; an
// unreadable release is "none" (protected). A row Jellyfin has no size for yet stays unscored
// and is tried again, as when Jellyfin does not answer; a dry run writes nothing; each row keeps
// the number its file carries.
func TestBackfill(t *testing.T) {
	f := newFixture(t, nil)
	tv := &scoringTV{fakeTV: f.tv, rows: map[string]engines.RowScore{
		"/lib/tv/S/Season.01/a.mkv": {Score: 1000, Resolved: true, Readable: true, SourceSE: "S01E01"},
		"/lib/tv/S/Season.01/b.mkv": {Readable: true, SourceSE: "S01E02"},
		"/lib/tv/S/Season.01/c.mkv": {Readable: true},
		"/lib/tv/S/Season.01/d.mkv": {},
	}}
	f.j.d.TV = tv
	for i, n := range []string{"a", "b", "c", "d"} {
		upsert(t, f.db, "s_s01e0"+fmt.Sprint(i+1), hashN(i), "/lib/tv/S/Season.01/"+n+".mkv", "api", 0, "")
	}
	upsert(t, f.db, "s_s01e09", hashN(9), "/lib/tv/S/Season.01/z.mkv", "single", 700, "sync")
	jellyfin := errors.New("jellyfin GET /Library/VirtualFolders: status 503")
	sizes := map[string][2]int{"/lib/tv/S/Season.01/b.mkv": {1920, 800}}
	f.j.d.VideoSizes = func(_ context.Context, paths []string) (map[string][2]int, error) {
		if jellyfin != nil {
			return nil, jellyfin
		}
		return sizes, nil
	}
	state := func() map[string]string {
		rows, _ := f.db.AllEpisodes()
		out := map[string]string{}
		for _, r := range rows {
			out[r.EpisodeKey] = fmt.Sprintf("%d/%s/%s", r.QualityScore, r.ScoreSrc, r.SourceSE)
		}
		return out
	}
	f.cfg.DryRun = true
	f.j.Run(context.Background())
	if s := state(); s["s_s01e01"] != "0//" {
		t.Fatalf("a dry run wrote: %v", s)
	}
	f.cfg.DryRun = false
	f.j.Run(context.Background())
	s := state()
	if s["s_s01e01"] != "1000/name/S01E01" || s["s_s01e04"] != "0/none/" || s["s_s01e02"] != "0//" || s["s_s01e09"] != "700/sync/" {
		t.Fatalf("after a run Jellyfin did not answer: %v", s)
	}
	jellyfin = nil
	f.j.Run(context.Background())
	s = state()
	if s["s_s01e02"] != "1000/height/S01E02" || s["s_s01e03"] != "0//" {
		t.Fatalf("after Jellyfin answered: %v", s)
	}
	if !strings.Contains(f.out.String(), "1 waiting for Jellyfin") {
		t.Errorf("the row Jellyfin has not probed is not reported:\n%s", f.out.String())
	}
	// Jellyfin probes the new stub: the next run scores it.
	sizes["/lib/tv/S/Season.01/c.mkv"] = [2]int{720, 576}
	f.j.Run(context.Background())
	if s := state(); s["s_s01e03"] != "0/height/" {
		t.Fatalf("once Jellyfin had its size: %v", s)
	}
}

// Upgrades search the seasons with the lowest average stored score first, at most
// health.upgrade_seasons_per_run a run, never a row the numbering rule locks or one still
// protected, each season again only after a week; the comparison is the engine's (Replace false).
func TestUpgradeOrderAndCap(t *testing.T) {
	f := newFixture(t, nil)
	tv := &scoringTV{fakeTV: f.tv, rows: map[string]engines.RowScore{}}
	f.j.d.TV = tv
	f.cfg.UpgradeSeasonsPerRun = 2
	add := func(show string, season, ep, score int, src string) {
		key := fmt.Sprintf("%s_s%02de%02d", strings.ToLower(show), season, ep)
		path := fmt.Sprintf("/lib/tv/%s/Season.%02d/%s.mkv", show, season, key)
		upsert(t, f.db, key, hashN(season*100+ep+len(show)*1000), path, "api", score, src)
	}
	add("UHD", 1, 1, -1000, "name")
	add("UHD", 1, 2, -1000, "name")
	add("Mixed", 2, 1, 0, "height")
	add("Mixed", 2, 2, 900, "name")
	add("DV", 3, 1, 500, "name")
	add("Fine", 4, 1, 1000, "name")
	add("Protected", 5, 1, 0, "")
	add("Locked", 6, 1, -1000, "name")
	f.tv.locked = map[string]string{"locked_s06e01": "its file is numbered S06E02"}
	f.j.Run(context.Background())
	var got []string
	for _, r := range f.tv.seasons {
		if r.Replace {
			t.Errorf("an upgrade searched as a replacement: %+v", r)
		}
		got = append(got, fmt.Sprintf("%s:%d", strings.Split(r.Entries[0].EpisodeKey, "_")[0], len(r.Entries)))
	}
	if strings.Join(got, ",") != "uhd:2,mixed:1" {
		t.Fatalf("searched %v, want the 4K season, then the mixed one's row below the bar", got)
	}
	f.c.add(2 * day)
	f.tv.seasons = nil
	f.j.Run(context.Background())
	if len(f.tv.seasons) != 1 || f.tv.seasons[0].Entries[0].EpisodeKey != "dv_s03e01" {
		t.Fatalf("second run searched %+v, want the DV season only", f.tv.seasons)
	}
	if !strings.Contains(f.out.String(), "upgrade: episodes 0 in 2 season(s) searched") {
		t.Errorf("summary:\n%s", f.out.String())
	}
}
