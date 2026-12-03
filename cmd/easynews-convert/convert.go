package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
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
	dryRun    bool
	now       func() time.Time
	logf      func(string, ...any)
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

// convert runs one post: Easynews, then Prowlarr, and files the first release that holds
// exactly the post's size and whose sampled articles are on the servers. An error wrapping
// errAbort stops the run.
func (c *converter) convert(ctx context.Context, p usenetstore.Post, rec *record) error {
	if done, err := c.finish(p); err != nil {
		rec.Outcome, rec.Detail = outError, err.Error()
		return nil
	} else if done {
		rec.Outcome, rec.Detail = outConverted, "finished a conversion an earlier run filed"
		return nil
	}
	f := c.viaEasynews(ctx, p, rec)
	if f == nil {
		rec.Outcome = outConverted
		return nil
	}
	rec.Outcome, rec.Detail = f.outcome, f.detail
	if f.abort {
		return fmt.Errorf("%s: %w", f.detail, errAbort)
	}
	if !f.fallback {
		return nil
	}
	if c.pr == nil {
		rec.Prowlarr = "not asked: no Prowlarr"
		return nil
	}
	ok, note := c.viaProwlarr(ctx, p, rec)
	rec.Prowlarr = note
	if ok {
		rec.Outcome = outConvertedProwlarr
		rec.Detail = "easynews: " + rec.Detail
	}
	if ctx.Err() != nil {
		return fmt.Errorf("%v: %w", ctx.Err(), errAbort)
	}
	return nil
}

// finish unparks a post an earlier run filed (usenetstore.Store.Finish). A dry run only
// reports it.
func (c *converter) finish(p usenetstore.Post) (bool, error) {
	if c.dryRun {
		_, ok := c.store.Filed(p.ID)
		return ok, nil
	}
	return c.store.Finish(p.ID)
}

func (c *converter) viaEasynews(ctx context.Context, p usenetstore.Post, rec *record) *failure {
	easyErr := func(err error) *failure {
		return &failure{outcome: outError, detail: err.Error(), abort: errors.Is(err, errAbort) || ctx.Err() != nil}
	}
	hit, how, ok, err := find(ctx, c.en, p)
	if err != nil {
		return easyErr(err)
	}
	if !ok {
		return &failure{outcome: outNotFound, detail: "Easynews lists no post with its hash, or its name and size", fallback: true}
	}
	rec.Match, rec.Posted = how, hit.Posted
	data, err := c.en.nzb(ctx, hit)
	if err != nil {
		return easyErr(err)
	}
	files, err := usenet.ParseNZBFiles(bytes.NewReader(data))
	if err != nil || len(files) == 0 {
		return &failure{outcome: outError, detail: fmt.Sprintf("easynews NZB (%d bytes): %v", len(data), err), fallback: true}
	}
	rel, f := c.layoutAndCheck(ctx, files, p, rec)
	if f != nil {
		f.abort = ctx.Err() != nil
		return f
	}
	return c.file(p, rel, usenetstore.Source{GUID: "easynews:" + hit.Hash, Indexer: "easynews"})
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

// file stores the release under the post's id; a dry run stores nothing.
func (c *converter) file(p usenetstore.Post, rel *usenet.Release, src usenetstore.Source) *failure {
	if c.dryRun {
		return nil
	}
	if err := c.store.Convert(p.ID, rel, src, c.now()); err != nil {
		return &failure{outcome: outError, detail: "store: " + err.Error()}
	}
	return nil
}

// viaProwlarr searches the tagged Usenet indexers by the post's name and files the first
// result whose video holds exactly the post's size. Each NZB fetched counts a grab, so at
// most c.maxGrabs are.
func (c *converter) viaProwlarr(ctx context.Context, p usenetstore.Post, rec *record) (bool, string) {
	results, err := c.pr.search(ctx, p.Filename)
	if err != nil {
		return false, err.Error()
	}
	cands := candidates(results, p.Filename, p.Size)
	note := fmt.Sprintf("%d results, %d named as the post", len(results), len(cands))
	if len(cands) == 0 {
		if short := shortQuery(p.Filename); short != "" && !sameName(short, p.Filename) {
			more, err := c.pr.search(ctx, short)
			if err != nil {
				return false, note + "; short query: " + err.Error()
			}
			cands = candidates(more, p.Filename, p.Size)
			note += fmt.Sprintf("; short query: %d results, %d named as the post", len(more), len(cands))
		}
	}
	for i, r := range cands {
		if i >= c.maxGrabs {
			note += fmt.Sprintf("; %d more not fetched (at most %d NZBs a post)", len(cands)-i, c.maxGrabs)
			break
		}
		data, err := c.pr.fetch(ctx, r.DownloadUrl)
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
