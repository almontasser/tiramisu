package app

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tiramisu/internal/health"
	"tiramisu/internal/metadb"
)

// mkvHead is the head of a Matroska file lasting dur: EBML, Segment, Info with
// TimecodeScale (1 ms) and Duration.
func mkvHead(dur time.Duration) []byte {
	ms := make([]byte, 8)
	binary.BigEndian.PutUint64(ms, math.Float64bits(float64(dur.Milliseconds())))
	info := append([]byte{0x2A, 0xD7, 0xB1, 0x83, 0x0F, 0x42, 0x40}, append([]byte{0x44, 0x89, 0x88}, ms...)...)
	out := []byte{0x1A, 0x45, 0xDF, 0xA3, 0x80}
	out = append(out, 0x18, 0x53, 0x80, 0x67, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF)
	out = append(out, 0x15, 0x49, 0xA9, 0x66, byte(0x80|len(info)))
	return append(out, info...)
}

// probeRig runs speedProbe on a fake clock: each read of the middle takes took(i) for the
// i-th one; a read over its limit answers DeadlineExceeded at the limit, as the context would.
type probeRig struct {
	now  time.Time
	took func(i int) time.Duration
	n    int
}

func (r *probeRig) run(t *testing.T, size int64) (string, error) {
	t.Helper()
	head := mkvHead(10 * time.Minute)
	read := func(ctx context.Context, hash string, fileID int, off int64, p []byte) (int, error) {
		if off == 0 {
			return copy(p, head), nil
		}
		d := r.took(r.n)
		r.n++
		if dl, ok := ctx.Deadline(); ok && d > time.Until(dl)+time.Second {
			r.now = r.now.Add(time.Until(dl))
			return 0, context.DeadlineExceeded
		}
		r.now = r.now.Add(d)
		return len(p), nil
	}
	sleep := func(_ context.Context, d time.Duration) error { r.now = r.now.Add(d); return nil }
	res, err := speedProbe(read, sleep, func() time.Time { return r.now })(context.Background(), "h", 0, size)
	return res.Slow, err
}

func TestSpeedProbeJudgesAsPlaybackIs(t *testing.T) {
	size := int64(600 * 1000) // 10 minutes at 1,000 bytes a second
	cases := []struct {
		name string
		took func(i int) time.Duration
		want string // "" healthy, else a part of the reason
	}{
		{"a swarm ahead of the film", func(int) time.Duration { return 100 * time.Millisecond }, ""},
		{"a slow start inside the grace", func(i int) time.Duration {
			if i == 0 {
				return 40 * time.Second
			}
			return 100 * time.Millisecond
		}, ""},
		{"a swarm under the bitrate", func(int) time.Duration { return 1200 * time.Millisecond }, "reads waited"},
		{"a swarm under the bitrate, off the grace's beat", func(int) time.Duration { return 1300 * time.Millisecond }, "reads waited"},
		{"a swarm just at the bitrate", func(int) time.Duration { return 1050 * time.Millisecond }, ""},
		{"one long wait past the grace", func(i int) time.Duration {
			if i == 65 {
				return 30 * time.Second
			}
			return 100 * time.Millisecond
		}, "over 10s"},
	}
	for _, c := range cases {
		r := &probeRig{now: time.Unix(1_800_000_000, 0), took: c.took}
		slow, err := r.run(t, size)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if (c.want == "") != (slow == "") || !strings.Contains(slow, c.want) {
			t.Errorf("%s: slow %q; want %q", c.name, slow, c.want)
		}
	}
}

// Without a duration in the head there is no pace, so no verdict.
func TestSpeedProbeNeedsABitrate(t *testing.T) {
	read := func(ctx context.Context, hash string, fileID int, off int64, p []byte) (int, error) {
		return len(p), nil // zeros: no EBML header
	}
	_, err := speedProbe(read, func(context.Context, time.Duration) error { return nil }, time.Now)(context.Background(), "h", 0, 1<<30)
	if !errors.Is(err, errNoBitrate) {
		t.Errorf("a head with no duration: %v; want errNoBitrate", err)
	}
}

