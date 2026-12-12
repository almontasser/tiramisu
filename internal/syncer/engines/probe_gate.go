package engines

import (
	"context"
	"fmt"
	"sort"
	"sync"
)

// CandidateProbe plays a torrent's file for a couple of minutes at its bitrate (the app's
// speed probe, judged by the rule real playback is judged by) and says why it would be a slow
// playback, "" when it would not. An error is no verdict: no bitrate in the file's head, a
// Usenet release, or ctx.
type CandidateProbe func(ctx context.Context, hash string, fileID int, size int64) (slow string, err error)

var candidateProbe struct {
	sync.RWMutex
	p CandidateProbe
}

// SetCandidateProbe installs the probe a torrent candidate must pass before it is filed; nil
// (tests, no engine) files every candidate unprobed.
func SetCandidateProbe(p CandidateProbe) {
	candidateProbe.Lock()
	candidateProbe.p = p
	candidateProbe.Unlock()
}

// probeCandidate is the installed probe's answer; "" and no error without one.
func probeCandidate(ctx context.Context, hash string, fileID int, size int64) (string, error) {
	candidateProbe.RLock()
	p := candidateProbe.p
	candidateProbe.RUnlock()
	if p == nil {
		return "", nil
	}
	return p(ctx, hash, fileID, size)
}

// slowCand is a TV candidate a probe found slow: when no other candidate filed an episode,
// the fallback files the first of them that may (fileSlowCandidates).
type slowCand struct {
	stream TVStream
	dubs   bool   // tried in the dubbed pass
	magnet string // as pickedMagnet gave it, so the fallback fetches nothing again
}

// probeGate reports whether a TV candidate's torrent may be filed: a Usenet release always (it
// is no swarm), a torrent once a speed probe of the file about to be filed found it fast enough
// to play. A slow one is kept for the fallback; a probe with no verdict files it, as a playback
// with no bitrate is judged by nothing either. The syncs, the feed, Find missing and the health
// job's passes all file through it.
func (e *TVGoEngine) probeGate(ctx context.Context, stream TVStream, magnet, hash string, f FileStat) bool {
	if e.probeOff || stream.Source == "usenet" {
		return true
	}
	slow, err := probeCandidate(ctx, hash, f.ID, f.Length)
	if err != nil {
		return ctx.Err() == nil
	}
	if slow == "" {
		return true
	}
	e.logger.Printf("    %s: speed probe slow (%s): the next candidate is tried", firstLine(stream.Title), slow)
	e.slowCands = append(e.slowCands, slowCand{stream: stream, dubs: e.dubPass, magnet: magnet})
	return false
}

// fileSlowCandidates files, for the episodes no candidate filed, the candidates a probe found
// slow, best first: better a slow release than none, for an absent episode or a dead one the
// pass allows (dubKeyAllowed), never over a live row. The slow probe is stored with the
// release, so the health job probes it again first. It returns the episodes filed.
func (e *TVGoEngine) fileSlowCandidates(ctx context.Context, showName, showIMDB, targetDir, firstAirDate string, knownTitles []string) int {
	cands := e.slowCands
	e.slowCands = nil
	if len(cands) == 0 || ctx.Err() != nil {
		return 0
	}
	e.probeOff, e.slowFallback = true, true
	defer func() { e.probeOff, e.slowFallback, e.dubPass, e.fallbackMagnet = false, false, false, "" }()
	created := 0
	for _, c := range cands {
		e.dubPass, e.fallbackMagnet = c.dubs, c.magnet
		var n int
		if c.stream.IsFullpack {
			n = e.processFullpack(ctx, showName, showIMDB, targetDir, c.stream, firstAirDate, knownTitles)
		} else {
			n, _ = e.processSingle(ctx, showName, showIMDB, targetDir, c.stream, firstAirDate, knownTitles)
		}
		e.fallbackMagnet = ""
		if n > 0 {
			e.logger.Printf("  %s: filed %d episode(s) from %s though its speed probe was slow: no other candidate was fast enough",
				showName, n, firstLine(c.stream.Title))
		}
		created += n
	}
	return created
}

// ProbeFiled is the speed probe of a torrent filed by hand (add_release): why it would be a slow
// playback, "" when it would not; an error when it judged nothing. Its probe is stored like a
// candidate's, so a slow one is probed again first by the health job.
func ProbeFiled(ctx context.Context, hash string, fileID int, size int64) (string, error) {
	return probeCandidate(ctx, hash, fileID, size)
}

// usenetFirst puts the Usenet candidates first, keeping each kind's order: the health job's
// replacement of a release its speed probes found slow tries the releases no swarm serves
// before the torrents, each of which must pass a probe of its own.
func usenetFirst[T any](cands []T, usenet func(T) bool) {
	sort.SliceStable(cands, func(a, b int) bool { return usenet(cands[a]) && !usenet(cands[b]) })
}

// heldSlow is the best film candidate a probe found slow, kept added while the others are
// tried: the fallback files it when nothing else was filed.
type heldSlow struct {
	c        MovieStream
	hash     string
	magnet   string
	bestFile FileStat
	slow     string
}

func (h *heldSlow) String() string {
	return fmt.Sprintf("%s (%s)", firstLine(h.c.Title), h.slow)
}

// slowAllowed reports whether a film may take a candidate its probe found slow, when nothing
// else was filed: an absent film, or a dead one the pass allows (as dubAllowed, with no
// Strict search needed: a slow release is still the film); never over a live release, never in
// an undub request.
func (e *MovieGoEngine) slowAllowed(imdbID string, present bool) bool {
	switch {
	case e.hp != nil && e.hp.undub:
		return false
	case !present:
		return true
	}
	return e.deadTitles[imdbID] && (e.hp == nil || e.hp.dubAllowed)
}

// probeFilm reports why a film candidate's torrent would be a slow playback, "" when it may be
// filed: always for a Usenet release, and when the probe judged nothing.
func (e *MovieGoEngine) probeFilm(ctx context.Context, c MovieStream, hash string, f FileStat) string {
	if c.Source == "usenet" {
		return ""
	}
	slow, err := probeCandidate(ctx, hash, f.ID, f.Length)
	if err != nil {
		return ""
	}
	return slow
}
