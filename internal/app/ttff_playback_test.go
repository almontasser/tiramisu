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
		{"ffprobe burst: 153 MB in 17 s, 12 stalls", sessionFacts{dur: 17 * time.Second, bytes: 153 * mb, bitrate: br}, false, false},
		{"subtitle extraction: 10 min in order at 5x the bitrate, stalls", sessionFacts{dur: 10 * min, bytes: 5 * 600 * mb, bitrate: br, late: 9 * min, lateStall: 20 * time.Second, lateBlock: 3 * min}, false, false},
		{"subtitle extraction on a swarm at 1.5x the bitrate", sessionFacts{dur: 10 * min, bytes: 900 * mb, bitrate: br, late: 9 * min, lateStall: 12 * time.Second, lateBlock: 4 * min}, false, false},
		{"chapter scan: seeks all over", sessionFacts{dur: 2 * min, bytes: 60 * mb, seeks: 30, bitrate: br, lateStall: 15 * time.Second}, false, false},
		{"no bitrate: no pace, no verdict", sessionFacts{dur: 10 * min, bytes: 600 * mb, late: 9 * min, lateStall: 30 * time.Second}, false, false},
		{"never started: a home screen's 4 KB", sessionFacts{bytes: 4096, bitrate: br}, false, false},
		{"healthy film, 20 s cold start inside the grace", sessionFacts{dur: 40 * min, bytes: 2400 * mb, bitrate: br, late: 39 * min, lateStall: 2 * time.Second, lateBlock: 10 * time.Second}, true, false},
		{"one 12 s rebuffer late in the film", sessionFacts{dur: 30 * min, bytes: 1800 * mb, bitrate: br, late: 29 * min, lateStall: 12 * time.Second}, true, true},
		{"swarm below the bitrate: stalled a fifth of the time", sessionFacts{dur: 11 * min, bytes: 500 * mb, bitrate: br, late: 10 * min, lateStall: 4 * time.Second, lateBlock: 2 * min}, true, true},
		{"paused 40 of 60 minutes, no stalls", sessionFacts{dur: 60 * min, bytes: 1200 * mb, bitrate: br, late: 59 * min, lateStall: time.Second, lateBlock: 5 * time.Second}, true, false},
		{"a read gave up past the grace", sessionFacts{dur: 3 * min, bytes: 100 * mb, bitrate: br, late: 2 * min, lateFailed: true}, true, true},
		{"user scrubbed a few times", sessionFacts{dur: 20 * min, bytes: 1300 * mb, seeks: 6, bitrate: br, late: 14 * min}, true, false},
		{"the share needs a minute past the grace", sessionFacts{dur: 90 * time.Second, bytes: 80 * mb, bitrate: br, late: 30 * time.Second, lateBlock: 20 * time.Second}, true, false},
	} {
		real, slow := playbackVerdict(c.f)
		if real != c.real || (slow != "") != c.slow {
			t.Errorf("%s: real=%v slow=%q, want real=%v slow=%v", c.name, real, slow, c.real, c.slow)
		}
	}
}

// started is a session whose playback began long ago and whose grace is over.
func started(path string, lastRead time.Time) *TTFFSession {
	s := &TTFFSession{path: path, size: 4 << 30, hash: "h"}
	now := time.Now()
	s.openedAt.Store(now.Add(-10 * time.Minute).UnixNano())
	s.playStart.Store(now.Add(-9 * time.Minute).UnixNano())
	s.graceUntil.Store(now.Add(-8 * time.Minute).UnixNano())
	s.lastReadAt.Store(lastRead.UnixNano())
	s.lastOff.Store(1 << 20)
	s.bytesRead.Store(500 << 20)
	return s
}

