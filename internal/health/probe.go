package health

import (
	"context"
	"math"
	"path/filepath"
	"sort"
	"time"

	"tiramisu/internal/metadb"
)

// ProbeResult is what a speed probe of a torrent file found (the app's speedProbe): Slow says
// why it would have been a slow playback, "" when it would not.
type ProbeResult struct {
	Slow    string
	Bitrate int64         // the film's bytes per second
	Late    time.Duration // the time judged, past the grace
	Waited  time.Duration // waiting in it
	Longest time.Duration // the longest wait in it
}

// ProbeWorkers is how many speed probes run at once: one (the app also lets one run at a time
// across the process, the filing gate's included). The 184 probes of 2026-12-12 ran 4 at a time
// beside real playback, and 100 came back slow: 9 of them on swarms of 50 to 756 seeders, and
// 12 of the 43 judged by their waiting share just past the 10 % line, at 10 to 14 %. Four probes
// share the engine's connections and the host's bandwidth, so those results cannot tell a slow
// swarm from probes slowing each other down. A probe stands for one playback; one at a time
// takes the other probes out of what it measures.
const ProbeWorkers = 1

// countedProbes are the probes a verdict rests on: the health job's own (ProbeRun), run one at
// a time, that judged something. The rows from before (4 at a time), the filing gate's (a
// candidate cold from its add) and those that found no bitrate are left out.
func countedProbes(rows []metadb.ProbeRow) []metadb.ProbeRow {
	var out []metadb.ProbeRow
	for _, p := range rows {
		if p.Source == metadb.ProbeRun && p.Workers == ProbeWorkers && !p.Unknown() {
			out = append(out, p)
		}
	}
	return out
}

// probesSlow: the last two counted probes, from two runs, were both slow.
func probesSlow(rows []metadb.ProbeRow) bool {
	c := countedProbes(rows)
	n := len(c)
	return n >= 2 && c[n-1].Slow != "" && c[n-2].Slow != ""
}

// probeStrike: the last counted probe was slow and no second one confirms it yet, so the next
// run probes the torrent again first.
func probeStrike(rows []metadb.ProbeRow) bool {
	c := countedProbes(rows)
	n := len(c)
	return n >= 1 && c[n-1].Slow != "" && (n < 2 || c[n-2].Slow == "")
}

// Probe priorities, first to last (probeTier).
const (
	tierStrike    = iota // slow in its last counted probe, not yet confirmed or cleared
	tierFiledSlow        // filed though its filing probe was slow: every candidate was
	tierSuspect          // no counted probe, but slow once in playback or in a probe from before
	tierNever            // never probed at all
	tierProbed           // the rest, longest since its last probe first
)

// probeTier is where a torrent stands in the probe order, from its probes oldest first and
// whether a playback of it was slow lately.
func probeTier(rows []metadb.ProbeRow, slowOnce bool) int {
	switch {
	case probeStrike(rows):
		return tierStrike
	case len(countedProbes(rows)) > 0:
		return tierProbed
	case len(rows) > 0 && rows[len(rows)-1].Source == metadb.ProbeFiling && rows[len(rows)-1].Slow != "":
		return tierFiledSlow
	case slowOnce:
		return tierSuspect
	}
	for _, p := range rows {
		if p.Slow != "" {
			return tierSuspect // slow in a probe that does not count (4 at a time)
		}
	}
	if len(rows) == 0 {
		return tierNever
	}
	return tierProbed
}

