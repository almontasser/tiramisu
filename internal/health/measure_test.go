package health

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tiramisu/internal/library"
	"tiramisu/internal/metadb"
	"tiramisu/internal/usenet"
	"tiramisu/internal/usenetstore"
)

const day = 24 * time.Hour

func pts(pairs ...[2]int64) []metadb.HealthPoint {
	out := make([]metadb.HealthPoint, len(pairs))
	for i, p := range pairs {
		out[i] = metadb.HealthPoint{At: p[0], Seeders: int(p[1])}
	}
	return out
}

// The verdict rules of swarm-health.py's test_swarm_health.py, one for one.
func TestClassify(t *testing.T) {
	D := int64(day.Seconds())
	for _, tc := range []struct {
		hist []metadb.HealthPoint
		want Verdict
	}{
		{nil, ""},
		{pts([2]int64{10 * D, 0}), Low},
		{pts([2]int64{0, 0}, [2]int64{2 * D, 0}), Low}, // only 2 days apart
		{pts([2]int64{0, 0}, [2]int64{3 * D, 0}), Dead},
		{pts([2]int64{0, 1}, [2]int64{3 * D, 0}), Thin},
		{pts([2]int64{0, 9}, [2]int64{1 * D, 2}, [2]int64{4 * D, 2}), Thin}, // the newest one 3 days older counts
		{pts([2]int64{0, 2}, [2]int64{1 * D, 9}, [2]int64{4 * D, 2}), Low},  // ... and it had 9 then
		{pts([2]int64{0, 30}, [2]int64{4 * D, 1}), Low},                     // it was healthy then
		{pts([2]int64{0, 0}, [2]int64{4 * D, 3}), ""},                       // 3 seeders now: healthy
	} {
		if got := classify(tc.hist); got != tc.want {
			t.Errorf("classify(%v) = %q, want %q", tc.hist, got, tc.want)
		}
	}
}

func TestUsenetDeadAfterTwoFailedReadsInARow(t *testing.T) {
	r := func(ok ...bool) []metadb.HealthPoint {
		out := make([]metadb.HealthPoint, len(ok))
		for i, o := range ok {
			out[i] = metadb.HealthPoint{At: int64(i), OK: o}
		}
		return out
	}
	if usenetDead(r(false)) || usenetDead(r(false, true)) {
		t.Error("dead after one failed read")
	}
	if !usenetDead(r(true, false, false)) {
		t.Error("not dead after two failed reads in a row")
	}
}

// Slow marks a healthy or low release slow, never a dead or thin one; upstream's threshold
// makes any release dead; a parked Easynews post is dead with no read at all.
func TestJudge(t *testing.T) {
	D := int64(day.Seconds())
	in := verdictInputs{
		histories: map[string]*metadb.HealthHistory{
			"low":  {Scrapes: pts([2]int64{0, 2})},
			"dead": {Scrapes: pts([2]int64{0, 0}, [2]int64{3 * D, 0})},
			"thin": {Scrapes: pts([2]int64{0, 1}, [2]int64{3 * D, 1})},
			"ok":   {Scrapes: pts([2]int64{0, 40})},
		},
		usenet: func(h string) bool { return strings.HasPrefix(h, "nntp") },
		parked: func(h string) bool { return h == "nntp-parked" },
		failed: map[string]bool{"ok": true},
		slow:   map[string]bool{"low": true, "dead": true, "thin": true, "fine": true},
	}
	for h, want := range map[string]Verdict{"low": Slow, "dead": Dead, "thin": Thin, "fine": Slow, "ok": Dead,
		"nntp-parked": Dead, "nntp-fine": ""} {
		if got := judge(h, in).Verdict; got != want {
			t.Errorf("%s: %q, want %q", h, got, want)
		}
	}
}

