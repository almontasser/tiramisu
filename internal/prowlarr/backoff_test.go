package prowlarr

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// statusJSON is an /api/v1/indexerstatus body that lists each id disabled until till.
func statusJSON(till time.Time, ids ...int) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = fmt.Sprintf(`{"indexerId":%d,"disabledTill":%q}`, id, till.UTC().Format(time.RFC3339))
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// prowlarrRefuses answers as Prowlarr does for an indexer in its back-off: HTTP 400.
func prowlarrRefuses(disabled ...int) func(int, map[string][]string) (int, []ProwlarrResult) {
	return func(ix int, _ map[string][]string) (int, []ProwlarrResult) {
		for _, d := range disabled {
			if ix == d {
				return 400, nil
			}
		}
		return 200, nil
	}
}

var bbS1 = Query{Type: "series", IMDb: "tt0903747", TVDB: 81189, Title: "Breaking Bad", Seasons: []int{1}}

// An indexer Prowlarr has in its back-off is left out of the search, as Sonarr's
// IndexerFactory.FilterBlockedIndexers leaves it out, and is no failure: the search stays
// complete and strict. 2, 3, 5 and 6 are every torrent indexer searched by text, so their 400s
// fail the text query when they are asked.
func TestBackedOffIndexersAreLeftOut(t *testing.T) {
	ctx := context.Background()
	textIndexers := []int{2, 3, 5, 6}

	// The Pirate Bay alone, as live on 2026-12-04.
	f := newFake(t)
	f.statusBody = statusJSON(time.Now().Add(20*time.Hour), 3)
	f.answer = prowlarrRefuses(3)
	_, st, err := f.client(true).FetchQuery(ctx, bbS1, nil)
	if err != nil || !st.Complete || !st.Strict {
		t.Fatalf("indexer 3 in back-off: %+v, %v; want complete and strict", st, err)
	}
	if got := filterLines(f.sent(), "3 "); len(got) != 0 {
		t.Errorf("indexer 3 in back-off was asked: %v", got)
	}

	f = newFake(t)
	f.statusBody = statusJSON(time.Now().Add(20*time.Hour), textIndexers...)
	f.answer = prowlarrRefuses(textIndexers...)
	_, st, err = f.client(true).FetchQuery(ctx, bbS1, nil)
	if err != nil || !st.Complete || !st.Strict {
		t.Fatalf("text indexers in back-off: %+v, %v; want complete and strict", st, err)
	}
	if got := filterLines(f.sent(), "2 ", "3 ", "5 ", "6 "); len(got) != 0 {
		t.Errorf("indexers in back-off were asked: %v", got)
	}
	if got := filterLines(f.sent(), "1 ", "7 ", "9 "); len(got) == 0 {
		t.Error("the other indexers were not asked")
	}

	// A back-off that has ended: they are asked again, and their failures count.
	f = newFake(t)
	f.statusBody = statusJSON(time.Now().Add(-time.Minute), textIndexers...)
	f.answer = prowlarrRefuses(textIndexers...)
	_, st, err = f.client(true).FetchQuery(ctx, bbS1, nil)
	if err != nil || st.Complete || st.Strict {
		t.Errorf("back-off ended, text indexers fail: %+v, %v; want not complete", st, err)
	}
	if got := filterLines(f.sent(), "3 "); len(got) == 0 {
		t.Error("indexer 3 out of its back-off was not asked")
	}

	// The status cannot be read: nothing is left out, as before.
	f = newFake(t)
	f.statusCode, f.statusBody = 500, "boom"
	f.answer = prowlarrRefuses(textIndexers...)
	_, st, err = f.client(true).FetchQuery(ctx, bbS1, nil)
	if err != nil || st.Complete || st.Strict {
		t.Errorf("status unknown, text indexers fail: %+v, %v; want not complete", st, err)
	}
	if got := filterLines(f.sent(), "3 "); len(got) == 0 {
		t.Error("status unknown: indexer 3 was not asked")
	}
}

