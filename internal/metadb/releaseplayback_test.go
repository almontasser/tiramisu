package metadb

import (
	"path/filepath"
	"testing"
	"time"
)

// Slow on two days, at least 24 h apart, within the window: same-evening repeats count once.
func TestSlowReleasesWindow(t *testing.T) {
	d, err := New(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	t0 := time.Unix(1_800_000_000, 0)
	day := 24 * time.Hour
	rec := func(hash string, slow bool, stall int64, at time.Time) {
		t.Helper()
		if err := d.RecordPlayback(hash, slow, stall, at); err != nil {
			t.Fatal(err)
		}
	}
	listed := func(at time.Time) map[string]ReleasePlayback {
		t.Helper()
		rows, err := d.SlowReleases(at.Add(-14 * day))
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]ReleasePlayback{}
		for _, r := range rows {
			out[r.Hash] = r
		}
		return out
	}

	rec("AAAA", true, 12000, t0)
	rec("AAAA", true, 30000, t0.Add(2*time.Hour)) // the same evening: not a second day
	rec("cccc", false, 3000, t0)
	rec("cccc", false, 9000, t0.Add(time.Hour))
	rec("bbbb", true, 11000, t0.Add(-20*day))
	rec("bbbb", true, 11000, t0) // the day before it is out of the window
	if got := listed(t0.Add(3 * time.Hour)); len(got) != 0 {
		t.Fatalf("listed %v, want none", got)
	}

	rec("AAAA", false, 0, t0.Add(day))
	rec("AAAA", true, 15000, t0.Add(25*time.Hour))
	rec("bbbb", true, 11000, t0.Add(2*day))
	got := listed(t0.Add(2 * day))
	a, b := got["aaaa"], got["bbbb"]
	if len(got) != 2 || a.Sessions != 4 || a.SlowSessions != 2 || a.WorstStallMS != 30000 ||
		a.PrevSlow != t0.Unix() || a.LastSlow != t0.Add(25*time.Hour).Unix() || b.SlowSessions != 3 {
		t.Fatalf("listed %+v", got)
	}
	if got := listed(t0.Add(14*day - time.Hour)); len(got) != 2 {
		t.Fatalf("listed %v, want both until day 0 leaves the window", got)
	}
	if got := listed(t0.Add(15 * day)); len(got) != 0 {
		t.Fatalf("listed %v, want none once day 0 left the window", got)
	}
}