// probeTorrents plays ProbesPerRun filed torrents for a couple of minutes each, one at a time,
// and stores what each found (release_probes). Each torrent is probed once, whatever number
// of episodes it serves. A probe that found a torrent slow is repeated first in the next run,
// and a torrent slow in two in a row is slow on the next run's verdicts (judge), which the
// replacement pass acts on within its probe caps. The order (probeTier): those strikes, then
// torrents filed though slow, then those a playback or an old probe found slow once, then the
// ones never probed (season packs first, then the fewest seeders), then the longest since
// their last probe.
func (j *Job) probeTorrents(ctx context.Context, cfg Config, m *measured) {
	if j.d.ProbeSpeed == nil || cfg.ProbesPerRun <= 0 {
		return
	}
	hist, err := j.d.DB.ProbeHistories()
	if err != nil {
		j.logf("WARNING: could not read the speed probes: %v", err)
		return
	}
	last := func(h string) int64 {
		if rows := hist[h]; len(rows) > 0 {
			return rows[len(rows)-1].At
		}
		return 0
	}
	var hashes []string
	for h, rows := range m.byHash {
		if m.usenet[h] || len(h) != 40 || (j.d.Playing != nil && j.d.Playing(h)) {
			continue
		}
		// Already condemned, by its scrapes, playback or probes: the replacement pass has it.
		if m.findings[h].Verdict.unhealthy() {
			continue
		}
		if largest(rows).Size <= 0 {
			continue
		}
		hashes = append(hashes, h)
	}
	tier := map[string]int{}
	strike := map[string]bool{}
	for _, h := range hashes {
		tier[h] = probeTier(hist[h], m.slowOnce[h])
		strike[h] = tier[h] == tierStrike
	}
	// seeders: the latest scrape's, none last.
	seeders := func(h string) int {
		if hh := m.histories[h]; hh != nil && len(hh.Scrapes) > 0 {
			return hh.Scrapes[len(hh.Scrapes)-1].Seeders
		}
		return math.MaxInt
	}
	sort.Slice(hashes, func(a, b int) bool {
		ha, hb := hashes[a], hashes[b]
		if tier[ha] != tier[hb] {
			return tier[ha] < tier[hb]
		}
		if tier[ha] == tierNever {
			// A season pack serves many episodes: one probe answers for all of them.
			if pa, pb := len(m.byHash[ha]) > 1, len(m.byHash[hb]) > 1; pa != pb {
				return pa
			}
			if sa, sb := seeders(ha), seeders(hb); sa != sb {
				return sa < sb
			}
			if ea, eb := len(m.byHash[ha]), len(m.byHash[hb]); ea != eb {
				return ea > eb
			}
		}
		if pa, pb := m.played[ha], m.played[hb]; pa != pb {
			return pa
		}
		if x, y := last(ha), last(hb); x != y {
			return x < y
		}
		return ha < hb
	})
	picked := hashes[:min(len(hashes), cfg.ProbesPerRun)]
	probed, slow, unknown, again, confirmed := 0, 0, 0, 0, 0
	start := time.Now()
	for _, h := range picked {
		if ctx.Err() != nil {
			break
		}
		// The probes take hours: one that started playing since the list was made is left alone.
		if j.d.Playing != nil && j.d.Playing(h) {
			continue
		}
		r := largest(m.byHash[h])
		res, err := j.d.ProbeSpeed(ctx, h, r.FileIndex, r.Size)
		if ctx.Err() != nil {
			break
		}
		row := metadb.ProbeRow{Hash: h, At: j.d.Now().Unix(), Workers: ProbeWorkers, Source: metadb.ProbeRun}
		if err != nil {
			// No bitrate in the file's head: no pace, no verdict. Stored, so the rotation moves on.
			unknown++
		} else {
			probed++
			row.Slow, row.Bitrate, row.Waited, row.Longest = res.Slow, res.Bitrate, res.Waited, res.Longest
		}
		if strike[h] && err == nil {
			again++
		}
		if err := j.d.DB.AddProbe(row); err != nil {
			j.logf("WARNING: could not store the probe of %s: %v", h[:8], err)
		}
		hist[h] = append(hist[h], row)
		if res.Slow != "" && err == nil {
			slow++
			if probesSlow(hist[h]) {
				confirmed++
			}
			j.logf("  probe %s slow (%s): %s", h[:8], res.Slow, filepath.Base(r.Path))
		}
	}
	j.summary("speed probes: %d of %d torrents probed one at a time in %s, %d slow (%d of %d probed again slow twice in a row), %d without a bitrate",
		probed, len(hashes), time.Since(start).Round(time.Second), slow, confirmed, again, unknown)
}
