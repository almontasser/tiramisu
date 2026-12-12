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
	running, most := 0, 0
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
			running++
			most = max(most, running)
			mu.Unlock()
			time.Sleep(5 * time.Millisecond)
			mu.Lock()
			running--
			mu.Unlock()
			return ProbeResult{Slow: "reads waited 20% of the time", Bitrate: 1 << 20}, nil
		}})
	j.scrapeWait = testScrapeWait
	if err := db.AddProbe(metadb.ProbeRow{Hash: tors[0], At: c.now.Add(-day).Unix(), Bitrate: 1 << 20, Workers: ProbeWorkers}); err != nil {
		t.Fatal(err)
	}
	if err := j.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	sort.Strings(probed)
	if want := []string{tors[1], tors[2]}; fmt.Sprint(probed) != fmt.Sprint(want) {
		t.Errorf("probed %v; want the two never probed %v", probed, want)
	}
	if most != 1 {
		t.Errorf("%d probes ran at once; want one at a time", most)
	}
	hist, _ := db.ProbeHistories()
	if len(hist[tors[1]]) != 1 || len(hist[nntp]) != 0 {
		t.Errorf("stored probes %v", hist)
	}
	if p := hist[tors[1]][0]; p.Workers != ProbeWorkers || p.Source != metadb.ProbeRun || p.Slow == "" {
		t.Errorf("stored probe %+v", p)
	}
	if v := j.Source().Verdict(tors[1]); v == Slow {
		t.Errorf("a slow probe gave a verdict: %q", v)
	}
}

// Only the job's own probes, run one at a time, with a verdict, count; two slow ones in a row
// are what a verdict needs, and a single slow one is a strike the next run probes again.
func TestCountedProbes(t *testing.T) {
	run := func(slow string) metadb.ProbeRow {
		return metadb.ProbeRow{Slow: slow, Bitrate: 1 << 20, Workers: ProbeWorkers, Source: metadb.ProbeRun}
	}
	legacy := metadb.ProbeRow{Slow: "a read gave up", Bitrate: 1 << 20, Workers: 0, Source: metadb.ProbeRun}
	filing := metadb.ProbeRow{Slow: "a read gave up", Bitrate: 1 << 20, Workers: ProbeWorkers, Source: metadb.ProbeFiling}
	unknown := metadb.ProbeRow{Workers: ProbeWorkers, Source: metadb.ProbeRun}
	cases := []struct {
		name         string
		rows         []metadb.ProbeRow
		slow, strike bool
	}{
		{"none", nil, false, false},
		{"one slow", []metadb.ProbeRow{run("x")}, false, true},
		{"two slow", []metadb.ProbeRow{run("x"), run("y")}, true, false},
		{"slow, fast", []metadb.ProbeRow{run("x"), run("")}, false, false},
		{"fast, slow", []metadb.ProbeRow{run(""), run("x")}, false, true},
		{"a legacy slow row is no strike", []metadb.ProbeRow{legacy, run("x")}, false, true},
		{"legacy rows alone", []metadb.ProbeRow{legacy, legacy}, false, false},
		{"a filing probe is no strike", []metadb.ProbeRow{filing, run("x")}, false, true},
		{"no bitrate is skipped", []metadb.ProbeRow{run("x"), unknown, run("y")}, true, false},
	}
	for _, c := range cases {
		if got := probesSlow(c.rows); got != c.slow {
			t.Errorf("%s: probesSlow %v; want %v", c.name, got, c.slow)
		}
		if got := probeStrike(c.rows); got != c.strike {
			t.Errorf("%s: probeStrike %v; want %v", c.name, got, c.strike)
		}
	}
}

