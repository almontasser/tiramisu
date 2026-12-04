package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"tiramisu/internal/prowlarr"
	"tiramisu/internal/usenet"
	"tiramisu/internal/usenetstore"
)

// converter turns parked Easynews posts into NNTP releases under their old ids.
type converter struct {
	store *usenetstore.Store
	en    *easynews
	pr    *prowlarrSearch // nil: no fallback
	// layout is usenet.FromNZB on the servers; check is usenetstore.CheckRelease. Tests
	// replace both.
	layout    func(ctx context.Context, files []usenet.NZBFile, name string) (*usenet.Release, error)
	check     func(ctx context.Context, rel *usenet.Release) error
	tries     int           // attempts of a layout or check that failed without an answer
	retryWait time.Duration // between them
	maxGrabs  int           // Prowlarr NZBs fetched per post at most
	dateBy    string        // date-named shows grouped by the year or the month (dateByYear, dateByMonth)
	// The lanes: easynewsLane takes posts from the start of the queue, prowlarrLane (with pr
	// set) from its end, prWorkers posts at once.
	easynewsLane, prowlarrLane bool
	prWorkers                  int
	dryRun                     bool
	now                        func() time.Time
	logf                       func(string, ...any)
	mu                         sync.Mutex // one store write at a time
}

// failure is why one source could not convert a post.
type failure struct {
	outcome string // not-found, size-mismatch, articles-missing, layout-refused, error
	detail  string
	// fallback: Prowlarr may still find the post. An Easynews answer that said nothing
	// (throttling, a timeout) or a server that did not answer is left for the next run.
	fallback bool
	abort    bool // the run must stop: see errAbort
}

func (f *failure) Error() string { return f.outcome + ": " + f.detail }

// searchJob finds the post on Easynews alone (its name, else a shorter query). It leaves
// j.hit, or j.fail: not-found (Prowlarr may still find it), an inconclusive answer or an abort.
// drop is a search cut short by the run stopping: the post is not recorded.
func (c *converter) searchJob(ctx context.Context, j *job) (drop bool) {
	hit, how, ok, err := find(ctx, c.en, j.p)
	switch {
	case errors.Is(err, errAbort):
		j.fail = &failure{outcome: outError, detail: err.Error(), abort: true}
	case err != nil && ctx.Err() != nil:
		return true
	case err != nil:
		j.fail = &failure{outcome: outError, detail: err.Error()}
	case !ok:
		j.fail = &failure{outcome: outNotFound, detail: "Easynews lists no post with its hash, or its name and size", fallback: true}
	default:
		j.hit = hit
		j.rec.Match, j.rec.Posted = how, hit.Posted
	}
	return false
}

// fetchJob asks dl-nzb for the hit's NZB and parses it into j.files, or leaves j.fail. A
// group's hit can be minutes old when its NZB is asked for: one that comes back empty is
// searched for again alone, and its NZB asked for once more.
func (c *converter) fetchJob(ctx context.Context, j *job, st *searchStats) (drop bool) {
	for attempt := 0; ; attempt++ {
		data, err := c.en.nzb(ctx, j.hit)
		switch {
		case errors.Is(err, errAbort):
			j.fail = &failure{outcome: outError, detail: err.Error(), abort: true}
			return false
		case err != nil && ctx.Err() != nil:
			return true
		case err != nil:
			j.fail = &failure{outcome: outError, detail: err.Error()}
			return false
		}
		files, err := usenet.ParseNZBFiles(bytes.NewReader(data))
		if err == nil && len(files) > 0 {
			j.files = files
			return false
		}
		if attempt == 0 && strings.HasPrefix(j.rec.Match, "group") {
			st.Researched++
			c.logf("[group] %s: the NZB came back empty (%d bytes): searching the post alone", j.p.ID, len(data))
			if drop := c.searchJob(ctx, j); drop || j.fail != nil {
				return drop
			}
			j.rec.Match += " (group hit's NZB empty)"
			continue
		}
		j.fail = &failure{outcome: outError, detail: fmt.Sprintf("easynews NZB (%d bytes): %v", len(data), err), fallback: true}
		return false
	}
}

