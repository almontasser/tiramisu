package collector

import (
	"testing"
	"time"

	"tiramisu/internal/usenet"
)

// Rates are measured over the last 5 s of samples; a read reborn after expiry counts from 0.
func TestUsenetRatesOverFiveSeconds(t *testing.T) {
	c := New(nil, "", "", "", "", "", 0, 0, "")
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	started := t0.Add(-time.Minute)
	snap := func(dt time.Duration, total, read int64, started time.Time) usenet.Snapshot {
		return usenet.Snapshot{Time: t0.Add(dt), Total: total, Today: total,
			Servers: []usenet.ServerStat{{Host: "news.example.com", InUse: 2, Limit: 60}},
			Reads:   []usenet.ReadStat{{ID: "r", Name: "Film", Bytes: read, Conns: 2, Started: started, Last: t0.Add(dt)}}}
	}
	counts := func() (int, int) { return 7, 3 }

	c.applyUsenet(snap(0, 0, 0, started), counts)
	if s := c.Usenet(); s.RateBps != 0 || !s.Enabled || *s.ReleasesFiled != 7 || *s.ReleasesParked != 3 {
		t.Fatalf("first sample: %+v", s)
	}
	c.applyUsenet(snap(2500*time.Millisecond, 25_000_000, 20_000_000, started), counts)
	if s := c.Usenet(); s.RateBps != 10_000_000 || s.Active[0].RateBps != 8_000_000 {
		t.Fatalf("2.5 s: rate %d, read %d; want 10 MB/s and 8 MB/s", s.RateBps, s.Active[0].RateBps)
	}
	c.applyUsenet(snap(5*time.Second, 50_000_000, 40_000_000, started), counts)
	if s := c.Usenet(); s.RateBps != 10_000_000 || s.Active[0].RateBps != 8_000_000 {
		t.Fatalf("5 s: rate %d, read %d", s.RateBps, s.Active[0].RateBps)
	}
	// From now on the base is the sample 5 s back, not the first one.
	c.applyUsenet(snap(7500*time.Millisecond, 55_000_000, 45_000_000, started), counts)
	if s := c.Usenet(); s.RateBps != 6_000_000 || s.Active[0].RateBps != 5_000_000 {
		t.Fatalf("7.5 s: rate %d, read %d; want 6 MB/s and 5 MB/s over 2.5-7.5 s", s.RateBps, s.Active[0].RateBps)
	}
	// The read expired and started again: its counter restarted.
	c.applyUsenet(snap(10*time.Second, 60_000_000, 1_000_000, t0.Add(9*time.Second)), counts)
	if s := c.Usenet(); s.Active[0].RateBps != 200_000 {
		t.Fatalf("a new burst: read %d; want 1 MB over 5 s", s.Active[0].RateBps)
	}
	if n := len(c.usenet.samples); n > 4 {
		t.Errorf("%d samples kept; want a window's worth", n)
	}
}

// Without servers the panel is off, and the lists are [] rather than null.
func TestUsenetDisabledWithoutServers(t *testing.T) {
	c := New(nil, "", "", "", "", "", 0, 0, "")
	if s := c.Usenet(); s.Enabled {
		t.Fatal("enabled before SetUsenet")
	}
	c.SetUsenet(usenet.NewStats(nil), nil)
	s := c.Usenet()
	if s.Enabled || s.Servers == nil || s.Active == nil || s.Failures == nil || s.ReleasesFiled != nil {
		t.Fatalf("no servers: %+v", s)
	}
}

// A tick a little early still measures over the sample 5 s back, not the one before it.
func TestUsenetRateToleratesTickJitter(t *testing.T) {
	c := New(nil, "", "", "", "", "", 0, 0, "")
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	for i, total := range []int64{0, 10_000_000, 20_000_000, 30_000_000} {
		dt := time.Duration(i) * 2500 * time.Millisecond
		if i == 3 {
			dt -= 3 * time.Millisecond // 7.497 s: the 2.5 s sample is 4.997 s back
		}
		c.applyUsenet(usenet.Snapshot{Time: t0.Add(dt), Total: total}, nil)
	}
	if got := c.Usenet().RateBps; got < 3_990_000 || got > 4_010_000 {
		t.Errorf("rate %d; want ~4 MB/s over the last ~5 s", got)
	}
}