func TestScrapePackets(t *testing.T) {
	req := connectRequest(7)
	if binary.BigEndian.Uint64(req) != bep15Magic || binary.BigEndian.Uint32(req[8:]) != 0 || binary.BigEndian.Uint32(req[12:]) != 7 {
		t.Fatalf("connect request % x", req)
	}
	ans := make([]byte, 16)
	binary.BigEndian.PutUint32(ans[4:], 7)
	binary.BigEndian.PutUint64(ans[8:], 0xabc)
	if cid, err := parseConnect(ans, 7); err != nil || cid != 0xabc {
		t.Fatalf("connect answer: %x %v", cid, err)
	}
	if _, err := parseConnect(ans, 8); err == nil {
		t.Error("another transaction's answer taken")
	}
	var h [20]byte
	h[0] = 1
	req = scrapeRequest(0xabc, 9, [][20]byte{h, h})
	if len(req) != 16+40 || binary.BigEndian.Uint32(req[8:]) != actionScrape || req[16] != 1 {
		t.Fatalf("scrape request % x", req)
	}
	// action 2, our transaction id, then seeders/completed/leechers per hash.
	sc := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, 2), 9)
	for _, v := range []uint32{5, 1, 2, 0, 0, 0} {
		sc = binary.BigEndian.AppendUint32(sc, v)
	}
	got, err := parseScrape(sc, 9, 2)
	if err != nil || got[0] != (metadb.ScrapeCount{Seeders: 5, Leechers: 2}) || got[1] != (metadb.ScrapeCount{}) {
		t.Fatalf("scrape answer: %v %v", got, err)
	}
	for _, bad := range [][]byte{append([]byte{0, 0, 0, 3}, sc[4:]...), sc[:len(sc)-4]} {
		if _, err := parseScrape(bad, 9, 2); err == nil {
			t.Errorf("% x taken", bad)
		}
	}
	if _, err := parseScrape(sc, 8, 2); err == nil {
		t.Error("another transaction's scrape taken")
	}
}

// fakeTracker answers BEP 15 on loopback with the seeders of seeders, or not at all when mute.
type fakeTracker struct {
	conn    *net.UDPConn
	seeders map[string]int
	mute    bool
	mu      sync.Mutex
	batches []int // hashes per scrape request
}

func newFakeTracker(t *testing.T, seeders map[string]int, mute bool) *fakeTracker {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	ft := &fakeTracker{conn: conn, seeders: seeders, mute: mute}
	t.Cleanup(func() { conn.Close() })
	go ft.serve()
	return ft
}

func (ft *fakeTracker) tracker() Tracker {
	return Tracker{Host: "127.0.0.1", Port: ft.conn.LocalAddr().(*net.UDPAddr).Port}
}

func (ft *fakeTracker) serve() {
	buf := make([]byte, 65536)
	for {
		n, from, err := ft.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if ft.mute || n < 16 {
			continue
		}
		d := buf[:n]
		tid := binary.BigEndian.Uint32(d[12:])
		switch binary.BigEndian.Uint32(d[8:]) {
		case actionConn:
			ans := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, actionConn), tid)
			ans = binary.BigEndian.AppendUint64(ans, 42)
			ft.conn.WriteToUDP(ans, from)
		case actionScrape:
			hashes := (n - 16) / 20
			ft.mu.Lock()
			ft.batches = append(ft.batches, hashes)
			ft.mu.Unlock()
			ans := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, actionScrape), tid)
			for i := range hashes {
				h := hex.EncodeToString(d[16+20*i : 36+20*i])
				ans = binary.BigEndian.AppendUint32(ans, uint32(ft.seeders[h]))
				ans = binary.BigEndian.AppendUint32(ans, 0)
				ans = binary.BigEndian.AppendUint32(ans, 3)
			}
			ft.conn.WriteToUDP(ans, from)
		}
	}
}

// testScrapeWait is the fake trackers' answer time: a loopback UDP round trip takes 40-190 ms
// on a Mac (measured 2026-12-08), so the 50-100 ms these tests gave failed there at random.
const testScrapeWait = time.Second

func hashN(i int) string { return fmt.Sprintf("%040x", i+1) }

