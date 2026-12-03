package prowlarr

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"
)

// feedFake serves the recent TV feed of a torrent indexer (2, 250 releases, newest first) and
// a Usenet indexer (1) that refuses an empty query.
type feedFake struct {
	mu    sync.Mutex
	pages map[int][]int // indexer -> offsets asked
}

func newFeedFake(t *testing.T) (*feedFake, *Client) {
	f := &feedFake{pages: map[int][]int{}}
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/tag":
			fmt.Fprint(w, `[{"id":1,"label":"tiramisu"}]`)
		case "/api/v1/indexer":
			fmt.Fprint(w, `[{"id":1,"name":"Geek","enable":true,"protocol":"usenet","tags":[1],"capabilities":{"tvSearchParams":["q","tvdbId"]}},
				{"id":2,"name":"Tor","enable":true,"protocol":"torrent","tags":[1],"capabilities":{"tvSearchParams":["q","season","ep"]}},
				{"id":3,"name":"Films","enable":true,"protocol":"torrent","tags":[1],"capabilities":{"movieSearchParams":["q"]}}]`)
		case "/api/v1/search":
			q := r.URL.Query()
			ix, _ := strconv.Atoi(q.Get("indexerIds"))
			off, _ := strconv.Atoi(q.Get("offset"))
			f.mu.Lock()
			f.pages[ix] = append(f.pages[ix], off)
			f.mu.Unlock()
			if q.Get("query") != "" || q.Get("categories") != "5000" || q.Get("type") != "tvsearch" {
				http.Error(w, "bad", 400)
				return
			}
			if ix == 1 {
				http.Error(w, "empty query", 400)
				return
			}
			var items []ProwlarrResult
			for i := off; i < min(off+100, 250); i++ {
				items = append(items, ProwlarrResult{Guid: fmt.Sprintf("g%d", i), Title: fmt.Sprintf("Show.S01E%02d.1080p", i%99+1),
					InfoHash: fmt.Sprintf("%040x", i+1), Protocol: "torrent", IndexerID: 2, PublishDate: now.Add(-time.Duration(i) * time.Minute)})
			}
			json.NewEncoder(w).Encode(items)
		}
	}))
	t.Cleanup(srv.Close)
	return f, NewClient(ConfigProwlarr{Enabled: true, URL: srv.URL, APIKey: "k", Usenet: true})
}

func (f *feedFake) asked(ix int) []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.pages[ix]...)
}

// Sonarr's recent-feed rule (HttpIndexerBase.FetchReleases, isRecent): with no mark, the first
// page only; with one, page on until a page holds the marked release or an older one. An
// indexer whose empty query fails is reported, and one with no TV search is not asked.
func TestRecentTVFeedPagesToTheMark(t *testing.T) {
	ctx := context.Background()
	f, c := newFeedFake(t)
	res, err := c.FetchRecentTV(ctx, nil, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.asked(2); len(got) != 1 || len(res.Streams) != 100 {
		t.Fatalf("no mark: pages %v, %d streams", got, len(res.Streams))
	}
	if m := res.Marks[2]; m.GUID != "g0" {
		t.Errorf("mark %+v; want the newest, g0", m)
	}
	if len(res.Failed) != 1 || res.Failed[0] != 1 || len(f.asked(3)) != 0 {
		t.Errorf("failed %v; the film indexer asked %v", res.Failed, f.asked(3))
	}

	f, c = newFeedFake(t)
	mark := FeedMark{GUID: "g150", PublishDate: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC).Add(-150 * time.Minute)}
	res, _ = c.FetchRecentTV(ctx, map[int]FeedMark{2: mark}, true, func(id int) bool { return id == 1 })
	if got := f.asked(2); len(got) != 2 || got[1] != 100 {
		t.Errorf("mark on page 2: pages %v", got)
	}
	if len(f.asked(1)) != 0 {
		t.Error("a skipped indexer was asked")
	}
	// Usenet off: the Usenet indexer gets nothing.
	f, c = newFeedFake(t)
	c.FetchRecentTV(ctx, nil, false, nil)
	if len(f.asked(1)) != 0 {
		t.Error("Usenet asked with usenet off")
	}
}
