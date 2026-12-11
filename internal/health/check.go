package health

import (
	"context"
	"errors"
	"hash/fnv"
	"math/rand/v2"
	"sort"
	"time"

	"tiramisu/internal/metadb"
	"tiramisu/internal/usenet"
)

// The article check of filed Usenet releases is AltMount's health check (javi11/altmount at
// 874e247): a STAT sample of every posted file's articles, no download.
const (
	// checkPercent is AltMount's default health sample (internal/config/manager.go:2360).
	checkPercent = 5
	// The recheck schedule by the release's age at its last check
	// (internal/health/scheduler.go:8-55): under 7 days, after its age capped at 6 h; 7 to
	// 30 days, after 24 h; older, after 90 days, give or take 7.
	checkYoung      = 7 * 24 * time.Hour
	checkYoungCap   = 6 * time.Hour
	checkMiddle     = 30 * 24 * time.Hour
	checkMiddleStep = 24 * time.Hour
	checkOldStep    = 90 * 24 * time.Hour
	checkOldJitter  = 7 * 24 * time.Hour
	// checkMinStep is AltMount's minimum gap between two checks (scheduler.go).
	checkMinStep = time.Hour
	// checkRunSlack: the job runs once a day, so a check due before the next run is made now.
	checkRunSlack = 12 * time.Hour
)

// checkStep is how long after a check at last the next one is due, for a release filed at
// filed (zero: an old one) and the id that seeds its jitter.
func checkStep(id string, filed, last time.Time) time.Duration {
	age := last.Sub(filed)
	switch {
	case filed.IsZero():
		age = checkMiddle + 1
	case age < 0:
		age = 0
	}
	var step time.Duration
	switch {
	case age < checkYoung:
		step = min(age, checkYoungCap)
	case age < checkMiddle:
		step = checkMiddleStep
	default:
		h := fnv.New64a()
		h.Write([]byte(id))
		jitter := time.Duration(h.Sum64()%uint64(2*checkOldJitter+1)) - checkOldJitter
		step = checkOldStep + jitter
	}
	return max(step, checkMinStep)
}

// checkDue says whether a release's article check is due at now, and how overdue it is (for
// the order): never checked, or its last check failed (a failed one is checked again at once,
// so two in a row condemn it within a day), or its step has passed.
func checkDue(id string, filed time.Time, checks []metadb.HealthPoint, now time.Time) (bool, time.Duration) {
	if len(checks) == 0 {
		return true, time.Duration(1 << 62)
	}
	last := checks[len(checks)-1]
	at := time.Unix(last.At, 0)
	if !last.OK {
		return true, time.Duration(1 << 61)
	}
	due := at.Add(checkStep(id, filed, at))
	return !now.Add(checkRunSlack).Before(due), now.Sub(due)
}

// checkUsenet checks the articles of the Usenet releases due, the most overdue first, one
// release at a time (AltMount runs one health job, manager.go:2359; nzbdav one item,
// HealthCheckService.cs:67-75), each release's sample asked filing's parallel count at a time.
// Only an article on no server fails a check; a server that did not answer stores nothing,
// and the release stays due.
func (j *Job) checkUsenet(ctx context.Context, m *measured) {
	if j.d.Usenet == nil {
		return
	}
	now := j.d.Now()
	type due struct {
		id   string
		late time.Duration
	}
	var work []due
	for id := range m.usenet {
		if j.d.Usenet.Parked(id) || (j.d.Playing != nil && j.d.Playing(id)) {
			continue
		}
		ref, ok := j.d.Usenet.Info(id)
		if !ok {
			continue
		}
		var checks []metadb.HealthPoint
		if hh := m.histories[id]; hh != nil {
			checks = hh.Checks
		}
		if ok, late := checkDue(id, ref.Filed, checks, now); ok {
			work = append(work, due{id, late})
		}
	}
	sort.Slice(work, func(a, b int) bool {
		if work[a].late != work[b].late {
			return work[a].late > work[b].late
		}
		return work[a].id < work[b].id
	})
	rnd := rand.New(rand.NewPCG(uint64(now.UnixNano()), 0))
	checked, failed, unknown := 0, 0, 0
	start := time.Now()
	for _, w := range work {
		if ctx.Err() != nil {
			break
		}
		err := j.d.Usenet.CheckSample(ctx, w.id, checkPercent, rnd)
		if ctx.Err() != nil {
			break
		}
		ok := err == nil
		switch {
		case ok:
		case errors.Is(err, usenet.ErrNoArticle):
			failed++
			j.logf("  check %s: %s", w.id[:8], errString(err))
		default:
			unknown++
			continue
		}
		checked++
		if err := j.d.DB.AddCheck(w.id, j.d.Now(), ok); err != nil {
			j.logf("WARNING: could not store the check of %s: %v", w.id[:8], err)
		}
	}
	holed := 0
	for _, f := range m.findings {
		if f.Verdict == Holed {
			holed++
		}
	}
	j.summary("article checks: %d of %d Usenet releases due, %d checked in %s, %d with an article on no server, %d without an answer; %d holed (two failed checks)",
		len(work), len(m.usenet), checked, time.Since(start).Round(time.Second), failed, unknown, holed)
}

// checksFailed is the Usenet dead rule for article checks, as usenetDead is for reads: the
// last two failed.
func checksFailed(checks []metadb.HealthPoint) bool {
	n := len(checks)
	return n >= 2 && !checks[n-1].OK && !checks[n-2].OK
}
