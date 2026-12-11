package health

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"tiramisu/internal/library"
	"tiramisu/internal/metadb"
)

// AltMount's schedule by age at the last check: under 7 days, after the age capped at 6 h;
// 7 to 30 days, a day; older (or never dated), 90 days give or take 7; never under an hour.
func TestCheckStepFollowsAltMountsSchedule(t *testing.T) {
	filed := time.Unix(1_800_000_000, 0)
	cases := []struct {
		age  time.Duration
		want time.Duration
	}{
		{10 * time.Minute, time.Hour},
		{3 * time.Hour, 3 * time.Hour},
		{2 * day, 6 * time.Hour},
		{10 * day, day},
	}
	for _, c := range cases {
		if got := checkStep("x", filed, filed.Add(c.age)); got != c.want {
			t.Errorf("age %s: step %s; want %s", c.age, got, c.want)
		}
	}
	for _, f := range []time.Time{{}, filed} {
		got := checkStep(hashN(7), f, filed.Add(40*day))
		if got < 83*day || got > 97*day {
			t.Errorf("an old release (filed %v): step %s; want 90 days give or take 7", f.IsZero(), got)
		}
		if again := checkStep(hashN(7), f, filed.Add(40*day)); again != got {
			t.Errorf("the jitter changed between calls: %s, %s", got, again)
		}
	}
}

// Never checked and failed last are due at once; otherwise a check due before the next daily
// run is made now.
func TestCheckDue(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	filed := now.Add(-20 * day)
	at := func(d time.Duration, ok bool) []metadb.HealthPoint {
		return []metadb.HealthPoint{{At: now.Add(-d).Unix(), OK: ok}}
	}
	if ok, _ := checkDue("x", filed, nil, now); !ok {
		t.Error("never checked: not due")
	}
	if ok, _ := checkDue("x", filed, at(time.Hour, false), now); !ok {
		t.Error("failed an hour ago: not due")
	}
	if ok, _ := checkDue("x", filed, at(23*time.Hour, true), now); !ok {
		t.Error("checked yesterday at 20 days old: not due today")
	}
	if ok, _ := checkDue("x", now.Add(-200*day), at(10*day, true), now); ok {
		t.Error("an old release checked 10 days ago: due")
	}
}

// A run checks the Usenet releases due: a check that found a hole is stored failed, a server
// that did not answer stores nothing, a parked post is not checked. Two failed checks make the
// release holed (replaced, never by a dub, never dropped), even when its tail reads keep arriving.
func TestArticleChecksCondemnAfterTwoFailures(t *testing.T) {
	db := testDB(t)
	ok, holed, down, parked := hashN(1), hashN(2), hashN(3), hashN(4)
	st := &fakeStore{
		ids:     map[string]bool{ok: true, holed: true, down: true, parked: true},
		parked:  map[string]bool{parked: true},
		down:    map[string]bool{down: true},
		holedAt: map[string]bool{holed: true},
	}
	var items []library.Item
	for i, h := range []string{ok, holed, down, parked} {
		items = append(items, library.Item{Path: "/m/tv/Show (2020)/Season.01/Show_S01E0" + string(rune('1'+i)) + "_y.mkv", Hash: h})
	}
	c := &clock{now: time.Unix(1_800_000_000, 0)}
	st.filed = c.now.Add(-10 * day) // a day between checks
	var out bytes.Buffer
	j := New(Deps{DB: db, Config: func() Config { return Config{DryRun: true} },
		Library: func(kind string) ([]library.Item, error) {
			if kind == "tv" {
				return items, nil
			}
			return nil, nil
		},
		Usenet: st, Now: c.Now, Out: &out})
	j.scrapeWait = testScrapeWait
	for range 2 {
		if err := j.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		c.add(day)
	}
	hh, err := db.HealthHistories()
	if err != nil {
		t.Fatal(err)
	}
	if h := hh[ok]; h == nil || len(h.Checks) != 2 || !h.Checks[1].OK {
		t.Errorf("a whole release: checks %+v; want two that passed", h)
	}
	if h := hh[holed]; h == nil || len(h.Checks) != 2 || h.Checks[0].OK || h.Checks[1].OK || !h.Reads[len(h.Reads)-1].OK {
		t.Errorf("a release with a hole: %+v; want two failed checks beside reads that arrive", h)
	}
	if h := hh[down]; h != nil && len(h.Checks) > 0 {
		t.Errorf("a server down stored checks: %+v", h.Checks)
	}
	for _, id := range st.checks {
		if id == parked {
			t.Error("a parked post was checked")
		}
	}
	if f := judge(holed, verdictInputs{histories: hh, usenet: st.Listed}); f.Verdict != Holed {
		t.Errorf("two failed checks: verdict %q; want holed", f.Verdict)
	}
	if f := judge(ok, verdictInputs{histories: hh, usenet: st.Listed}); f.Verdict != "" {
		t.Errorf("a whole release: verdict %q", f.Verdict)
	}
}