// The late-stall bookkeeping: the grace runs from playback start and again from each seek, not
// from the open; overlapping stalls count once; quick reads are not stalls.
func TestRecordReadLateWaits(t *testing.T) {
	prev := globalConfig.Load()
	globalConfig.Store(&config.Config{ReadAheadBudget: 64 << 20})
	defer globalConfig.Store(prev)

	// A home screen read 4 KB five minutes ago; playback starts now with a 20 s cold start.
	h := &TTFFSession{path: "/v/home.mkv", size: 4 << 30, hash: "h"}
	h.openedAt.Store(time.Now().Add(-5 * time.Minute).UnixNano())
	h.lastOff.Store(-1)
	h.recordRead(srcWarmupHead, 0, 4096, 0)
	if h.playStart.Load() != 0 {
		t.Fatal("4 KB started playback")
	}
	h.recordRead(srcFetchBlock, 20*time.Second, 1<<20, 4096)
	if f := h.facts(); h.playStart.Load() == 0 || f.lateStall != 0 || f.late != 0 {
		t.Fatalf("cold start counted late: %+v", f)
	}

	// Past the grace a 2 s stall counts; a seek and the two stalled reads after it do not.
	s := started("/v/film.mkv", time.Now())
	s.recordRead(srcFetchBlock, 2*time.Second, 1<<20, 2<<20)
	s.recordRead(srcFetchBlock, 30*time.Second, 1<<20, 2<<30)
	s.recordRead(srcFetchBlock, 5*time.Second, 1<<20, 2<<30+1<<20)
	s.recordRead(srcFetchBlock, 5*time.Second, 1<<20, 2<<30+2<<20)
	if f := s.facts(); f.lateStall != 2*time.Second || f.lateBlock != 2*time.Second || f.seeks != 1 {
		t.Fatalf("late stall %s blocked %s seeks %d, want 2s, 2s, 1", f.lateStall, f.lateBlock, f.seeks)
	}

	// The time past the grace runs between reads, pauses included.
	p := started("/v/pause.mkv", time.Now().Add(-10*time.Second))
	p.recordRead(srcRACacheHit, 0, 1<<17, 2<<20)
	if got := p.facts().late; got < 10*time.Second || got > 10500*time.Millisecond {
		t.Fatalf("late %s, want 10s", got)
	}

	// Two reads stalled on the same 3 s at once: 3 s of stall, not 6.
	o := started("/v/overlap.mkv", time.Now())
	o.recordRead(srcFetchBlock, 3*time.Second, 1<<20, 2<<20)
	o.recordRead(srcFetchBlock, 3*time.Second, 1<<20, 3<<20)
	if got := o.facts().lateBlock; got < 3*time.Second || got > 3100*time.Millisecond {
		t.Fatalf("late blocked %s, want 3s", got)
	}
	// Seen in the order they end: a short stall inside a long one, then the long one, then a
	// separate one. 10 s + 2 s, whatever the order.
	u := &TTFFSession{}
	sec := int64(time.Second)
	u.noteLateStall(8*sec, 9*sec+sec/2)
	u.noteLateStall(0, 10*sec)
	u.noteLateStall(20*sec, 22*sec)
	if got := u.facts().lateBlock; got != 12*time.Second {
		t.Fatalf("late blocked %s, want 12s", got)
	}
	// Reads that did not stall (cache hits, quick fetches) are not stalls.
	q := started("/v/quick.mkv", time.Now())
	for i := int64(1); i <= 50; i++ {
		q.recordRead(srcFetchBlock, 300*time.Millisecond, 1<<17, 1<<20+i<<17)
	}
	if got := q.facts().lateBlock; got != 0 {
		t.Fatalf("late blocked %s from sub-second reads, want 0", got)
	}

	// A read that gives up counts past the grace only.
	for _, c := range []struct {
		s    *TTFFSession
		late bool
	}{{h, false}, {started("/v/fail.mkv", time.Now()), true}} {
		sessions.Store(c.s.path, c.s)
		ttffReadFailed(c.s.path)
		sessions.Delete(c.s.path)
		if !c.s.readFailed.Load() || c.s.lateFailed.Load() != c.late {
			t.Fatalf("%s: late failure %v, want %v", c.s.path, c.s.lateFailed.Load(), c.late)
		}
	}
}
