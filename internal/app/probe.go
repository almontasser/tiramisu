package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"tiramisu/internal/health"
	"tiramisu/internal/metadb"
	"tiramisu/internal/mkvinfo"
)

// probeReader reads a torrent file in-process (nativeBridge.ReadRange); a var for tests.
type probeReader func(ctx context.Context, hash string, fileID int, off int64, p []byte) (int, error)

// probeStep is one second of the film: the probe asks for one second of video at a time.
const probeStep = time.Second

// speedProbe plays a torrent file the way a player would, from its middle at its own bitrate,
// and judges it by the rule a real playback is judged by (playbackVerdict): no verdict in the
// first playbackGrace, then slow if a read gave up, one wait was over slowStall, or the waits
// took over slowBlocked of slowJudgeSpan. A read of one second of video that takes longer
// than a second is that much waiting for the player; a read that arrives early is followed by
// the rest of the second, so the probe never reads ahead of the film. No streaming torrent
// client publishes a speed rule to take instead (TorrServer, Elementum, Stremio's enginefs,
// WebTorrent, Popcorn Time: none rejects a slow swarm), so the fork's own is used.
func speedProbe(read probeReader, sleep func(context.Context, time.Duration) error, now func() time.Time) probeFunc {
	return func(ctx context.Context, hash string, fileID int, size int64) (health.ProbeResult, error) {
		var res health.ProbeResult
		head := make([]byte, min(int64(filmHeaderProbe), size))
		hctx, cancel := context.WithTimeout(ctx, probeStartTimeout)
		n, err := read(hctx, hash, fileID, 0, head)
		cancel()
		if err != nil && n < len(head) {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			res.Slow = "the head did not arrive"
			return res, nil
		}
		b, ok := mkvinfo.Bitrate(head[:n], size)
		if !ok || b <= 0 {
			return res, errNoBitrate
		}
		res.Bitrate = b
		chunk := make([]byte, b)
		off := max(0, size/2/(1<<20)*(1<<20))
		start := now()
		// Until a whole slowJudgeSpan past the grace is judged: a read straddling the grace's
		// end would otherwise leave the span short and the waiting share unjudged.
		for t := start; res.Late < slowJudgeSpan; t = now() {
			late := t.Sub(start) >= playbackGrace
			// Past the grace, one wait over slowStall is a verdict: the read stops there.
			limit := probeStartTimeout
			if late {
				limit = probeStep + slowStall
			}
			if off+b > size {
				off = size / 4 / (1 << 20) * (1 << 20)
			}
			rctx, cancel := context.WithTimeout(ctx, limit)
			t0 := now()
			_, err := read(rctx, hash, fileID, off, chunk)
			took := now().Sub(t0)
			cancel()
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			off += b
			wait := max(0, took-probeStep)
			if late {
				res.Late += max(took, probeStep)
				res.Waited += wait
				res.Longest = max(res.Longest, wait)
			}
			switch {
			case err != nil && late && errors.Is(err, context.DeadlineExceeded):
				res.Slow = fmt.Sprintf("a read waited over %s", slowStall)
				return res, nil
			case err != nil:
				res.Slow = "a read gave up"
				return res, nil
			case late && wait > slowStall:
				res.Slow = fmt.Sprintf("a read waited %s", wait.Round(time.Second))
				return res, nil
			}
			if took < probeStep {
				if err := sleep(ctx, probeStep-took); err != nil {
					return res, err
				}
			}
		}
		if res.Late >= slowJudgeSpan && res.Waited.Seconds() > slowBlocked*res.Late.Seconds() {
			res.Slow = fmt.Sprintf("reads waited %.0f%% of the time", 100*res.Waited.Seconds()/res.Late.Seconds())
		}
		return res, nil
	}
}

// probeFunc is a speed probe of one torrent file (speedProbe).
type probeFunc func(ctx context.Context, hash string, fileID int, size int64) (health.ProbeResult, error)

// probeSlot lets one speed probe run at a time in the process: the health job's and the filing
// gate's (health.ProbeWorkers says why).
var probeSlot = make(chan struct{}, 1)

// oneAtATime makes p wait for the probe slot, or for ctx.
func oneAtATime(p probeFunc) probeFunc {
	return func(ctx context.Context, hash string, fileID int, size int64) (health.ProbeResult, error) {
		select {
		case probeSlot <- struct{}{}:
		case <-ctx.Done():
			return health.ProbeResult{}, ctx.Err()
		}
		defer func() { <-probeSlot }()
		return p(ctx, hash, fileID, size)
	}
}

// errNotTorrent: a Usenet release is no swarm, so it has no speed probe.
var errNotTorrent = errors.New("a Usenet release, not a torrent")

// errProbesOff: health.filing_probes is off, so candidates are filed unprobed.
var errProbesOff = errors.New("filing probes are off")

// candidateProbe is the filing gate's probe (engines.SetCandidateProbe), and the hand add's,
// while on says health.filing_probes is on: a
// torrent probed since the last health run started is answered by that probe; any other is
// probed (one at a time, with the health job's) and the probe stored as a filing probe, which
// the health job reads to probe a release filed slow again first. Stored, an unfiled
// candidate's probe lasts until the next run prunes the probes of releases not filed, so a
// slow candidate is probed again at most once between two runs.
func candidateProbe(probe probeFunc, db *metadb.DB, on func() bool, since func() time.Time, usenet func(string) bool, now func() time.Time) func(ctx context.Context, hash string, fileID int, size int64) (string, error) {
	return func(ctx context.Context, hash string, fileID int, size int64) (string, error) {
		hash = strings.ToLower(hash)
		if on != nil && !on() {
			return "", errProbesOff
		}
		if usenet != nil && usenet(hash) {
			return "", errNotTorrent
		}
		if db != nil {
			if p, ok, err := db.LatestProbe(hash); err == nil && ok && p.Workers == health.ProbeWorkers && p.At >= since().Unix() {
				if p.Unknown() {
					return "", errNoBitrate
				}
				return p.Slow, nil
			}
		}
		res, err := probe(ctx, hash, fileID, size)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		row := metadb.ProbeRow{Hash: hash, At: now().Unix(), Workers: health.ProbeWorkers, Source: metadb.ProbeFiling}
		if err == nil {
			row.Slow, row.Bitrate, row.Waited, row.Longest = res.Slow, res.Bitrate, res.Waited, res.Longest
		}
		if db != nil {
			_ = db.AddProbe(row)
		}
		if err != nil {
			return "", err
		}
		return res.Slow, nil
	}
}

// probeStartTimeout bounds a read in the grace: the health job's read timeout (swarm-health.py's
// 60 s, health.readTimeout), past which the read gave up.
const probeStartTimeout = 60 * time.Second

// errNoBitrate: the file's duration is not in its first bytes (an MP4 with its index at the
// end, or not a video), so there is no pace to play it at and no verdict, as for playback.
var errNoBitrate = errors.New("no bitrate in the file's head")

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
