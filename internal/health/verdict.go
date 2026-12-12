package health

import (
	"time"

	"tiramisu/internal/metadb"
)

// Verdict is what the health job concludes about a release.
type Verdict string

const (
	// Dead: a torrent with 0 seeders in the latest scrape and in one at least 3 days older; a
	// Usenet release whose last two reads failed, or an Easynews post this build cannot serve
	// (parked); a release past upstream's failure threshold.
	Dead Verdict = "dead"
	// Thin: a torrent with at most 2 seeders in both.
	Thin Verdict = "thin"
	// Slow: slow in real playback on two days of the last 14, or in the last two speed probes
	// of a torrent, from two runs (Finding.Probe); and neither dead nor thin.
	Slow Verdict = "slow"
	// Holed: a Usenet release whose last two article checks each found an article on no server.
	// It mostly plays, so it is replaced like a slow release: never by a dub, never dropped.
	Holed Verdict = "holed"
	// Low: at most 2 seeders in the latest scrape only, not yet confirmed. Not unhealthy: a
	// failed read of its middle counts as a failure instead.
	Low Verdict = "low"
)

// rank orders the work list: dead before slow before thin (design P13b section 3).
func (v Verdict) rank() int {
	switch v {
	case Dead:
		return 0
	case Slow, Holed:
		return 1
	case Thin:
		return 2
	}
	return 3
}

// unhealthy is what replacement is for.
func (v Verdict) unhealthy() bool { return v == Dead || v == Thin || v == Slow || v == Holed }

// From swarm-health.py: CONFIRM_AFTER and THIN.
const (
	confirmAfter = 3 * 24 * time.Hour
	thinSeeders  = 2
	// slowWindow is the slow window of the fork's GET /api/library/health (7490d34).
	slowWindow = 14 * 24 * time.Hour
)

// classify is swarm-health.py's classify for a torrent's scrapes, oldest first.
func classify(hist []metadb.HealthPoint) Verdict {
	if len(hist) == 0 {
		return ""
	}
	last := hist[len(hist)-1]
	if last.Seeders > thinSeeders {
		return ""
	}
	cut := last.At - int64(confirmAfter.Seconds())
	older, found := 0, false
	for i := len(hist) - 1; i >= 0; i-- {
		if hist[i].At <= cut {
			older, found = hist[i].Seeders, true
			break
		}
	}
	switch {
	case found && last.Seeders == 0 && older == 0:
		return Dead
	case found && older <= thinSeeders:
		return Thin
	}
	return Low
}

// usenetDead is swarm-health.py's usenet_dead: the last two reads failed.
func usenetDead(reads []metadb.HealthPoint) bool {
	n := len(reads)
	return n >= 2 && !reads[n-1].OK && !reads[n-2].OK
}

// Finding is one release's verdict with what it rests on.
type Finding struct {
	Hash    string  `json:"hash"`
	Verdict Verdict `json:"verdict"`
	Usenet  bool    `json:"usenet"`
	Seeders *int    `json:"seeders,omitempty"` // the latest scrape's, for a torrent
	Reason  string  `json:"reason"`
	// Probe: slow on the word of its speed probes alone, not of real playback. Such
	// replacements have a cap of their own a run (Config.ProbeEpisodesPerRun, ProbeFilmsPerRun).
	Probe bool `json:"probe,omitempty"`
}

// verdictInputs is everything a verdict is computed from.
type verdictInputs struct {
	histories map[string]*metadb.HealthHistory
	usenet    func(hash string) bool // a filed Usenet release
	parked    func(hash string) bool // an Easynews post this build cannot serve
	failed    map[string]bool        // past upstream's failure threshold
	slow      map[string]bool
	probes    map[string][]metadb.ProbeRow // the speed probes of each torrent, oldest first
}

// judge gives one filed release its verdict: "" when healthy or unknown.
func judge(hash string, in verdictInputs) Finding {
	f := Finding{Hash: hash}
	switch {
	case in.usenet != nil && in.usenet(hash):
		f.Usenet = true
		switch {
		case in.parked != nil && in.parked(hash):
			f.Verdict, f.Reason = Dead, "an Easynews post this build cannot serve"
		case in.histories[hash] != nil && usenetDead(in.histories[hash].Reads):
			f.Verdict, f.Reason = Dead, "its last two reads failed"
		case in.histories[hash] != nil && checksFailed(in.histories[hash].Checks):
			f.Verdict, f.Reason = Holed, "its last two article checks found an article on no server"
		}
	default:
		if hh := in.histories[hash]; hh != nil && len(hh.Scrapes) > 0 {
			n := hh.Scrapes[len(hh.Scrapes)-1].Seeders
			f.Seeders = &n
			switch f.Verdict = classify(hh.Scrapes); f.Verdict {
			case Dead:
				f.Reason = "0 seeders now and 3 days before"
			case Thin:
				f.Reason = "at most 2 seeders now and 3 days before"
			case Low:
				f.Reason = "at most 2 seeders in the latest scrape"
			}
		}
	}
	if f.Verdict != Dead && in.failed[hash] {
		f.Verdict, f.Reason = Dead, "past upstream's failure threshold"
	}
	if (f.Verdict == "" || f.Verdict == Low) && in.slow[hash] {
		f.Verdict, f.Reason = Slow, "slow in playback on two days of the last 14"
	}
	if (f.Verdict == "" || f.Verdict == Low) && !f.Usenet && probesSlow(in.probes[hash]) {
		f.Verdict, f.Reason, f.Probe = Slow, "its last two speed probes, in two runs, were slow", true
	}
	return f
}
