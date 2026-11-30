package app

import (
	"testing"
	"time"

	"tiramisu/internal/config"
)

// Which sessions are real playbacks and which of those were slow: probes never count.
func TestPlaybackVerdict(t *testing.T) {
	const mb = 1 << 20
	br := int64(mb) // 1 MB/s film
	min := time.Minute
	for _, c := range []struct {
		name string
		f    sessionFacts
		real bool
		slow bool
	}{
		{"ffprobe burst: 153 MB in 17 s, 12 stalls", sessionFacts{dur: 17 * time.Second, bytes: 153 * mb, bitrate: br, lateStall: 0}, false, false},
		{"subtitle extraction: 10 min in order at 5x the bitrate, stalls", sessionFacts{dur: 10 * min, bytes: 5 * 600 * mb, bitrate: br, lateStall: 20 * time.Second, lateBlock: 3 * min}, false, false},
		{"chapter scan: seeks all over", sessionFacts{dur: 2 * min, bytes: 60 * mb, seeks: 30, bitrate: br, lateStall: 15 * time.Second}, false, false},
		{"no bitrate: no pace, no verdict", sessionFacts{dur: 10 * min, bytes: 600 * mb, lateStall: 30 * time.Second}, false, false},
		{"holder: a minute on 4 KB", sessionFacts{dur: 2 * min, bytes: 4096, bitrate: br}, false, false},
		{"healthy film, 20 s cold start (inside the first minute)", sessionFacts{dur: 40 * min, bytes: 2400 * mb, bitrate: br, lateStall: 2 * time.Second, lateBlock: 10 * time.Second}, true, false},
		{"one 12 s rebuffer late in the film", sessionFacts{dur: 30 * min, bytes: 1800 * mb, bitrate: br, lateStall: 12 * time.Second}, true, true},
		{"swarm below the bitrate: waiting a fifth of the time", sessionFacts{dur: 11 * min, bytes: 500 * mb, bitrate: br, lateStall: 4 * time.Second, lateBlock: 2 * min}, true, true},
		{"paused 40 of 60 minutes, no waits", sessionFacts{dur: 60 * min, bytes: 1200 * mb, bitrate: br, lateStall: time.Second, lateBlock: 5 * time.Second}, true, false},
		{"a read gave up past the start", sessionFacts{dur: 3 * min, bytes: 100 * mb, bitrate: br, lateFailed: true}, true, true},
		{"user scrubbed a few times", sessionFacts{dur: 20 * min, bytes: 1300 * mb, seeks: 6, bitrate: br}, true, false},
		{"share needs a minute past the start", sessionFacts{dur: 90 * time.Second, bytes: 80 * mb, bitrate: br, lateBlock: 20 * time.Second}, true, false},
	} {
		real, slow := playbackVerdict(c.f)
		if real != c.real || (slow != "") != c.slow {
			t.Errorf("%s: real=%v slow=%q, want real=%v slow=%v", c.name, real, slow, c.real, c.slow)
		}
	}
}

// The late-wait bookkeeping: the first minute and seeks are left out, overlapping reads count once,
// and a failed read counts only past the start.
func TestRecordReadLateWaits(t *testing.T) {
	prev := globalConfig.Load()
	globalConfig.Store(&config.Config{ReadAheadBudget: 64 << 20})
	defer globalConfig.Store(prev)

	s := &TTFFSession{path: "/v/film.mkv", size: 4 << 30, hash: "h"}
	s.openedAt.Store(time.Now().Add(-5 * time.Minute).UnixNano())
	s.lastOff.Store(-1)
	sessions.Store(s.path, s)
	defer sessions.Delete(s.path)

	s.recordRead(srcWarmupHead, 0, 4096, 0)
	s.recordRead(srcFetchBlock, 2*time.Second, 1<<20, 1<<20)
	s.recordRead(srcFetchBlock, 30*time.Second, 1<<20, 2<<30) // a seek: its wait is the cold region's
	if f := s.facts(); f.lateStall != 2*time.Second || f.lateBlock != 2*time.Second {
		t.Fatalf("late stall %s blocked %s, want 2s and 2s (the seek left out)", f.lateStall, f.lateBlock)
	}

	// Two reads waiting on the same 3 s at once: 3 s of waiting, not 6.
	o := &TTFFSession{path: "/v/overlap.mkv", hash: "h"}
	o.openedAt.Store(time.Now().Add(-5 * time.Minute).UnixNano())
	o.lastOff.Store(-1)
	o.recordRead(srcFetchBlock, 3*time.Second, 1<<20, 1<<20)
	o.recordRead(srcFetchBlock, 3*time.Second, 1<<20, 2<<20)
	if got := o.facts().lateBlock; got < 3*time.Second || got > 3100*time.Millisecond {
		t.Fatalf("late blocked %s, want 3s", got)
	}
	// Seen in the order they end: a short stall inside a long one, then the long one; then a
	// separate one. 10 s + 2 s, whatever the order.
	u := &TTFFSession{}
	sec := int64(time.Second)
	u.noteLateStall(8*sec, 9*sec+sec/2)
	u.noteLateStall(0, 10*sec)
	u.noteLateStall(20*sec, 22*sec)
	if got := u.facts().lateBlock; got != 12*time.Second {
		t.Fatalf("late blocked %s, want 12s", got)
	}
	// Reads that did not stall (cache hits, quick fetches) are not waits.
	q := &TTFFSession{path: "/v/quick.mkv", hash: "h"}
	q.openedAt.Store(time.Now().Add(-5 * time.Minute).UnixNano())
	q.lastOff.Store(-1)
	for i := int64(1); i <= 50; i++ {
		q.recordRead(srcFetchBlock, 300*time.Millisecond, 1<<17, i<<17)
	}
	if got := q.facts().lateBlock; got != 0 {
		t.Fatalf("late blocked %s from sub-second reads, want 0", got)
	}

	early := &TTFFSession{path: "/v/early.mkv", hash: "h"}
	early.openedAt.Store(time.Now().UnixNano())
	early.lastOff.Store(-1)
	sessions.Store(early.path, early)
	defer sessions.Delete(early.path)
	early.recordRead(srcFetchBlock, 20*time.Second, 1<<20, 0) // a cold start
	ttffReadFailed(early.path)
	if early.facts().lateStall != 0 || early.lateFailed.Load() || !early.readFailed.Load() {
		t.Fatal("waits and failures inside the first minute must not count as late")
	}
	ttffReadFailed(s.path)
	if !s.lateFailed.Load() {
		t.Fatal("a failure past the first minute is late")
	}
}