// A release's checks keep its last KeepReads, and go with the release.
func TestChecksAreKeptAndPruned(t *testing.T) {
	db := testDB(t)
	h := hashN(9)
	for i := range 6 {
		if err := db.AddCheck(h, time.Unix(int64(1000+i), 0), i%2 == 0); err != nil {
			t.Fatal(err)
		}
	}
	hh, err := db.HealthHistories()
	if err != nil {
		t.Fatal(err)
	}
	if got := hh[h]; got == nil || len(got.Checks) != metadb.KeepReads || got.Checks[0].At != 1002 {
		t.Fatalf("checks kept %+v; want the last %d", got, metadb.KeepReads)
	}
	if _, err := db.PruneHealth(map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	if hh, _ = db.HealthHistories(); hh[h] != nil {
		t.Errorf("the checks of a release gone stayed: %+v", hh[h])
	}
}

// A run probes ProbesPerRun torrents, never probed first, and stores what each found; Usenet
// releases are never probed, and a probe changes no verdict.
func TestProbeRotation(t *testing.T) {
	db := testDB(t)
	tors := []string{hashN(11), hashN(12), hashN(13)}
	nntp := hashN(14)
	st := &fakeStore{ids: map[string]bool{nntp: true}}
	var items []library.Item
	for i, h := range append(append([]string{}, tors...), nntp) {
		items = append(items, library.Item{Path: "/m/tv/Show (2020)/Season.01/Show_S01E0" + string(rune('1'+i)) + "_y.mkv", Hash: h, Size: 1 << 30})
	}
	var mu sync.Mutex
	var probed []string
	c := &clock{now: time.Unix(1_800_000_000, 0)}
	var out bytes.Buffer
	j := New(Deps{DB: db, Config: func() Config { return Config{DryRun: true, ProbesPerRun: 2} },
		Library: func(kind string) ([]library.Item, error) {
			if kind == "tv" {
				return items, nil
			}
			return nil, nil
		},
		Usenet: st, Now: c.Now, Out: &out,
		ProbeSpeed: func(ctx context.Context, hash string, fileID int, size int64) (ProbeResult, error) {
			mu.Lock()
			probed = append(probed, hash)
			mu.Unlock()
			return ProbeResult{Slow: "reads waited 20% of the time", Bitrate: 1 << 20}, nil
		}})
	j.scrapeWait = testScrapeWait
	if err := db.AddProbe(tors[0], c.now.Add(-day), "", 1<<20, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := j.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	sort.Strings(probed)
	if want := []string{tors[1], tors[2]}; fmt.Sprint(probed) != fmt.Sprint(want) {
		t.Errorf("probed %v; want the two never probed %v", probed, want)
	}
	last, _ := db.LastProbes()
	if last[tors[1]] == 0 || last[nntp] != 0 {
		t.Errorf("stored probes %v", last)
	}
	if v := j.Source().Verdict(tors[1]); v == Slow {
		t.Errorf("a slow probe gave a verdict: %q", v)
	}
}

// A holed release is replaced like a slow one: unhealthy, but never a dub's or a drop's.
func TestHoledIsNotDead(t *testing.T) {
	if !Holed.unhealthy() || Holed.rank() != Slow.rank() || workRank(Holed, true) == workRank(Dead, true) {
		t.Errorf("holed: unhealthy %v, rank %d (slow %d)", Holed.unhealthy(), Holed.rank(), Slow.rank())
	}
}
