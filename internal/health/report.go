package health

import (
	"sort"

	"tiramisu/internal/metadb"
)

// Report is GET /api/library/health: the releases slow in playback (the fork's answer, now
// under slow), the dead and thin ones by the last measurements, and the last run with its
// summary lines verbatim, for the stack's Telegram cron.
type Report struct {
	Slow  []metadb.ReleasePlayback `json:"slow"`
	Dead  []Finding                `json:"dead"`
	Thin  []Finding                `json:"thin"`
	Holed []Finding                `json:"holed"`
	// ProbeSlow are the torrents slow in their last two speed probes, by the last verdicts.
	ProbeSlow []Finding `json:"probe_slow"`
	LastRun   *LastRun  `json:"last_run"`
}

// Report builds the answer of GET /api/library/health.
func (j *Job) Report() (Report, error) {
	r := Report{Dead: []Finding{}, Thin: []Finding{}, Holed: []Finding{}, ProbeSlow: []Finding{}}
	slow, err := j.d.DB.SlowReleases(j.d.Now().Add(-slowWindow))
	if err != nil {
		return r, err
	}
	r.Slow = slow
	for _, f := range j.source.Findings() {
		switch f.Verdict {
		case Dead:
			r.Dead = append(r.Dead, f)
		case Thin:
			r.Thin = append(r.Thin, f)
		case Holed:
			r.Holed = append(r.Holed, f)
		case Slow:
			if f.Probe {
				r.ProbeSlow = append(r.ProbeSlow, f)
			}
		}
	}
	for _, l := range [][]Finding{r.Dead, r.Thin, r.Holed, r.ProbeSlow} {
		sort.Slice(l, func(a, b int) bool { return l[a].Hash < l[b].Hash })
	}
	if lr, ok := j.Last(); ok {
		r.LastRun = &lr
	}
	return r, nil
}