// 150 hashes go out in batches of 70; the highest count of the trackers that answered wins; a
// tracker that never answers adds nothing, and a hash no tracker answered for has no count.
func TestScrapeBatchesAndCombines(t *testing.T) {
	var hashes []string
	a, b := map[string]int{}, map[string]int{}
	for i := range 150 {
		h := hashN(i)
		hashes = append(hashes, h)
		a[h], b[h] = 1, 4
	}
	ta, tb := newFakeTracker(t, a, false), newFakeTracker(t, b, false)
	mute := newFakeTracker(t, nil, true)
	got := scrape(context.Background(), []Tracker{ta.tracker(), mute.tracker(), tb.tracker()}, hashes, testScrapeWait, t.Logf)
	if len(got) != 150 || got[hashes[0]].Seeders != 4 || got[hashes[0]].Leechers != 3 {
		t.Fatalf("got %d counts, first %+v", len(got), got[hashes[0]])
	}
	ta.mu.Lock()
	batches := fmt.Sprint(ta.batches)
	ta.mu.Unlock()
	if batches != "[70 70 10]" {
		t.Errorf("batches %s, want 70, 70, 10", batches)
	}
	none := scrape(context.Background(), []Tracker{mute.tracker()}, hashes[:3], testScrapeWait, t.Logf)
	if len(none) != 0 {
		t.Errorf("an unanswered batch gave counts: %v", none)
	}
}

// fakeStore is a Usenet store: reads of the ids in missing fail with an article on no server,
// of those in down with a server error, the rest succeed.
type fakeStore struct {
	ids     map[string]bool
	parked  map[string]bool
	missing map[string]bool
	down    map[string]bool
	hook    func(id string) // the store's own missing-article hook
	holedAt map[string]bool // checks find a hole, reads (of the tail) arrive
	filed   time.Time       // every release's filing time (zero: old)
	reads   []string
	checks  []string
	mu      sync.Mutex
}

func (s *fakeStore) Listed(id string) bool { return s.ids[id] }
func (s *fakeStore) Parked(id string) bool { return s.parked[id] }
func (s *fakeStore) Info(id string) (usenetstore.Ref, bool) {
	return usenetstore.Ref{ID: id, Size: 1 << 30, Filed: s.filed}, s.ids[id]
}
func (s *fakeStore) CheckSample(ctx context.Context, id string, percent int, rnd *rand.Rand) error {
	s.mu.Lock()
	s.checks = append(s.checks, id)
	s.mu.Unlock()
	switch {
	case s.missing[id], s.holedAt[id]:
		return fmt.Errorf("check: %w", usenet.ErrNoArticle)
	case s.down[id]:
		return errors.New("dial tcp: connection refused")
	}
	return nil
}
func (s *fakeStore) Serve(id string) usenetstore.Reader {
	if !s.ids[id] {
		return nil
	}
	return func(ctx context.Context, off, length int64, w io.Writer) error {
		s.mu.Lock()
		s.reads = append(s.reads, id)
		s.mu.Unlock()
		switch {
		case s.missing[id]:
			if s.hook != nil {
				s.hook(id)
			}
			return fmt.Errorf("read: %w", usenet.ErrNoArticle)
		case s.down[id]:
			return errors.New("dial tcp: connection refused")
		}
		return nil
	}
}