// A torrent whose last probe was slow is probed again first in the next run; a probe that
// found no bitrate is stored, so the rotation moves past it.
func TestProbeStrikeFirst(t *testing.T) {
	db := testDB(t)
	tors := []string{hashN(21), hashN(22), hashN(23)}
	var items []library.Item
	for i, h := range tors {
		items = append(items, library.Item{Path: "/m/tv/Show (2020)/Season.01/Show_S01E0" + string(rune('1'+i)) + "_y.mkv", Hash: h, Size: 1 << 30})
	}
	c := &clock{now: time.Unix(1_800_000_000, 0)}
	var probed []string
	j := New(Deps{DB: db, Config: func() Config { return Config{DryRun: true, ProbesPerRun: 2} },
		Library: func(kind string) ([]library.Item, error) {
			if kind == "tv" {
				return items, nil
			}
			return nil, nil
		},
		Now: c.Now,
		ProbeSpeed: func(ctx context.Context, hash string, fileID int, size int64) (ProbeResult, error) {
			probed = append(probed, hash)
			if hash == tors[0] {
				return ProbeResult{}, fmt.Errorf("no bitrate")
			}
			return ProbeResult{Slow: "a read gave up", Bitrate: 1 << 20}, nil
		}})
	j.scrapeWait = testScrapeWait
	// tors[2] was probed slow once, long ago: it heads the list though tors[0] and tors[1] never were.
	if err := db.AddProbe(metadb.ProbeRow{Hash: tors[2], At: c.now.Add(-3 * day).Unix(), Slow: "a read gave up", Bitrate: 1 << 20,
		Workers: ProbeWorkers, Source: metadb.ProbeRun}); err != nil {
		t.Fatal(err)
	}
	if err := j.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := []string{tors[2], tors[0]}; fmt.Sprint(probed) != fmt.Sprint(want) {
		t.Errorf("probed %v; want the strike first, then one never probed %v", probed, want)
	}
	hist, _ := db.ProbeHistories()
	if rows := hist[tors[0]]; len(rows) != 1 || !rows[0].Unknown() {
		t.Errorf("a probe without a bitrate: stored %+v; want one row with no verdict", rows)
	}
	if !probesSlow(hist[tors[2]]) {
		t.Errorf("two slow probes in a row: %+v", hist[tors[2]])
	}
	// The next run moves on to the one not yet probed.
	probed = nil
	c.add(day)
	if err := j.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(probed) == 0 || probed[0] != tors[1] {
		t.Errorf("second run probed %v; want %s first", probed, tors[1][:8])
	}
}

// A holed release is replaced like a slow one: unhealthy, but never a dub's or a drop's.
func TestHoledIsNotDead(t *testing.T) {
	if !Holed.unhealthy() || Holed.rank() != Slow.rank() || workRank(Holed, true) == workRank(Dead, true) {
		t.Errorf("holed: unhealthy %v, rank %d (slow %d)", Holed.unhealthy(), Holed.rank(), Slow.rank())
	}
}

// The probe order: the strike, then a torrent filed though slow, then one slow once in
// playback, then the never probed (season packs first, then the fewest seeders), then the rest
// by their last probe. A pack is probed once for all its episodes.
func TestProbeOrder(t *testing.T) {
	db := testDB(t)
	c := &clock{now: time.Unix(1_800_000_000, 0)}
	var (
		items  []library.Item
		strike = hashN(31) // slow in its last counted probe
		filed  = hashN(32) // filed though its filing probe was slow
		played = hashN(33) // slow once in playback (b9266f45's case)
		pack   = hashN(34) // a season pack never probed, many seeders
		few    = hashN(35) // a single never probed, few seeders
		many   = hashN(36) // a single never probed, many seeders
		old    = hashN(37) // probed fast in a counted probe
	)
	ep := 0
	add := func(h string, n int) {
		for i := 0; i < n; i++ {
			ep++
			items = append(items, library.Item{Path: fmt.Sprintf("/m/tv/Show (2020)/Season.01/Show_S01E%02d_y.mkv", ep), Hash: h, Size: 1 << 30})
		}
	}
	for _, h := range []string{strike, filed, played, few, many, old} {
		add(h, 1)
	}
	add(pack, 3)
	db.AddScrapes(c.now.Add(-day), map[string]metadb.ScrapeCount{
		strike: {Seeders: 40}, filed: {Seeders: 40}, played: {Seeders: 22}, pack: {Seeders: 90},
		few: {Seeders: 5}, many: {Seeders: 60}, old: {Seeders: 40},
	})
	db.AddProbe(metadb.ProbeRow{Hash: strike, At: c.now.Add(-day).Unix(), Slow: "a read gave up", Bitrate: 1, Workers: ProbeWorkers, Source: metadb.ProbeRun})
	db.AddProbe(metadb.ProbeRow{Hash: filed, At: c.now.Add(-day).Unix(), Slow: "a read gave up", Bitrate: 1, Workers: ProbeWorkers, Source: metadb.ProbeFiling})
	db.AddProbe(metadb.ProbeRow{Hash: old, At: c.now.Add(-2 * day).Unix(), Bitrate: 1, Workers: ProbeWorkers, Source: metadb.ProbeRun})
	db.RecordPlayback(played, true, 24971, c.now.Add(-day))

	var probed []string
	j := New(Deps{DB: db, Config: func() Config { return Config{DryRun: true, ProbesPerRun: 10} },
		Library: func(kind string) ([]library.Item, error) {
			if kind == "tv" {
				return items, nil
			}
			return nil, nil
		},
		Now: c.Now,
		ProbeSpeed: func(ctx context.Context, hash string, fileID int, size int64) (ProbeResult, error) {
			probed = append(probed, hash)
			return ProbeResult{Bitrate: 1 << 20}, nil
		}})
	j.scrapeWait = testScrapeWait
	if err := j.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{strike, filed, played, pack, few, many, old}
	if fmt.Sprint(probed) != fmt.Sprint(want) {
		t.Errorf("probed %v\nwant   %v", probed, want)
	}
}