// Every indexer the search would ask is in back-off: nothing was asked, the search did not
// complete.
func TestEveryIndexerBackedOff(t *testing.T) {
	f := newFake(t)
	f.statusBody = statusJSON(time.Now().Add(time.Hour), 1, 2, 3, 4, 5, 6, 7, 8, 9)
	_, _, err := f.client(true).FetchQuery(context.Background(), bbS1, nil)
	if err == nil || !strings.Contains(err.Error(), "back-off") {
		t.Errorf("err %v; want every indexer in back-off", err)
	}
	if got := f.sent(); len(got) != 0 {
		t.Errorf("asked %v", got)
	}

	// Only the Usenet indexers are left: a Usenet answer never makes a search complete.
	f = newFake(t)
	f.statusBody = statusJSON(time.Now().Add(time.Hour), 2, 3, 5, 6, 7)
	f.answer = func(ix int, _ map[string][]string) (int, []ProwlarrResult) {
		if ix == 1 {
			return 200, []ProwlarrResult{nzbgeekResult("d665f62cde919a53dc86cfc5d4803986", "Breaking.Bad.S01E01.1080p.BluRay-GRP")}
		}
		return 200, nil
	}
	streams, st, err := f.client(true).FetchQuery(context.Background(), bbS1, nil)
	if err != nil || len(streams) != 1 || st.Complete || st.Strict {
		t.Errorf("torrent indexers in back-off: %d streams, %+v, %v; want the Usenet release, not complete", len(streams), st, err)
	}
}

// The status is read once per statusTTL, by every client of one Prowlarr.
func TestIndexerStatusCached(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	f.statusBody = statusJSON(time.Now().Add(time.Hour), 3)
	for s := 1; s <= 3; s++ {
		q := bbS1
		q.Seasons = []int{s}
		if _, _, err := f.client(true).FetchQuery(ctx, q, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.client(true).SearchWithOptions(ctx, "artist album", SearchOptions{}); err != nil {
		t.Fatal(err)
	}
	if f.hits() != 1 {
		t.Errorf("indexerstatus read %d times within its TTL; want 1", f.hits())
	}

	// A failed read is kept too: a hung Prowlarr costs one read per TTL.
	f = newFake(t)
	f.statusCode = 500
	for s := 1; s <= 2; s++ {
		q := bbS1
		q.Seasons = []int{s}
		f.client(true).FetchQuery(ctx, q, nil)
	}
	if f.hits() != 1 {
		t.Errorf("failed indexerstatus read %d times within its TTL; want 1", f.hits())
	}

	old := statusTTL
	statusTTL = 0
	t.Cleanup(func() { statusTTL = old })
	q := bbS1
	q.Seasons = []int{9}
	f.client(true).FetchQuery(ctx, q, nil)
	if f.hits() != 2 {
		t.Errorf("indexerstatus read %d times past its TTL; want 2", f.hits())
	}
}

func TestSearchWithOptionsLeavesOutBackedOff(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	f.statusBody = statusJSON(time.Now().Add(time.Hour), 3)
	c := f.client(true)
	if _, err := c.SearchWithOptions(ctx, "artist album", SearchOptions{IndexerIDs: []int{2, 3}}); err != nil {
		t.Fatal(err)
	}
	if got := f.sent(); len(got) != 1 || !strings.HasPrefix(got[0], "2 search") {
		t.Errorf("sent %v; want indexer 2 alone", got)
	}
	if _, err := c.SearchWithOptions(ctx, "artist album", SearchOptions{IndexerIDs: []int{3}}); err == nil || !strings.Contains(err.Error(), "back-off") {
		t.Errorf("only indexer 3, in back-off: err %v", err)
	}
}

// The feed leaves out an indexer Prowlarr has in its back-off before asking skip: it is
// neither asked nor failed, so the feed's own back-off does not move.
func TestRecentTVFeedLeavesOutBackedOff(t *testing.T) {
	var asked []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/tag":
			fmt.Fprint(w, `[{"id":1,"label":"tiramisu"}]`)
		case "/api/v1/indexer":
			fmt.Fprint(w, `[{"id":2,"name":"Tor","enable":true,"protocol":"torrent","tags":[1],"capabilities":{"tvSearchParams":["q"]}},
				{"id":3,"name":"The Pirate Bay","enable":true,"protocol":"torrent","tags":[1],"capabilities":{"tvSearchParams":["q"]}}]`)
		case "/api/v1/indexerstatus":
			fmt.Fprint(w, statusJSON(time.Now().Add(time.Hour), 3))
		case "/api/v1/search":
			ix, _ := strconv.Atoi(r.URL.Query().Get("indexerIds"))
			asked = append(asked, ix)
			if ix == 3 {
				http.Error(w, "disabled", 400)
				return
			}
			fmt.Fprint(w, `[]`)
		}
	}))
	t.Cleanup(srv.Close)
	c := NewClient(ConfigProwlarr{Enabled: true, URL: srv.URL, APIKey: "k"})
	var skipped []int
	res, err := c.FetchRecentTV(context.Background(), nil, false, func(id int) bool { skipped = append(skipped, id); return false })
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Failed) != 0 || fmt.Sprint(skipped) != "[2]" || fmt.Sprint(asked) != "[2]" {
		t.Errorf("failed %v, skip asked for %v, indexers asked %v; want none failed, 2 alone", res.Failed, skipped, asked)
	}
}

func (f *fakeProwlarr) hits() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.statusHits
}
