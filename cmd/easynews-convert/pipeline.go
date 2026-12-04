package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"tiramisu/internal/usenet"
	"tiramisu/internal/usenetstore"
)

// job is one post on its way through the pipeline.
type job struct {
	p     usenetstore.Post
	rec   record
	t0    time.Time
	hit   row
	files []usenet.NZBFile
	fail  *failure // Easynews gave no release: not found, a bad NZB, an error, an abort
	err   error    // wraps errAbort: the run stops
}

// Queue sizes between the stages. A queued post is only memory: on a stop it is dropped,
// unrecorded and still parked, so the queues do not lengthen a stop.
const (
	nzbQueue  = 256 // found posts waiting for dl-nzb
	workQueue = 32  // NZBs waiting for an NNTP worker
)

// pipeline runs the posts through three stages, each its own goroutine(s):
//
//   - the searcher finds each post on Easynews, on the search pacer;
//   - the fetcher asks dl-nzb for each found post's NZB, on the dl-nzb pacer;
//   - workers (a few) lay each NZB out over NNTP, check it and file it, and ask Prowlarr
//     for a post Easynews could not give.
//
// So the NNTP work of one post runs while the next posts' Easynews requests go out. Every
// store write goes through converter.file (one at a time, in the store's own order), and done
// is called for each finished post from the calling goroutine only, so the report is written
// by one goroutine.
//
// A stop (stop set, or an abort from either Easynews stage) halts both Easynews stages at
// once, cutting any request in flight; a post cut short or still queued is dropped, neither
// recorded nor unparked, so the next run tries it again. The posts the workers hold run to
// their end. ctx cancelled interrupts those too. It returns why the run ended: "done",
// "signal", "interrupted" or "stopped: <why>".
func (c *converter) pipeline(ctx context.Context, todo []usenetstore.Post, workers int, stop *atomic.Bool,
	newRec func(usenetstore.Post) record, done func(*job)) string {
	feedCtx, cancelFeed := context.WithCancel(ctx)
	defer cancelFeed()
	var halted atomic.Bool
	var whyMu sync.Mutex
	why := ""
	halt := func(reason string) {
		whyMu.Lock()
		if why == "" {
			why = reason
		}
		whyMu.Unlock()
		halted.Store(true)
		cancelFeed()
	}
	stopped := func() bool {
		if halted.Load() {
			return true
		}
		if ctx.Err() != nil {
			halt("interrupted")
			return true
		}
		if stop != nil && stop.Load() {
			halt("signal")
			return true
		}
		return false
	}
	// The watcher cuts the Easynews stages' waits and requests short when a stop comes.
	watchDone := make(chan struct{})
	defer close(watchDone)
	go func() {
		t := time.NewTicker(50 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-watchDone:
				return
			case <-t.C:
				if stopped() {
					return
				}
			}
		}
	}()

	results := make(chan *job, 64)
	toNZB := make(chan *job, nzbQueue)
	toWork := make(chan *job, workQueue)
	var producers sync.WaitGroup
	abort := func(j *job) {
		j.err = errAbort
		j.rec.Outcome, j.rec.Detail = j.fail.outcome, j.fail.detail
		halt("stopped: " + j.fail.detail)
		results <- j
	}

	producers.Add(1)
	go func() { // the searcher
		defer producers.Done()
		defer close(toNZB)
		for _, p := range todo {
			if stopped() {
				return
			}
			j := &job{p: p, rec: newRec(p), t0: time.Now()}
			if c.searchJob(feedCtx, j) {
				return
			}
			if j.fail != nil && j.fail.abort {
				abort(j)
				return
			}
			select {
			case toNZB <- j:
			case <-feedCtx.Done():
				return
			}
		}
	}()

	producers.Add(1)
	go func() { // the fetcher
		defer producers.Done()
		defer close(toWork)
		for j := range toNZB {
			if stopped() {
				continue // dropped: the searcher stops too
			}
			if j.fail == nil {
				if c.fetchJob(feedCtx, j) {
					continue
				}
				if j.fail != nil && j.fail.abort {
					abort(j)
					continue
				}
			}
			if j.fail != nil && !j.fail.fallback {
				// Nothing more to try: an error the next run retries.
				j.rec.Outcome, j.rec.Detail = j.fail.outcome, j.fail.detail
				results <- j
				continue
			}
			select {
			case toWork <- j:
			case <-feedCtx.Done():
			}
		}
	}()

	for i := 0; i < max(workers, 1); i++ {
		producers.Add(1)
		go func() { // a worker
			defer producers.Done()
			for j := range toWork {
				if stopped() {
					continue // dropped, still parked
				}
				c.process(ctx, j)
				results <- j
			}
		}()
	}

	go func() {
		producers.Wait()
		close(results)
	}()
	for j := range results {
		j.rec.Seconds = float64(time.Since(j.t0).Milliseconds()) / 1000
		j.rec.At = time.Now().UTC()
		done(j)
	}
	whyMu.Lock()
	defer whyMu.Unlock()
	if why == "" {
		return "done"
	}
	return why
}

// interrupted reports a post cut short by ctx: it is not recorded, so the next run tries it.
func interrupted(ctx context.Context, j *job) bool {
	return errors.Is(j.err, errAbort) && ctx.Err() != nil
}