// Probes wait for one another, whoever runs them: never two at once in the process.
func TestProbesRunOneAtATime(t *testing.T) {
	var mu sync.Mutex
	running, most := 0, 0
	p := oneAtATime(func(ctx context.Context, hash string, fileID int, size int64) (health.ProbeResult, error) {
		mu.Lock()
		running++
		most = max(most, running)
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		running--
		mu.Unlock()
		return health.ProbeResult{}, nil
	})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = p(context.Background(), "h", 0, 1)
		}()
	}
	wg.Wait()
	if most != 1 {
		t.Errorf("%d probes ran at once; want 1", most)
	}
	// A probe waiting for the slot gives up with its context.
	probeSlot <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p(ctx, "h", 0, 1); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled wait: %v", err)
	}
	<-probeSlot
}

// The filing gate's probe stores what it found as a filing probe, answers from a probe made
// since the last health run without probing again, and never probes a Usenet release.
func TestCandidateProbe(t *testing.T) {
	db, err := metadb.New(filepath.Join(t.TempDir(), "s.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Unix(1_800_000_000, 0)
	runStart := now.Add(-time.Hour)
	calls := 0
	probe := func(ctx context.Context, hash string, fileID int, size int64) (health.ProbeResult, error) {
		calls++
		if hash == "cccc" {
			return health.ProbeResult{}, errNoBitrate
		}
		return health.ProbeResult{Slow: "a read gave up", Bitrate: 1000}, nil
	}
	usenet := func(h string) bool { return h == "dddd" }
	on := true
	p := candidateProbe(probe, db, func() bool { return on }, func() time.Time { return runStart }, usenet, func() time.Time { return now })

	if slow, err := p(context.Background(), "AAAA", 0, 1); err != nil || slow == "" {
		t.Fatalf("first probe: %q %v", slow, err)
	}
	if slow, err := p(context.Background(), "aaaa", 0, 1); err != nil || slow == "" || calls != 1 {
		t.Errorf("a probe since the last run answers: %q %v, %d probes", slow, err, calls)
	}
	last, ok, _ := db.LatestProbe("aaaa")
	if !ok || last.Source != metadb.ProbeFiling || last.Workers != health.ProbeWorkers || last.Slow == "" {
		t.Errorf("stored %+v", last)
	}
	// A probe from before the last run started does not answer: the torrent is probed again.
	if err := db.AddProbe(metadb.ProbeRow{Hash: "bbbb", At: runStart.Add(-time.Minute).Unix(), Bitrate: 1000, Workers: health.ProbeWorkers}); err != nil {
		t.Fatal(err)
	}
	if _, err := p(context.Background(), "bbbb", 0, 1); err != nil || calls != 2 {
		t.Errorf("an old probe: %v, %d probes", err, calls)
	}
	// No bitrate: no verdict, stored, and answered as such afterwards.
	if _, err := p(context.Background(), "cccc", 0, 1); !errors.Is(err, errNoBitrate) {
		t.Errorf("no bitrate: %v", err)
	}
	if _, err := p(context.Background(), "cccc", 0, 1); !errors.Is(err, errNoBitrate) || calls != 3 {
		t.Errorf("no bitrate, again: %v, %d probes", err, calls)
	}
	if _, err := p(context.Background(), "dddd", 0, 1); !errors.Is(err, errNotTorrent) || calls != 3 {
		t.Errorf("a Usenet release: %v, %d probes", err, calls)
	}
	// health.filing_probes off: no verdict, no probe.
	on = false
	if _, err := p(context.Background(), "eeee", 0, 1); !errors.Is(err, errProbesOff) || calls != 3 {
		t.Errorf("probes off: %v, %d probes", err, calls)
	}
}
