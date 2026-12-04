package engines

import (
	"testing"
	"time"
)

// feedPass runs one feed pass over ids against b: the indexers not set aside are asked, and
// those in fail fail. It returns the ids asked.
func feedPass(b *feedBackoff, ids []int, fail map[int]bool) []int {
	nolog := func(string, ...any) {}
	b.begin()
	var asked, failed []int
	for _, id := range ids {
		if b.skip(id, nolog) {
			continue
		}
		asked = append(asked, id)
		if fail[id] {
			failed = append(failed, id)
		}
	}
	b.end(failed, nolog)
	return asked
}

func TestFeedBackoff(t *testing.T) {
	all := []int{1, 2, 3, 4, 5}
	allFail := map[int]bool{1: true, 2: true, 3: true, 4: true, 5: true}
	t0 := time.Date(2026, 12, 4, 17, 52, 0, 0, time.UTC)

	type step struct {
		at    time.Duration // since t0
		fail  map[int]bool
		asked int // indexers asked in this pass
		level int // indexer 1's level after it
	}
	tests := []struct {
		name  string
		steps []step
	}{
		{"one timeout sets every indexer aside for 60 s only", []step{
			{0, allFail, 5, 1},
			{30 * time.Second, nil, 0, 1},
			{59 * time.Second, nil, 0, 1},
			{60 * time.Second, nil, 5, 0}, // asked again; the answer drops level 1 to 0
			{61 * time.Second, nil, 5, 0},
		}},
		{"repeated failures climb the ladder up to 24 h", []step{
			{0, allFail, 5, 1},
			{time.Minute, allFail, 5, 2},                 // 5 min
			{6 * time.Minute, allFail, 5, 3},             // 15 min
			{21 * time.Minute, allFail, 5, 4},            // 30 min
			{51 * time.Minute, allFail, 5, 5},            // 1 h
			{111 * time.Minute, allFail, 5, 6},           // 3 h
			{291 * time.Minute, allFail, 5, 7},           // 6 h
			{651 * time.Minute, allFail, 5, 8},           // 12 h
			{1371 * time.Minute, allFail, 5, 9},          // 24 h
			{2811 * time.Minute, allFail, 5, 9},          // stays at 24 h
			{2811*time.Minute + 23*time.Hour, nil, 0, 9}, // still aside
			{2811*time.Minute + 24*time.Hour, nil, 5, 8}, // back; one answer drops a level
		}},
		{"a success drops a level and clears the wait, as Sonarr's RecordSuccess", []step{
			{0, allFail, 5, 1},
			{time.Minute, allFail, 5, 2},
			{6 * time.Minute, allFail, 5, 3},
			{21 * time.Minute, nil, 5, 2},
			{22 * time.Minute, nil, 5, 1},     // not aside after an answer
			{23 * time.Minute, allFail, 5, 2}, // a new failure climbs from the lowered level: 5 min
			{27 * time.Minute, nil, 0, 2},
			{28 * time.Minute, nil, 5, 1},
			{29 * time.Minute, nil, 5, 0},
		}},
		{"only the failing indexer is set aside", []step{
			{0, map[int]bool{1: true}, 5, 1},
			{30 * time.Second, nil, 4, 1},
			{time.Minute, nil, 5, 0},
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			now := t0
			b := newFeedBackoff(func() time.Time { return now })
			for i, s := range tc.steps {
				now = t0.Add(s.at)
				asked := feedPass(b, all, s.fail)
				level := 0
				if st := b.status[1]; st != nil {
					level = st.level
				}
				if len(asked) != s.asked || level != s.level {
					t.Fatalf("step %d (+%s): asked %v, level %d; want %d asked, level %d",
						i, s.at, asked, level, s.asked, s.level)
				}
			}
		})
	}
}

// TestFeedBackoffWindows checks each level's wait against Sonarr's periods.
func TestFeedBackoffWindows(t *testing.T) {
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	b := newFeedBackoff(func() time.Time { return now })
	for level := 1; level < len(feedBackoffPeriods); level++ {
		if asked := feedPass(b, []int{7}, map[int]bool{7: true}); len(asked) != 1 {
			t.Fatalf("level %d: indexer not asked", level)
		}
		st := b.status[7]
		if st.level != level || st.skipUntil.Sub(now) != feedBackoffPeriods[level] {
			t.Fatalf("level %d: got %s at level %d", level, st.skipUntil.Sub(now), st.level)
		}
		now = st.skipUntil
	}
}
