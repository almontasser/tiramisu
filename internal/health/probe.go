package health

import (
	"context"
	"path/filepath"
	"sort"
	"sync"
	"time"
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

// probeTorrents plays ProbesPerRun filed torrents for a couple of minutes each, the ones
// played lately first, then never probed, then the longest since their last probe, readWorkers at a time, and
// stores what each found. Log only for now: a probe is no verdict, so nothing is replaced on
// its word until its verdicts were compared with real playback.
func (j *Job) probeTorrents(ctx context.Context, cfg Config, m *measured) {
	if j.d.ProbeSpeed == nil || cfg.ProbesPerRun <= 0 {
		return
	}
	last, err := j.d.DB.LastProbes()
	if err != nil {
		j.logf("WARNING: could not read the speed probes: %v", err)
		return
	}
	var hashes []string
	for h, rows := range m.byHash {
		if m.usenet[h] || len(h) != 40 || (j.d.Playing != nil && j.d.Playing(h)) {
			continue
		}
		// Already condemned by its scrapes: the replacement pass has it.
		if v := m.findings[h].Verdict; v == Dead || v == Thin {
			continue
		}
		if largest(rows).Size <= 0 {
			continue
		}
		hashes = append(hashes, h)
	}
	// Played in the last 14 days first: those have a playback verdict to set the probe's
	// against. Then never probed, then the longest since a probe.
	sort.Slice(hashes, func(a, b int) bool {
		if pa, pb := m.played[hashes[a]], m.played[hashes[b]]; pa != pb {
			return pa
		}
		x, y := last[hashes[a]], last[hashes[b]]
		if x != y {
			return x < y
		}
		return hashes[a] < hashes[b]
	})
	picked := hashes[:min(len(hashes), cfg.ProbesPerRun)]
	work := make(chan string)
	var wg sync.WaitGroup
	var mu sync.Mutex
	probed, slow, unknown := 0, 0, 0
	start := time.Now()
	for range readWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for h := range work {
				r := largest(m.byHash[h])
				res, err := j.d.ProbeSpeed(ctx, h, r.FileIndex, r.Size)
				if ctx.Err() != nil {
					return
				}
				mu.Lock()
				if err != nil {
					unknown++
					mu.Unlock()
					continue
				}
				probed++
				if res.Slow != "" {
					slow++
				}
				mu.Unlock()
				if err := j.d.DB.AddProbe(h, j.d.Now(), res.Slow, res.Bitrate, res.Waited, res.Longest); err != nil {
					j.logf("WARNING: could not store the probe of %s: %v", h[:8], err)
				}
				if res.Slow != "" {
					j.logf("  probe %s slow (%s): %s", h[:8], res.Slow, filepath.Base(r.Path))
				}
			}
		}()
	}
	for _, h := range picked {
		if ctx.Err() != nil {
			break
		}
		work <- h
	}
	close(work)
	wg.Wait()
	j.summary("speed probes (log only): %d of %d torrents probed in %s, %d slow, %d without a bitrate",
		probed, len(hashes), time.Since(start).Round(time.Second), slow, unknown)
}
