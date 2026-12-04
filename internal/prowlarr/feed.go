package prowlarr

import (
	"context"
	"log"
	"slices"
	"strconv"
	"sync"
	"time"
)

// tvCategory is Newznab's TV parent category: Prowlarr answers it with its subcategories,
// anime (5070) included.
const tvCategory = 5000

// FeedMark is the newest release an indexer's recent feed returned last time, as Sonarr keeps
// one per indexer (lastRssSyncReleaseInfo). The guid stands in for Sonarr's download URL,
// which carries an API key and is never stored.
type FeedMark struct {
	GUID        string    `json:"guid"`
	PublishDate time.Time `json:"publish_date"`
}

// FeedResult is one pass of the recent TV feed.
type FeedResult struct {
	Streams []Stream
	// Marks is the new mark of each indexer that answered with releases.
	Marks map[int]FeedMark
	// Failed lists the indexers whose empty query failed: the feed sets them aside a while.
	Failed []int
}

// FetchRecentTV reads each tagged indexer's recent TV releases: no query, the TV category,
// page after page while the page is full, until a page reaches the release marked last time
// (one older than the mark, or the mark itself) or 1,000 results. An indexer with no mark
// gets its first page only. This is Sonarr's recent-feed rule (HttpIndexerBase.FetchReleases
// with isRecent, Sonarr v5-develop, read 2026-12-04). Usenet indexers are asked only with
// usenet; skip leaves an indexer out. An indexer Prowlarr has in its back-off is left out
// before skip is asked, as Sonarr's IndexerFactory.RssEnabled leaves it out of its RSS sync:
// it is neither asked nor failed, so the caller's own back-off does not move. Nothing is resolved: a torrent listed without a hash
// keeps its download link, as FetchQuery returns it.
func (c *Client) FetchRecentTV(ctx context.Context, marks map[int]FeedMark, usenet bool, skip func(id int) bool) (FeedResult, error) {
	out := FeedResult{Marks: map[int]FeedMark{}}
	if c == nil {
		return out, nil
	}
	cat, err := c.catalogue(ctx)
	if err != nil {
		return out, err
	}
	targets, err := cat.targets(c.cfg.Tags(), nil, c.cfg.Usenet && usenet)
	if err != nil {
		return out, err
	}
	type answer struct {
		items []ProwlarrResult
		ok    bool
	}
	till, _ := c.backedOff(ctx) // unknown: nothing is left out
	now := time.Now()
	var asked []target
	var leftOut []indexerInfo
	for _, t := range targets {
		if len(t.TV) == 0 {
			continue
		}
		if _, out := inBackOff(till, t.ID, now); out {
			leftOut = append(leftOut, t.indexerInfo)
			continue
		}
		if skip == nil || !skip(t.ID) {
			asked = append(asked, t)
		}
	}
	c.shared.logLeftOut("the feed", leftOut, till)
	answers := make([]answer, len(asked))
	var wg sync.WaitGroup
	for i, t := range asked {
		wg.Add(1)
		go func() {
			defer wg.Done()
			items, ok := c.recentPages(ctx, t.indexerInfo, marks[t.ID])
			answers[i] = answer{items, ok}
		}()
	}
	wg.Wait()

	seen := map[string]bool{}
	var results []ProwlarrResult
	for i, a := range answers {
		id := asked[i].ID
		if !a.ok {
			out.Failed = append(out.Failed, id)
			continue
		}
		var newest FeedMark
		for _, r := range a.items {
			if r.PublishDate.After(newest.PublishDate) {
				newest = FeedMark{GUID: r.Guid, PublishDate: r.PublishDate}
			}
			key, ok := releaseKey(&r)
			if !ok || seen[key] {
				continue
			}
			seen[key] = true
			results = append(results, r)
		}
		if newest.GUID != "" {
			out.Marks[id] = newest
		}
	}
	out.Streams, _ = c.mapStreams(ctx, results, nil, false)
	return out, nil
}

// recentPages pages one indexer's empty TV query; ok is false when its first page failed.
func (c *Client) recentPages(ctx context.Context, ix indexerInfo, mark FeedMark) ([]ProwlarrResult, bool) {
	var items []ProwlarrResult
	for offset := 0; offset < maxResults; offset += pageSize {
		if ix.Usenet && !budget.take() {
			log.Printf("[Prowlarr] Usenet query budget spent: indexer %d left out of the feed", ix.ID)
			return items, offset > 0
		}
		p := newRequest(ix, "tvsearch", "", "feed").params
		p.Set("categories", strconv.Itoa(tvCategory))
		p.Set("limit", strconv.Itoa(pageSize))
		p.Set("offset", strconv.Itoa(offset))
		page, err := c.page(ctx, p)
		if err != nil {
			return items, offset > 0
		}
		items = append(items, page...)
		if len(page) == 0 || mark.GUID == "" || reachesMark(page, mark) || len(page) < pageSize {
			break
		}
	}
	return items, true
}

// reachesMark reports a page that holds the marked release or one older than it.
func reachesMark(page []ProwlarrResult, mark FeedMark) bool {
	return slices.ContainsFunc(page, func(r ProwlarrResult) bool {
		return r.Guid == mark.GUID || (!r.PublishDate.IsZero() && r.PublishDate.Before(mark.PublishDate))
	})
}