// process runs the NNTP part of one post: lay out the Easynews NZB, check it and file it, and
// when that fails (or Easynews had no release) and Prowlarr may still help, Prowlarr. j.err
// wraps errAbort when the run was interrupted (or Easynews stopped it).
func (c *converter) process(ctx context.Context, j *job) {
	rec := &j.rec
	f := j.fail
	if f == nil {
		rel, lf := c.layoutAndCheck(ctx, j.files, j.p, rec)
		if lf == nil {
			lf = c.file(j.p, rel, usenetstore.Source{GUID: "easynews:" + j.hit.Hash, Indexer: "easynews"})
		}
		if lf != nil {
			lf.abort = ctx.Err() != nil
		}
		f = lf
	}
	if f == nil {
		rec.Outcome = outConverted
		return
	}
	rec.Outcome, rec.Detail = f.outcome, f.detail
	if f.abort {
		j.err = fmt.Errorf("%s: %w", f.detail, errAbort)
		return
	}
	if !f.fallback {
		return
	}
	if j.prowlarrTried {
		return // the Prowlarr lane found nothing to file: rec.Prowlarr says what
	}
	if c.pr == nil {
		rec.Prowlarr = "not asked: no Prowlarr"
		return
	}
	ok, note := c.viaProwlarr(ctx, j.p, rec)
	rec.Prowlarr = note
	if ok {
		rec.Outcome = outConvertedProwlarr
		rec.Detail = "easynews: " + rec.Detail
	}
	if ctx.Err() != nil {
		j.err = fmt.Errorf("%v: %w", ctx.Err(), errAbort)
	}
}

// finish unparks a post an earlier run filed (usenetstore.Store.Finish). A dry run only
// reports it.
func (c *converter) finish(p usenetstore.Post) (bool, error) {
	if c.dryRun {
		_, ok := c.store.Filed(p.ID)
		return ok, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.store.Finish(p.ID)
}

// layoutAndCheck lays the release out, compares its size with the post's and checks its
// article sample. A layout or check that got no answer is asked again, c.tries in all.
func (c *converter) layoutAndCheck(ctx context.Context, files []usenet.NZBFile, p usenetstore.Post, rec *record) (*usenet.Release, *failure) {
	var rel *usenet.Release
	err := c.retry(ctx, func() error {
		var err error
		rel, err = c.layout(ctx, files, p.Filename)
		return err
	})
	switch {
	case errors.Is(err, usenet.ErrNoArticle):
		return nil, &failure{outcome: outArticlesMissing, detail: err.Error(), fallback: true}
	case err != nil && (unanswered(err) || strings.Contains(err.Error(), "first article of")):
		// An article fetch that failed without a 430 (a 4xx/5xx answer, a protocol or yEnc
		// error) says nothing about the release: the next run tries again.
		return nil, &failure{outcome: outError, detail: "layout: " + err.Error()}
	case err != nil:
		return nil, &failure{outcome: outLayoutRefused, detail: err.Error(), fallback: true}
	}
	rec.Layout, rec.Articles = describe(rel)
	if rel.Size != p.Size {
		return nil, &failure{outcome: outSizeMismatch,
			detail: fmt.Sprintf("the NZB's video %s holds %d bytes, the post %d", rel.Name, rel.Size, p.Size), fallback: true}
	}
	err = c.retry(ctx, func() error { return c.check(ctx, rel) })
	switch {
	case errors.Is(err, usenet.ErrNoArticle):
		return nil, &failure{outcome: outArticlesMissing, detail: err.Error(), fallback: true}
	case err != nil:
		return nil, &failure{outcome: outError, detail: "check: " + err.Error()}
	}
	return rel, nil
}

// retry runs f until it succeeds, an article is reported missing, or c.tries attempts ran.
func (c *converter) retry(ctx context.Context, f func() error) error {
	var err error
	for i := 0; i < max(c.tries, 1); i++ {
		if i > 0 {
			if sleepCtx(ctx, c.retryWait) != nil {
				return ctx.Err()
			}
		}
		err = f()
		if err == nil || errors.Is(err, usenet.ErrNoArticle) || ctx.Err() != nil || !unanswered(err) {
			return err
		}
	}
	return err
}

// unanswered is a failure that says nothing about the release: a timeout, a dropped or
// refused connection, a server error. Everything else (a 7z, a compressed set, names that
// give no order) is the release's own.
func unanswered(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "could not check") ||
		strings.Contains(err.Error(), "login refused") || strings.Contains(err.Error(), "greeting")
}

