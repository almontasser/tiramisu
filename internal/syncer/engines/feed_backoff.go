package engines

import (
	"sort"
	"time"
)

// feedBackoffPeriods is Sonarr's escalation for a failing indexer, level 0 first: 0, 1, 5,
// 15 and 30 minutes, then 1, 3, 6, 12 and 24 hours (Sonarr/Sonarr develop,
// src/NzbDrone.Core/ThingiProvider/Status/EscalationBackOff.cs, Periods).
var feedBackoffPeriods = []time.Duration{0, time.Minute, 5 * time.Minute, 15 * time.Minute,
	30 * time.Minute, time.Hour, 3 * time.Hour, 6 * time.Hour, 12 * time.Hour, 24 * time.Hour}

// feedIndexerStatus is one indexer's place on the ladder: Sonarr's EscalationLevel and
// DisabledTill.
type feedIndexerStatus struct {
	level     int
	skipUntil time.Time
	logged    bool // the return after skipUntil was logged
}

// feedBackoff sets aside, for a while, the indexers whose recent-releases query failed, as
// Sonarr's ProviderStatusServiceBase does for every indexer (IndexerStatusService overrides
// none of it). Prowlarr's answer does not say why an indexer failed, so a timeout and an
// indexer that refuses the empty query (The Pirate Bay answers it with 400) climb the same
// ladder; the second reaches the 24-hour level after about a day of failures. Sonarr's 15-minute
// startup grace is left out. The state is in memory: a restart clears it.
type feedBackoff struct {
	now    func() time.Time
	status map[int]*feedIndexerStatus
	asked  map[int]bool // the indexers this pass queries
}

func newFeedBackoff(now func() time.Time) *feedBackoff {
	if now == nil {
		now = time.Now
	}
	return &feedBackoff{now: now, status: map[int]*feedIndexerStatus{}}
}

// begin starts a pass: skip, called once per indexer, then reports whether it stays out.
func (b *feedBackoff) begin() { b.asked = map[int]bool{} }

// skip reports an indexer still inside its back-off; any other one counts as asked.
func (b *feedBackoff) skip(id int, logf func(string, ...any)) bool {
	st := b.status[id]
	if st != nil && b.now().Before(st.skipUntil) {
		return true
	}
	if st != nil && st.level > 0 && !st.logged {
		st.logged = true
		logf("[Feed] indexer %d is back in the feed after its back-off (level %d)", id, st.level)
	}
	b.asked[id] = true
	return false
}

// end records the pass: each failed indexer climbs a level (the first failure takes level 1,
// as Sonarr's RecordFailure does) and is set aside for that level's period; each asked indexer
// that answered drops one level and is no longer set aside (Sonarr's RecordSuccess).
func (b *feedBackoff) end(failed []int, logf func(string, ...any)) {
	bad := map[int]bool{}
	for _, id := range failed {
		bad[id] = true
	}
	ids := make([]int, 0, len(b.asked))
	for id := range b.asked {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	now := b.now()
	for _, id := range ids {
		st := b.status[id]
		if bad[id] {
			if st == nil {
				st = &feedIndexerStatus{}
				b.status[id] = st
			}
			st.level = min(st.level+1, len(feedBackoffPeriods)-1)
			st.skipUntil = now.Add(feedBackoffPeriods[st.level])
			st.logged = false
			logf("[Feed] indexer %d failed its recent-releases query: set aside at level %d until %s",
				id, st.level, st.skipUntil.Format(time.RFC3339))
			continue
		}
		if st == nil || st.level == 0 {
			continue
		}
		st.level--
		st.skipUntil = time.Time{}
		logf("[Feed] indexer %d answered again: back-off level %d", id, st.level)
		if st.level == 0 {
			delete(b.status, id)
		}
	}
}
