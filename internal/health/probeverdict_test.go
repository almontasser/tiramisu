package health

import (
	"context"
	"strings"
	"testing"

	"tiramisu/internal/library"
	"tiramisu/internal/metadb"
	"tiramisu/internal/syncer/engines"
)

func slowRuns(n int, slow ...bool) []metadb.ProbeRow {
	var out []metadb.ProbeRow
	for i, s := range slow {
		p := metadb.ProbeRow{At: int64(n + i), Bitrate: 1 << 20, Workers: ProbeWorkers, Source: metadb.ProbeRun}
		if s {
			p.Slow = "reads waited 40% of the time"
		}
		out = append(out, p)
	}
	return out
}

// Two slow probes in a row make a torrent slow, marked as the probes' verdict; one does not, a
// dead or thin one stays what its scrapes say, real playback's verdict comes first, and a Usenet
// release has no probes to count.
func TestJudgeProbes(t *testing.T) {
	D := int64(day.Seconds())
	in := verdictInputs{
		histories: map[string]*metadb.HealthHistory{
			"two":    {Scrapes: pts([2]int64{0, 22})},
			"one":    {Scrapes: pts([2]int64{0, 22})},
			"dead":   {Scrapes: pts([2]int64{0, 0}, [2]int64{3 * D, 0})},
			"played": {Scrapes: pts([2]int64{0, 22})},
			"low":    {Scrapes: pts([2]int64{0, 2})},
		},
		usenet: func(h string) bool { return strings.HasPrefix(h, "nntp") },
		failed: map[string]bool{},
		slow:   map[string]bool{"played": true},
		probes: map[string][]metadb.ProbeRow{
			"two": slowRuns(0, true, true), "one": slowRuns(0, false, true), "dead": slowRuns(0, true, true),
			"played": slowRuns(0, true, true), "low": slowRuns(0, true, true), "nntp-x": slowRuns(0, true, true),
		},
	}
	cases := map[string]struct {
		v     Verdict
		probe bool
	}{
		"two": {Slow, true}, "one": {"", false}, "dead": {Dead, false}, "played": {Slow, false}, "low": {Slow, true},
		"nntp-x": {"", false},
	}
	for h, want := range cases {
		f := judge(h, in)
		if f.Verdict != want.v || f.Probe != want.probe {
			t.Errorf("%s: %q probe %v; want %q probe %v", h, f.Verdict, f.Probe, want.v, want.probe)
		}
	}
}

// Releases slow in two probes in a row are replaced as slow ones are (no dub, Usenet first),
// at most ProbeEpisodesPerRun episodes and ProbeFilmsPerRun films a run; the rest wait for the
// next run, and a release slow in playback is not held back by that cap. Their hashes are no
// candidates.
func TestProbeReplacementsCapped(t *testing.T) {
	f := newFixture(t, map[string][2]int{"Probe": {1, 3}, "Played": {1, 1}})
	f.cfg.ProbeEpisodesPerRun = 2
	f.cfg.ProbeFilmsPerRun = 1
	mv := &fakeMovies{res: engines.FilmResult{}}
	f.j.d.Movies = mv
	for i := range 2 {
		h := hashN(90 + i)
		f.items["movie"] = append(f.items["movie"], library.Item{Path: "/lib/movies/F" + string(rune('A'+i)) + "_2020_1080p_x.mkv", Hash: h, IMDB: "tt9" + string(rune('0'+i))})
	}
	// Every release healthy by its scrapes (40 seeders now and 4 days ago)...
	healthy := map[string]metadb.ScrapeCount{}
	all := append(append([]library.Item{}, f.items["tv"]...), f.items["movie"]...)
	for _, it := range all {
		healthy[it.Hash] = metadb.ScrapeCount{Seeders: 40}
	}
	f.db.AddScrapes(f.c.now.Add(-4*day), healthy)
	f.db.AddScrapes(f.c.now, healthy)
	// ...the Probe show's and both films slow in two probes in a row, the Played show slow in playback.
	var probeHashes []string
	for _, it := range all {
		if strings.Contains(it.Path, "/Played/") {
			f.db.RecordPlayback(it.Hash, true, 20000, f.c.now.Add(-3*day))
			f.db.RecordPlayback(it.Hash, true, 20000, f.c.now.Add(-day))
			continue
		}
		probeHashes = append(probeHashes, it.Hash)
		for _, p := range slowRuns(int(f.c.now.Add(-2*day).Unix()), true) {
			p.Hash = it.Hash
			f.db.AddProbe(p)
		}
		for _, p := range slowRuns(int(f.c.now.Add(-day).Unix()), true) {
			p.Hash = it.Hash
			f.db.AddProbe(p)
		}
	}
	if err := f.j.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	probeEps, playedEps := 0, 0
	for _, r := range f.tv.seasons {
		for _, en := range r.Entries {
			if strings.Contains(en.FilePath, "/Probe/") {
				probeEps++
				if !r.UsenetFirst || r.DubAllowed[en.EpisodeKey] {
					t.Errorf("a probe-slow episode's request: usenet first %v, dub %v", r.UsenetFirst, r.DubAllowed[en.EpisodeKey])
				}
			} else {
				playedEps++
				if r.UsenetFirst {
					t.Error("a release slow in playback asked Usenet first")
				}
			}
		}
		excluded := strings.Join(r.Exclude, ",")
		for _, h := range probeHashes {
			if !strings.Contains(excluded, h) {
				t.Errorf("%s, slow in its probes, is not excluded", h[:8])
			}
		}
	}
	if probeEps != 2 || playedEps != 1 {
		t.Errorf("searched %d probe-slow and %d playback-slow episodes; want 2 and 1", probeEps, playedEps)
	}
	if len(mv.reqs) != 1 || !mv.reqs[0].UsenetFirst || mv.reqs[0].DubAllowed {
		t.Errorf("film requests %+v; want one, Usenet first, no dub", mv.reqs)
	}
	if out := f.out.String(); !strings.Contains(out, "1 episode(s) slow in their speed probes wait for the next run") ||
		!strings.Contains(out, "1 film(s) slow in their speed probes wait for the next run") {
		t.Errorf("the cap is not logged:\n%s", out)
	}
	rep, err := f.j.Report()
	if err != nil || len(rep.ProbeSlow) != 5 {
		t.Errorf("report: %d probe-slow (%v); want 5", len(rep.ProbeSlow), err)
	}
}