func testDB(t *testing.T) *metadb.DB {
	t.Helper()
	db, err := metadb.New(filepath.Join(t.TempDir(), "state.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// clock is a settable time.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// A run stores a scrape per torrent and a read per Usenet release that answered; a server down
// is no read; the store's hook never doubles the job's own read; a parked post is never read.
func TestMeasureStoresScrapesAndReads(t *testing.T) {
	db := testDB(t)
	tor := hashN(1)
	nntpOK, nntpGone, nntpDown, nntpParked := hashN(2), hashN(3), hashN(4), hashN(5)
	tr := newFakeTracker(t, map[string]int{tor: 0}, false)
	st := &fakeStore{
		ids:     map[string]bool{nntpOK: true, nntpGone: true, nntpDown: true, nntpParked: true},
		parked:  map[string]bool{nntpParked: true},
		missing: map[string]bool{nntpGone: true},
		down:    map[string]bool{nntpDown: true},
	}
	items := map[string][]library.Item{
		"movie": {{Path: "/m/movies/A_2020_1080p_x.mkv", Hash: strings.ToUpper(tor), Size: 1 << 30}},
		"tv": {{Path: "/m/tv/Show (2020)/Season.01/Show_S01E01_y.mkv", Hash: nntpOK},
			{Path: "/m/tv/Show (2020)/Season.01/Show_S01E02_y.mkv", Hash: nntpGone},
			{Path: "/m/tv/Show (2020)/Season.01/Show_S01E03_y.mkv", Hash: nntpDown},
			{Path: "/m/tv/Show (2020)/Season.01/Show_S01E04_y.mkv", Hash: nntpParked}},
	}
	c := &clock{now: time.Unix(1_800_000_000, 0)}
	var out bytes.Buffer
	j := New(Deps{DB: db, Config: func() Config { return Config{DryRun: true} },
		Library: func(kind string) ([]library.Item, error) { return items[kind], nil },
		Usenet:  st, Trackers: []Tracker{tr.tracker()}, Now: c.Now, Out: &out})
	j.scrapeWait = testScrapeWait
	st.hook = j.RecordUsenetFailure

	for range 2 {
		if err := j.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		c.add(3 * day)
	}
	hh, err := db.HealthHistories()
	if err != nil {
		t.Fatal(err)
	}
	if got := hh[tor]; got == nil || len(got.Scrapes) != 2 || got.Scrapes[0].Leechers != 3 {
		t.Fatalf("torrent history %+v", got)
	}
	if hh[nntpOK] == nil || len(hh[nntpOK].Reads) != 2 || !hh[nntpOK].Reads[1].OK {
		t.Errorf("good Usenet reads %+v", hh[nntpOK])
	}
	if hh[nntpGone] == nil || len(hh[nntpGone].Reads) != 2 {
		t.Errorf("missing-article reads %+v: one per run, the hook adding none", hh[nntpGone])
	}
	if hh[nntpDown] != nil || hh[nntpParked] != nil {
		t.Errorf("a server down or a parked post left a read: %+v %+v", hh[nntpDown], hh[nntpParked])
	}
	f := j.Source().Findings()
	if f[tor].Verdict != Dead || f[nntpGone].Verdict != Dead || f[nntpParked].Verdict != Dead || f[nntpDown].Verdict != "" || f[nntpOK].Verdict != "" {
		t.Errorf("findings %+v", f)
	}
	for _, id := range st.reads {
		if id == nntpParked {
			t.Error("the parked post was read")
		}
	}
	rep, err := j.Report()
	if err != nil || len(rep.Dead) != 3 || rep.LastRun == nil || !rep.LastRun.DryRun {
		t.Fatalf("report %+v %v", rep, err)
	}
	want := "swarm health: 5 stubs, dead 3, thin 0, slow 0, low 0 (unconfirmed)"
	if len(rep.LastRun.Summary) == 0 || rep.LastRun.Summary[0] != want {
		t.Errorf("summary %q, want %q first", rep.LastRun.Summary, want)
	}
	if !strings.Contains(out.String(), want) {
		t.Errorf("the summary line is not in the log:\n%s", out.String())
	}

	// A playback meeting a missing article counts once an hour, outside the job's own read.
	j.RecordUsenetFailure(nntpOK)
	j.RecordUsenetFailure(nntpOK)
	hh, _ = db.HealthHistories()
	if n := len(hh[nntpOK].Reads); n != 3 || hh[nntpOK].Reads[2].OK {
		t.Errorf("after the hook: %+v", hh[nntpOK].Reads)
	}
}

// A low release (at most 2 seeders in the latest scrape only) gets an 8 MiB read of its middle;
// a failed one counts as a failure in metadata_failures, not in a dry run, and a playing one is
// not read.
func TestLowTriggersTheRead(t *testing.T) {
	db := testDB(t)
	low, playing := hashN(1), hashN(2)
	tr := newFakeTracker(t, map[string]int{low: 1, playing: 0}, false)
	items := []library.Item{{Path: "/m/tv/S (2020)/Season.01/S_S01E01_x.mkv", Hash: low, Size: 4 << 30, FileIndex: 3},
		{Path: "/m/tv/S (2020)/Season.01/S_S01E02_y.mkv", Hash: playing, Size: 4 << 30}}
	var reads []string
	var mu sync.Mutex
	dry := true
	j := New(Deps{DB: db, Config: func() Config { return Config{DryRun: dry, LowReadsPerRun: 60} },
		Library: func(kind string) ([]library.Item, error) {
			if kind == "tv" {
				return items, nil
			}
			return nil, nil
		},
		ReadRange: func(_ context.Context, hash string, fileID int, off int64, p []byte) (int, error) {
			mu.Lock()
			reads = append(reads, fmt.Sprintf("%s@%d+%d#%d", hash[:4], off, len(p), fileID))
			mu.Unlock()
			return 0, errors.New("read timed out")
		},
		Playing:  func(h string) bool { return h == playing },
		Trackers: []Tracker{tr.tracker()}, Now: time.Now})
	j.scrapeWait = testScrapeWait
	j.Run(context.Background())
	if n, _ := db.MetadataFailureCount(low); n != 0 {
		t.Errorf("a dry run counted a failure")
	}
	dry = false
	j.Run(context.Background())
	if n, _ := db.MetadataFailureCount(low); n != 1 {
		t.Errorf("failures %d, want 1", n)
	}
	want := fmt.Sprintf("%s@%d+%d#3", low[:4], int64(2<<30), 8<<20)
	if len(reads) != 2 || reads[0] != want || reads[1] != want {
		t.Errorf("reads %v, want two of %s", reads, want)
	}
}

// pickLows: failed releases first (at most half, the most failed first), then the rest by
// their last read, never read first; slots the rotation leaves go back to the failed ones.
func TestPickLows(t *testing.T) {
	last := map[string]int64{"a": 50, "b": 10, "c": 0, "d": 30, "e": 0}
	lastRead := func(h string) int64 { return last[h] }
	fails := map[string]int{"f1": 1, "f2": 3, "f3": 2}
	all := []string{"a", "b", "c", "d", "e", "f1", "f2", "f3"}
	got := pickLows(all, 6, fails, lastRead)
	want := []string{"f2", "f3", "f1", "c", "e", "b"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("pick 6 = %v, want %v", got, want)
	}
	got = pickLows(all, 4, fails, lastRead)
	want = []string{"f2", "f3", "c", "e"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("pick 4 = %v, want %v", got, want)
	}
	got = pickLows([]string{"f1", "f2", "f3", "a"}, 4, fails, lastRead)
	want = []string{"f2", "f3", "a", "f1"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("few healthy: %v, want %v", got, want)
	}
	if got := pickLows(all, 0, fails, lastRead); len(got) != 0 {
		t.Errorf("n=0 picked %v", got)
	}
}

// Over successive runs every low release is read, not the same first ones in hash order, and
// a release whose read failed is read again the next run.
func TestLowReadsRotate(t *testing.T) {
	db := testDB(t)
	var items []library.Item
	seeds := map[string]int{}
	for i := 1; i <= 9; i++ {
		h := hashN(i)
		seeds[h] = 1
		items = append(items, library.Item{Path: fmt.Sprintf("/m/tv/S (2020)/Season.01/S_S01E%02d_x.mkv", i), Hash: h, Size: 4 << 30})
	}
	dead := hashN(7)
	tr := newFakeTracker(t, seeds, false)
	var mu sync.Mutex
	var run []string
	clock := time.Unix(1_800_000_000, 0)
	j := New(Deps{DB: db, Config: func() Config { return Config{LowReadsPerRun: 3} },
		Library: func(kind string) ([]library.Item, error) {
			if kind == "tv" {
				return items, nil
			}
			return nil, nil
		},
		ReadRange: func(_ context.Context, hash string, _ int, _ int64, _ []byte) (int, error) {
			mu.Lock()
			run = append(run, hash)
			mu.Unlock()
			if hash == dead {
				return 0, errors.New("read timed out")
			}
			return 8 << 20, nil
		},
		Trackers: []Tracker{tr.tracker()}, Now: func() time.Time { return clock }})
	j.scrapeWait = testScrapeWait
	seen := map[string]int{}
	var deadRuns []int
	for r := 0; r < 4; r++ {
		run = nil
		clock = clock.Add(time.Hour)
		j.Run(context.Background())
		if len(run) != 3 {
			t.Fatalf("run %d read %d releases, want 3", r, len(run))
		}
		for _, h := range run {
			seen[h]++
			if h == dead {
				deadRuns = append(deadRuns, r)
			}
		}
	}
	if len(seen) != 9 {
		t.Errorf("read %d of 9 low releases in 4 runs: %v", len(seen), seen)
	}
	// hashN(7) is read in its turn (run 2), then again in every run after its failure.
	if fmt.Sprint(deadRuns) != "[2 3]" {
		t.Errorf("the failing release was read in runs %v, want [2 3]", deadRuns)
	}
}
