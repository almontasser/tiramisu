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
	// prowlarrTried: the Prowlarr lane found nothing to file, so the Easynews lane does not
	// ask Prowlarr again.
	prowlarrTried bool
}

// Queue sizes between the stages. A queued post is only memory: on a stop it is dropped,
// unrecorded and still parked, so the queues do not lengthen a stop.
const (
	nzbQueue  = 256 // found posts waiting for dl-nzb
	workQueue = 32  // NZBs waiting for an NNTP worker
)

// pipeline runs the posts through two lanes (see claims): the Easynews lane, three stages
// each its own goroutine(s), and the Prowlarr lane, c.prWorkers goroutines each working on
// one group at a time (prowlarrUnit). The Easynews lane's stages:
//
//   - the searcher finds the posts on Easynews, on the search pacer: one search for all the
//     posts of a show season (groupPosts), and a search of its own for each post that one
//     did not list, and for a post with no season;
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
	st *searchStats, lst *laneStats, newRec func(usenetstore.Post) record, done func(*job)) string {
	feedCtx, cancelFeed := context.WithCancel(ctx)
	defer cancelFeed()
	pWorkers := 0
	if c.prowlarrLane && c.pr != nil {
		pWorkers = max(c.prWorkers, 1)
	}
	cl := newClaims(groupPosts(todo, c.dateBy), pWorkers)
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
		cl.close()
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
	go func() { // the searcher: the Easynews lane, from the start of the queue
		defer producers.Done()
		defer close(toNZB)
		if !c.easynewsLane {
			return
		}
		for {
			if stopped() {
				return
			}
			u := cl.takeFront()
			if u == nil {
				return
			}
			g := group{query: u.query, posts: u.posts}
			var rows []row
			listed := false
			if g.query != "" {
				var err error
				rows, err = c.en.search(feedCtx, g.query)
				switch {
				case errors.Is(err, errAbort):
					halt("stopped: " + err.Error())
					return
				case err != nil && feedCtx.Err() != nil:
					return
				case err != nil:
					// Says nothing about the posts: each is searched alone.
					c.logf("[group] %q (%d posts): %v; searching each alone", g.query, len(g.posts), err)
					st.GroupFailed++
				default:
					listed = true
				}
				st.GroupSearches++
				st.GroupPosts += len(g.posts)
			}
			matched := 0
			for _, p := range g.posts {
				if stopped() {
					return
				}
				j := &job{p: p, rec: newRec(p), t0: time.Now()}
				if note, ok := u.notes[p.ID]; ok {
					j.prowlarrTried, j.rec.Prowlarr = true, "prowlarr lane: "+note
				}
				if hit, how, ok := match(rows, p); listed && ok {
					j.hit = hit
					j.rec.Match, j.rec.Posted = "group, "+how, hit.Posted
					matched++
					st.GroupHits++
				} else {
					if g.query != "" {
						st.Fallbacks++
					} else {
						st.Alone++
					}
					if c.searchJob(feedCtx, j) {
						return
					}
					if j.fail != nil && j.fail.abort {
						abort(j)
						return
					}
				}
				select {
				case toNZB <- j:
				case <-feedCtx.Done():
					return
				}
			}
			if g.query != "" {
				c.logf("[group] %q: %d rows, %d of %d posts matched", g.query, len(rows), matched, len(g.posts))
				st.Groups = append(st.Groups, groupStat{Query: g.query, Posts: len(g.posts), Rows: len(rows), Matched: matched, Failed: !listed})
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
				if c.fetchJob(feedCtx, j, st) {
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

	for i := 0; i < pWorkers; i++ {
		producers.Add(1)
		go func() { // the Prowlarr lane, from the end of the queue
			defer producers.Done()
			defer cl.laneDone()
			for !stopped() {
				u := cl.takeBack()
				if u == nil {
					return
				}
				c.prowlarrUnit(feedCtx, ctx, u, newRec, lst, func(j *job) { results <- j }, cl)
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

// searchStats counts how the posts were found; only the searcher and the fetcher write it.
type searchStats struct {
	GroupSearches int `json:"group_searches"`
	GroupFailed   int `json:"group_searches_failed,omitempty"` // inconclusive: their posts searched alone
	GroupPosts    int `json:"group_posts"`                     // posts in a searched group
	GroupHits     int `json:"group_hits"`                      // found by their group's search
	Fallbacks     int `json:"fallbacks"`                       // in a group, but searched alone
	Alone         int `json:"alone"`                           // in no group: searched alone
	// Researched are group hits whose NZB came back empty, searched again alone.
	Researched int         `json:"researched,omitempty"`
	Groups     []groupStat `json:"groups,omitempty"`
}

type groupStat struct {
	Query   string `json:"query"`
	Posts   int    `json:"posts"`
	Rows    int    `json:"rows"` // a full page is 250: some of the show may be past it
	Matched int    `json:"matched"`
	Failed  bool   `json:"failed,omitempty"`
}

// interrupted reports a post cut short by ctx: it is not recorded, so the next run tries it.
func interrupted(ctx context.Context, j *job) bool {
	return errors.Is(j.err, errAbort) && ctx.Err() != nil
}