func describe(rel *usenet.Release) (string, int) {
	n := 0
	for _, v := range rel.Volumes {
		n += len(v.IDs)
	}
	if len(rel.Volumes) == 1 && len(rel.Extents) == 1 && rel.Extents[0].Offset == 0 {
		return "video", n
	}
	return fmt.Sprintf("RAR set, %d volumes", len(rel.Volumes)), n
}

// file stores the release under the post's id; a dry run stores nothing. One post is filed at
// a time, each in the store's own order: layout, usenet.json, then its removal from
// easynews.json.
func (c *converter) file(p usenetstore.Post, rel *usenet.Release, src usenetstore.Source) *failure {
	if c.dryRun {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.store.Convert(p.ID, rel, src, c.now()); err != nil {
		return &failure{outcome: outError, detail: "store: " + err.Error()}
	}
	return nil
}

// viaProwlarr searches the tagged Usenet indexers by the post's name and files the first
// result whose video holds exactly the post's size. Each NZB fetched counts a grab, so at
// most c.maxGrabs are.
func (c *converter) viaProwlarr(ctx context.Context, p usenetstore.Post, rec *record) (bool, string) {
	cands, note, err := c.prowlarrByName(ctx, p)
	if err != nil {
		return false, note
	}
	ok, more := c.tryProwlarr(ctx, ctx, p, cands, rec)
	return ok, note + more
}

// prowlarrByName searches Prowlarr for the post by its name, then by shortQuery when that
// finds none named as the post. err is a search that failed; note says what was found.
func (c *converter) prowlarrByName(ctx context.Context, p usenetstore.Post) ([]prowlarr.ProwlarrResult, string, error) {
	results, err := c.pr.search(ctx, p.Filename)
	if err != nil {
		return nil, err.Error(), err
	}
	cands := candidates(results, p.Filename, p.Size)
	note := fmt.Sprintf("%d results, %d named as the post", len(results), len(cands))
	if len(cands) == 0 {
		if short := shortQuery(p.Filename); short != "" && !sameName(short, p.Filename) {
			more, err := c.pr.search(ctx, short)
			if err != nil {
				return nil, note + "; short query: " + err.Error(), err
			}
			cands = candidates(more, p.Filename, p.Size)
			note += fmt.Sprintf("; short query: %d results, %d named as the post", len(more), len(cands))
		}
	}
	return cands, note, nil
}

// tryProwlarr fetches the candidates' NZBs (c.maxGrabs at most, each a grab) on httpCtx, and
// lays out, checks and files on ctx the first whose video holds exactly the post's size.
func (c *converter) tryProwlarr(httpCtx, ctx context.Context, p usenetstore.Post, cands []prowlarr.ProwlarrResult, rec *record) (bool, string) {
	note := ""
	for i, r := range cands {
		if i >= c.maxGrabs {
			note += fmt.Sprintf("; %d more not fetched (at most %d NZBs a post)", len(cands)-i, c.maxGrabs)
			break
		}
		data, err := c.pr.fetchNZB(httpCtx, r.DownloadUrl)
		if err != nil {
			note += fmt.Sprintf("; %s: %v", r.Indexer, err)
			continue
		}
		files, err := usenet.ParseNZBFiles(bytes.NewReader(data))
		if err != nil || len(files) == 0 {
			note += fmt.Sprintf("; %s: NZB: %v", r.Indexer, err)
			continue
		}
		var probe record
		rel, f := c.layoutAndCheck(ctx, files, p, &probe)
		if f != nil {
			note += fmt.Sprintf("; %s: %s", r.Indexer, f.Error())
			continue
		}
		_, guid := prowlarr.UsenetID(r.Guid, r.Indexer)
		if f := c.file(p, rel, usenetstore.Source{GUID: guid, Indexer: r.Indexer, IndexerID: r.IndexerID}); f != nil {
			note += fmt.Sprintf("; %s: %s", r.Indexer, f.Error())
			continue
		}
		rec.Layout, rec.Articles = probe.Layout, probe.Articles
		return true, note + fmt.Sprintf("; filed from %s", r.Indexer)
	}
	return false, note
}
