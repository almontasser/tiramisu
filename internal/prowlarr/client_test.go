package prowlarr

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeProwlarr answers the Prowlarr API from the caps fixture (today's /api/v1/indexer, keys
// removed) and records every search request.
type fakeProwlarr struct {
	t   *testing.T
	srv *httptest.Server

	mu         sync.Mutex
	tags       string // /api/v1/tag body
	tagCode    int
	indexers   []byte
	statusBody string
	statusCode int
	statusHits int // GET /api/v1/indexerstatus calls
	searches   []map[string][]string
	rawQueries []string
	downloads  int
	// answer returns an indexer's results for one search request; nil: none.
	answer func(ix int, q map[string][]string) (int, []ProwlarrResult)
	delay  func(ix int) time.Duration
}

func newFake(t *testing.T) *fakeProwlarr {
	t.Helper()
	data, err := os.ReadFile("testdata/indexers.json")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeProwlarr{t: t, indexers: data, tagCode: 200, statusCode: 200, statusBody: "[]",
		tags: `[{"id":1,"label":"tiramisu"},{"id":2,"label":"private"}]`}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	resetBudget(t, 0)
	return f
}

func resetBudget(t *testing.T, n int) {
	budget.mu.Lock()
	budget.limit, budget.used, budget.day = n, 0, ""
	budget.mu.Unlock()
	t.Cleanup(func() { SetDailyQueryBudget(0) })
}

func (f *fakeProwlarr) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Api-Key") != "key" && strings.HasPrefix(r.URL.Path, "/api/") {
		http.Error(w, "no key", http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	switch r.URL.Path {
	case "/api/v1/tag":
		code, body := f.tagCode, f.tags
		f.mu.Unlock()
		w.WriteHeader(code)
		fmt.Fprint(w, body)
	case "/api/v1/indexer":
		body := f.indexers
		f.mu.Unlock()
		w.Write(body)
	case "/api/v1/indexerstatus":
		f.statusHits++
		code, body := f.statusCode, f.statusBody
		f.mu.Unlock()
		w.WriteHeader(code)
		fmt.Fprint(w, body)
	case "/api/v1/search":
		q := map[string][]string(r.URL.Query())
		f.searches = append(f.searches, q)
		f.rawQueries = append(f.rawQueries, r.URL.RawQuery)
		answer, delay := f.answer, f.delay
		f.mu.Unlock()
		ix, _ := strconv.Atoi(r.URL.Query().Get("indexerIds"))
		if delay != nil {
			time.Sleep(delay(ix))
		}
		code, items := 200, []ProwlarrResult(nil)
		if answer != nil {
			code, items = answer(ix, q)
		}
		w.WriteHeader(code)
		if items == nil {
			items = []ProwlarrResult{}
		}
		json.NewEncoder(w).Encode(items)
	case "/download":
		f.downloads++
		f.mu.Unlock()
		http.Redirect(w, r, "/nzb?apikey=indexer-secret", http.StatusFound)
	case "/nzb":
		f.mu.Unlock()
		fmt.Fprint(w, `<nzb><file subject="x"><segments><segment number="1">a@b</segment></segments></file></nzb>`)
	default:
		f.mu.Unlock()
		http.NotFound(w, r)
	}
}

func (f *fakeProwlarr) client(usenet bool, tags ...string) *Client {
	cfg := ConfigProwlarr{Enabled: true, APIKey: "key", URL: f.srv.URL, Usenet: usenet}
	if tags != nil {
		cfg.IndexerTags = tags
	}
	return NewClient(cfg)
}

// sent lists the requests as "indexer type query", sorted.
func (f *fakeProwlarr) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, q := range f.searches {
		line := strings.Join(q["indexerIds"], ",") + " " + q["type"][0] + " " + q["query"][0]
		if c := q["categories"]; len(c) > 0 {
			line += " cat=" + strings.Join(c, ",")
		}
		if q["offset"] != nil && q["offset"][0] != "0" {
			line += " offset=" + q["offset"][0]
		}
		out = append(out, line)
	}
	sort.Strings(out)
	return out
}

func (f *fakeProwlarr) reset() {
	f.mu.Lock()
	f.searches, f.rawQueries, f.downloads = nil, nil, 0
	f.mu.Unlock()
}

func sameLines(t *testing.T, what string, got, want []string) {
	t.Helper()
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Errorf("%s:\n got  %q\n want %q", what, got, want)
	}
}

// The plan per indexer for the four titles of the design's live test: {TvdbId} to 1, 7 and
// 9, text to 2, 3, 5 and 6, nothing to 4 for TV, nothing to 8 (tagged "private" only).
func TestPlanFromCaps(t *testing.T) {
	f := newFake(t)
	c := f.client(true)
	ctx := context.Background()

	cases := []struct {
		name string
		q    Query
		want []string
	}{
		{"film", Query{Type: "movie", IMDb: "tt50613830", Title: "Christmas with Snoop", Year: 2026}, []string{
			"1 movie {ImdbId:tt50613830}",
			"2 movie Christmas with Snoop 2026", "2 movie tt50613830",
			"3 movie Christmas with Snoop 2026", "3 movie tt50613830",
			"4 movie {ImdbId:tt50613830}",
			"9 movie {ImdbId:tt50613830}",
		}},
		{"Breaking Bad S01", Query{Type: "series", IMDb: "tt0903747", TVDB: 81189, Title: "Breaking Bad", Seasons: []int{1}}, []string{
			"1 tvsearch {TvdbId:81189}{Season:1}",
			"2 tvsearch Breaking Bad s01", "2 tvsearch tt0903747",
			"3 tvsearch Breaking Bad s01", "3 tvsearch tt0903747",
			"5 tvsearch Breaking Bad s01", "5 tvsearch tt0903747",
			"6 tvsearch Breaking Bad s01", "6 tvsearch tt0903747",
			"7 tvsearch {TvdbId:81189}{Season:1}",
			"9 tvsearch {TvdbId:81189}{Season:1}",
		}},
		{"Frieren S02", Query{Type: "series", IMDb: "tt22248376", TVDB: 424536, Title: "Frieren: Beyond Journey's End", Seasons: []int{2}}, []string{
			"1 tvsearch {TvdbId:424536}{Season:2}",
			"2 tvsearch Frieren Beyond Journey's End s02", "2 tvsearch tt22248376",
			"3 tvsearch Frieren Beyond Journey's End s02", "3 tvsearch tt22248376",
			"5 tvsearch Frieren Beyond Journey's End s02", "5 tvsearch tt22248376",
			"6 tvsearch Frieren Beyond Journey's End s02", "6 tvsearch tt22248376",
			"7 tvsearch {TvdbId:424536}{Season:2}",
			"9 tvsearch {TvdbId:424536}{Season:2}",
		}},
		{"WWE NXT 2026-11-17", Query{Type: "series", IMDb: "tt0841212", TVDB: 144541, Title: "WWE NXT",
			Daily: []time.Time{time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)}}, []string{
			"1 tvsearch {TvdbId:144541}{Season:2026}{Episode:11/17}",
			"2 tvsearch WWE NXT 2026 11 17", "3 tvsearch WWE NXT 2026 11 17",
			"5 tvsearch WWE NXT 2026 11 17", "6 tvsearch WWE NXT 2026 11 17",
			"7 tvsearch {TvdbId:144541}{Season:2026}{Episode:11/17}",
			"9 tvsearch {TvdbId:144541}{Season:2026}{Episode:11/17}",
		}},
	}
	for _, tc := range cases {
		f.reset()
		if _, _, err := c.FetchQuery(ctx, tc.q, nil); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		sameLines(t, tc.name, f.sent(), tc.want)
	}

	// Owner decision 4: AnimeTosho (Usenet) loses the tag and gets nothing.
	f2 := newFake(t)
	var list []map[string]any
	json.Unmarshal(f2.indexers, &list)
	for _, ix := range list {
		if ix["id"].(float64) == 9 {
			ix["tags"] = []int{}
		}
	}
	f2.indexers, _ = json.Marshal(list)
	if _, _, err := f2.client(true).FetchQuery(ctx, cases[1].q, nil); err != nil {
		t.Fatal(err)
	}
	for _, line := range f2.sent() {
		if strings.HasPrefix(line, "9 ") {
			t.Errorf("untagged indexer 9 was asked: %s", line)
		}
	}
}

// Usenet indexers get no request while prowlarr.usenet is off.
func TestUsenetOffSendsNothingToUsenet(t *testing.T) {
	f := newFake(t)
	c := f.client(false)
	if _, _, err := c.FetchQuery(context.Background(), Query{Type: "series", IMDb: "tt0903747", TVDB: 81189, Title: "Breaking Bad", Seasons: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	for _, line := range f.sent() {
		if strings.HasPrefix(line, "1 ") || strings.HasPrefix(line, "9 ") {
			t.Errorf("Usenet indexer asked with usenet off: %s", line)
		}
	}
}

// A title without ids is still searched: every tagged indexer with a search for the type
// gets the text query.
func TestSearchWithoutIDsFallsBackToText(t *testing.T) {
	f := newFake(t)
	c := f.client(true)
	ctx := context.Background()
	if _, _, err := c.FetchQuery(ctx, Query{Type: "movie", Title: "Obscure: Film", Year: 2019}, nil); err != nil {
		t.Fatal(err)
	}
	sameLines(t, "film without IMDb id", f.sent(), []string{
		"1 movie Obscure Film 2019", "2 movie Obscure Film 2019", "3 movie Obscure Film 2019",
		"4 movie Obscure Film 2019", "9 movie Obscure Film 2019",
	})
	f.reset()
	if _, _, err := c.FetchQuery(ctx, Query{Type: "series", Title: "Obscure Show", Seasons: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	sameLines(t, "show without TVDB or IMDb id", f.sent(), []string{
		"1 tvsearch Obscure Show s01", "2 tvsearch Obscure Show s01", "3 tvsearch Obscure Show s01",
		"5 tvsearch Obscure Show s01", "6 tvsearch Obscure Show s01", "7 tvsearch Obscure Show s01",
		"9 tvsearch Obscure Show s01",
	})
}

// The tag filter fails closed: no search request, and never -2, when the tag is missing,
// /api/v1/tag fails, or no indexer carries the tag.
func TestTagFilterFailsClosed(t *testing.T) {
	q := Query{Type: "movie", IMDb: "tt1", Title: "X", Year: 2020}
	for name, setup := range map[string]func(f *fakeProwlarr) *Client{
		"missing tag": func(f *fakeProwlarr) *Client {
			f.tags = `[{"id":2,"label":"private"}]`
			return f.client(true)
		},
		"tag call 500": func(f *fakeProwlarr) *Client {
			f.tagCode = 500
			return f.client(true)
		},
		"no tagged indexer": func(f *fakeProwlarr) *Client {
			f.tags = `[{"id":1,"label":"tiramisu"},{"id":2,"label":"private"},{"id":3,"label":"lonely"}]`
			return f.client(true, "lonely")
		},
		"no tag configured": func(f *fakeProwlarr) *Client {
			return f.client(true, []string{}...)
		},
	} {
		f := newFake(t)
		c := setup(f)
		if name == "no tag configured" {
			c.cfg.IndexerTags = []string{}
		}
		_, _, err := c.FetchQuery(context.Background(), q, nil)
		if err == nil {
			t.Errorf("%s: search ran", name)
		}
		if _, err := c.SearchWithOptions(context.Background(), "x", SearchOptions{}); err == nil {
			t.Errorf("%s: free-text search ran", name)
		}
		f.mu.Lock()
		n := len(f.searches)
		for _, raw := range f.rawQueries {
			if strings.Contains(raw, "-2") {
				t.Errorf("%s: -2 sent: %s", name, raw)
			}
		}
		f.mu.Unlock()
		if n != 0 {
			t.Errorf("%s: %d search requests sent", name, n)
		}
	}
}

func nzbgeekResult(guidHex, title string) ProwlarrResult {
	return ProwlarrResult{Guid: "https://nzbgeek.info/geekseek.php?guid=" + guidHex, Title: title,
		Size: 3 << 30, Protocol: "usenet", IndexerID: 1, Indexer: "NZBgeek", DownloadUrl: "/download?apikey=key&link=x"}
}

type sinkRecorder struct {
	mu   sync.Mutex
	seen []UsenetRelease
}

func (s *sinkRecorder) SeenUsenet(r UsenetRelease) {
	s.mu.Lock()
	s.seen = append(s.seen, r)
	s.mu.Unlock()
}

// A Usenet result is never resolved or fetched at search time, keeps a stable id (the one
// the fork filed an NZBGeek release under), says it is Usenet, and never counts unresolved.
func TestUsenetMapping(t *testing.T) {
	f := newFake(t)
	f.answer = func(ix int, _ map[string][]string) (int, []ProwlarrResult) {
		if ix != 1 {
			return 200, nil
		}
		r := nzbgeekResult("d665f62cde919a53dc86cfc5d4803986", "Christmas.with.Snoop.2026.1080p.AMZN.WEB-DL.DDP5.1.H.264-KiTSUNE")
		r.DownloadUrl = f.srv.URL + r.DownloadUrl
		other := ProwlarrResult{Guid: "abc-123", Title: "Christmas.with.Snoop.2026.720p.WEB.h264-JFF", Size: 1 << 30,
			Protocol: "usenet", IndexerID: 1, Indexer: "Other Usenet", DownloadUrl: f.srv.URL + "/download?apikey=key&link=y"}
		return 200, []ProwlarrResult{r, other}
	}
	rec := &sinkRecorder{}
	SetUsenetSink(rec)
	defer SetUsenetSink(nil)
	c := f.client(true)
	// FetchTorrents resolves every hashless torrent: a Usenet result must still not be fetched.
	streams, complete, err := c.FetchTorrentsStatus(context.Background(), "tt50613830", "movie", "Christmas with Snoop", 2026, nil)
	if err != nil || !complete {
		t.Fatalf("complete %v, err %v", complete, err)
	}
	if f.downloads != 0 {
		t.Fatalf("%d downloads at search time", f.downloads)
	}
	if len(streams) != 2 {
		t.Fatalf("got %d streams", len(streams))
	}
	ids := map[string]Stream{}
	for _, s := range streams {
		if !s.IsUsenet() || s.Protocol != "usenet" || s.DownloadURL != "" || s.NZBURL() == "" {
			t.Errorf("stream %+v not marked as Usenet with its link kept apart", s)
		}
		// No seeders: the profiles give a Usenet release their usenet_score instead (P12).
		if !strings.Contains(s.Title, "👤 0") {
			t.Errorf("Usenet stream claims seeders: %q", s.Title)
		}
		ids[s.InfoHash] = s
	}
	// sha1("easynews-set:nzbgeek-d665f62cde919a53dc86cfc5d4803986"), from shasum: the id the
	// fork stored the release under (internal/easynews IndexerItem + Item.ID).
	if _, ok := ids["1a042774b7e6892f29877bf9396ae8e0bbfb8e6b"]; !ok {
		t.Errorf("NZBGeek release lost the fork's id: %v", ids)
	}
	// sha1("usenet:abc-123")
	if _, ok := ids["b1e354cb6423ea75791ba0e995a5c7846f0cd180"]; !ok {
		t.Errorf("other Usenet release id: %v", ids)
	}
	if len(rec.seen) != 2 || rec.seen[0].GUID == "" || rec.seen[0].DownloadURL == "" {
		t.Errorf("sink saw %+v", rec.seen)
	}
	for _, r := range rec.seen {
		if r.ID == "1a042774b7e6892f29877bf9396ae8e0bbfb8e6b" && r.GUID != "d665f62cde919a53dc86cfc5d4803986" {
			t.Errorf("NZBGeek guid not normalised: %q", r.GUID)
		}
	}
}

func TestUsenetIDRules(t *testing.T) {
	for _, tc := range []struct{ guid, indexer, id, norm string }{
		{"https://nzbgeek.info/geekseek.php?guid=d665f62cde919a53dc86cfc5d4803986", "NZBgeek", "1a042774b7e6892f29877bf9396ae8e0bbfb8e6b", "d665f62cde919a53dc86cfc5d4803986"},
		{"https://api.nzbgeek.info/api?t=get&id=d665f62cde919a53dc86cfc5d4803986", "anything", "1a042774b7e6892f29877bf9396ae8e0bbfb8e6b", "d665f62cde919a53dc86cfc5d4803986"},
		{"d665f62cde919a53dc86cfc5d4803986", "NZBgeek", "1a042774b7e6892f29877bf9396ae8e0bbfb8e6b", "d665f62cde919a53dc86cfc5d4803986"},
		{"abc-123", "Other", "b1e354cb6423ea75791ba0e995a5c7846f0cd180", "abc-123"},
	} {
		id, norm := UsenetID(tc.guid, tc.indexer)
		if id != tc.id || norm != tc.norm {
			t.Errorf("UsenetID(%q, %q) = %s, %q; want %s, %q", tc.guid, tc.indexer, id, norm, tc.id, tc.norm)
		}
	}
}

func fullPage(ix, offset, n int) []ProwlarrResult {
	out := make([]ProwlarrResult, n)
	for i := range out {
		out[i] = ProwlarrResult{Guid: fmt.Sprintf("g%d-%d", ix, offset+i), Title: fmt.Sprintf("Show.S01E%02d.1080p", i%20+1),
			Size: 1 << 30, Protocol: "torrent", InfoHash: fmt.Sprintf("%040x", ix*100000+offset+i+1)}
	}
	return out
}

// Paging stops on a short page and at 1,000 results.
func TestPaging(t *testing.T) {
	f := newFake(t)
	total := map[int]int{2: 250, 3: 5000}
	f.answer = func(ix int, q map[string][]string) (int, []ProwlarrResult) {
		offset, _ := strconv.Atoi(q["offset"][0])
		limit, _ := strconv.Atoi(q["limit"][0])
		if limit != 100 {
			t.Errorf("limit %d", limit)
		}
		n := min(limit, max(0, total[ix]-offset))
		return 200, fullPage(ix, offset, n)
	}
	c := f.client(false)
	streams, _, err := c.FetchQuery(context.Background(), Query{Type: "series", Title: "Show", Seasons: []int{1}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pages := map[string]int{}
	f.mu.Lock()
	for _, q := range f.searches {
		pages[q["indexerIds"][0]]++
	}
	f.mu.Unlock()
	if pages["2"] != 3 || pages["3"] != 10 || pages["5"] != 1 {
		t.Errorf("pages per indexer %v; want 3 for 250 results, 10 for 5,000", pages)
	}
	if len(streams) != 1250 {
		t.Errorf("got %d streams; want 250 + 1,000", len(streams))
	}
}

// Parallel Usenet requests each get their own deadline: ten NZBGeek requests of three pages
// each take longer together than one deadline, and all complete.
func TestEachRequestHasItsOwnDeadline(t *testing.T) {
	f := newFake(t)
	old := requestTimeout
	requestTimeout = 400 * time.Millisecond
	defer func() { requestTimeout = old }()
	f.delay = func(ix int) time.Duration {
		if ix == 1 {
			return 150 * time.Millisecond
		}
		return 0
	}
	f.answer = func(ix int, q map[string][]string) (int, []ProwlarrResult) {
		if ix != 1 {
			return 200, nil
		}
		offset, _ := strconv.Atoi(q["offset"][0])
		n := 100
		if offset >= 200 {
			n = 10
		}
		out := fullPage(ix, offset, n)
		for i := range out {
			out[i].Guid = q["query"][0] + out[i].Guid
			out[i].Protocol, out[i].InfoHash, out[i].Indexer = "usenet", "", "Other"
			out[i].DownloadUrl = "/download"
		}
		return 200, out
	}
	seasons := []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	c := f.client(true)
	start := time.Now()
	_, st, err := c.FetchQuery(context.Background(), Query{Type: "series", TVDB: 81189, Title: "Breaking Bad", Seasons: seasons}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took < requestTimeout {
		t.Fatalf("took %v: the pages did not outlast one deadline, the test proves nothing", took)
	}
	if !st.Complete || !st.Strict {
		t.Fatalf("status %+v; want every request to complete", st)
	}
	n := 0
	for _, line := range f.sent() {
		if strings.HasPrefix(line, "1 ") {
			n++
		}
	}
	if n != 30 {
		t.Errorf("NZBGeek got %d page requests; want 10 x 3", n)
	}
}

func TestStrict(t *testing.T) {
	q := Query{Type: "series", IMDb: "tt0903747", TVDB: 81189, Title: "Breaking Bad", Seasons: []int{1}}
	run := func(f *fakeProwlarr, usenet bool) Status {
		t.Helper()
		_, st, err := f.client(usenet).FetchQuery(context.Background(), q, nil)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}

	f := newFake(t)
	if st := run(f, true); !st.Complete || !st.Strict {
		t.Errorf("all answered: %+v", st)
	}

	f = newFake(t)
	f.answer = func(ix int, _ map[string][]string) (int, []ProwlarrResult) {
		if ix == 3 {
			return 400, nil
		}
		return 200, nil
	}
	if st := run(f, true); !st.Complete || st.Strict {
		t.Errorf("one indexer answered 400: %+v; want complete, not strict", st)
	}

	f = newFake(t)
	f.statusBody = fmt.Sprintf(`[{"indexerId":7,"disabledTill":%q}]`, time.Now().Add(time.Hour).Format(time.RFC3339))
	if st := run(f, true); !st.Complete || !st.Strict {
		t.Errorf("indexer 7 in Prowlarr's back-off: %+v; want it left out, complete and strict", st)
	}
	if got := filterLines(f.sent(), "7 "); len(got) != 0 {
		t.Errorf("indexer 7 in back-off was asked: %v", got)
	}

	f = newFake(t)
	f.statusBody = fmt.Sprintf(`[{"indexerId":7,"disabledTill":%q}]`, time.Now().Add(-time.Hour).Format(time.RFC3339))
	if st := run(f, true); !st.Strict {
		t.Errorf("a back-off that ended: %+v; want strict", st)
	}

	f = newFake(t)
	f.statusCode = 500
	if st := run(f, true); !st.Complete || st.Strict {
		t.Errorf("indexer status unknown: %+v; want complete, not strict", st)
	}

	f = newFake(t)
	resetBudget(t, 1) // 1 and 9 are both Usenet: the second request is skipped
	if st := run(f, true); !st.Complete || st.Strict {
		t.Errorf("budget skipped a request: %+v; want complete, not strict", st)
	}
	if used, limit := UsenetQueriesToday(); used != 1 || limit != 1 {
		t.Errorf("budget used %d of %d", used, limit)
	}
}

func TestSearchWithOptionsRepeatsIndexerIDs(t *testing.T) {
	f := newFake(t)
	c := f.client(true)
	if _, err := c.SearchWithOptions(context.Background(), "artist album", SearchOptions{Categories: []int{3000, 3040}, IndexerIDs: []int{2, 3, 8, 1}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SearchWithOptions(context.Background(), "artist album", SearchOptions{}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.searches) != 2 {
		t.Fatalf("%d requests", len(f.searches))
	}
	if got := f.searches[0]["indexerIds"]; !slices.Equal(got, []string{"2", "3"}) {
		t.Errorf("named indexers: %v; want the tagged torrent ones, 2 and 3", got)
	}
	if got := f.searches[0]["categories"]; !slices.Equal(got, []string{"3000", "3040"}) {
		t.Errorf("categories %v", got)
	}
	if got := f.searches[1]["indexerIds"]; !slices.Equal(got, []string{"2", "3", "4", "5", "6", "7"}) {
		t.Errorf("no indexer named: %v; want every tagged torrent indexer", got)
	}
	for _, raw := range f.rawQueries {
		if strings.Contains(raw, "%2C") || strings.Contains(raw, ",") {
			t.Errorf("comma-joined list: %s", raw)
		}
	}
}

// extra_tags adds Sukebei to that search only, with a basic search in its own categories.
func TestExtraTagsReachPrivateIndexerForOneSearch(t *testing.T) {
	f := newFake(t)
	c := f.client(false)
	ctx := context.Background()
	q := Query{Type: "series", IMDb: "tt1", Title: "Yoasobi Gurashi!", Seasons: []int{1}, ExtraTags: []string{"private"}}
	if _, _, err := c.FetchQuery(ctx, q, nil); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, line := range f.sent() {
		if strings.HasPrefix(line, "8 ") {
			got = append(got, line)
		}
	}
	sameLines(t, "Sukebei", got, []string{"8 search Yoasobi Gurashi! cat=6000"})

	f.reset()
	q.ExtraTags = nil
	if _, _, err := c.FetchQuery(ctx, q, nil); err != nil {
		t.Fatal(err)
	}
	for _, line := range f.sent() {
		if strings.HasPrefix(line, "8 ") {
			t.Errorf("Sukebei asked without the override: %s", line)
		}
	}

	f.reset()
	if _, _, err := c.FetchQuery(ctx, Query{Type: "movie", Title: "Film", Year: 2020, ExtraTags: []string{"private"}}, nil); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range f.sent() {
		if line == "8 search Film 2020 cat=6000" {
			found = true
		}
	}
	if !found {
		t.Errorf("film: Sukebei not asked: %q", f.sent())
	}

	if _, _, err := c.FetchQuery(ctx, Query{Type: "movie", Title: "Film", Year: 2020, ExtraTags: []string{"nope"}}, nil); err == nil {
		t.Errorf("an unknown extra tag searched")
	}
}

// FetchNZB follows Prowlarr's redirect and never puts a link in an error or a log.
func TestFetchNZBAndNoSecretsLogged(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)

	f := newFake(t)
	data, err := FetchNZB(context.Background(), f.srv.URL+"/download?apikey=key&link=secret-link")
	if err != nil || !strings.Contains(string(data), "<nzb>") {
		t.Fatalf("data %q, err %v", data, err)
	}
	if f.downloads != 1 {
		t.Errorf("%d downloads", f.downloads)
	}
	_, err = FetchNZB(context.Background(), "http://127.0.0.1:1/download?apikey=key&link=secret-link")
	if err == nil || strings.Contains(err.Error(), "apikey") || strings.Contains(err.Error(), "secret-link") {
		t.Errorf("error %v", err)
	}

	f.answer = func(ix int, _ map[string][]string) (int, []ProwlarrResult) { return 500, nil }
	f.client(true).FetchQuery(context.Background(), Query{Type: "movie", IMDb: "tt1", Title: "X", Year: 2020}, nil)
	if s := logs.String(); strings.Contains(s, "apikey") || strings.Contains(s, "key&") {
		t.Errorf("a key reached the log: %s", s)
	}
}

// The ids a result carries reach the stream: they decide whose release it is (engines
// filmRef.owns, showRef.owns). An absent id is 0.
func TestStreamCarriesTheReleaseIDs(t *testing.T) {
	var r ProwlarrResult
	if err := json.Unmarshal([]byte(`{"title":"Film.2026.1080p","imdbId":1234567,"tmdbId":"99","tvdbId":null,"protocol":"torrent"}`), &r); err != nil {
		t.Fatal(err)
	}
	s := (&Client{}).toStream(r)
	if s.ImdbID != 1234567 || s.TmdbID != 99 || s.TvdbID != 0 {
		t.Errorf("ids %d %d %d", s.ImdbID, s.TmdbID, s.TvdbID)
	}
}

// One request at a time per indexer, the indexers in parallel (Sonarr's season-by-season
// series search): Prowlarr queues one indexer's requests, and 25 seasons sent at once waited
// there past the deadline (Doctor Who, 2026-12-05). An indexer that fails a request is not
// asked again in that search: its other requests count as failed, without a wait each.
func TestRequestsRunInTurnPerIndexer(t *testing.T) {
	f := newFake(t)
	var mu sync.Mutex
	inFlight, most := map[int]int{}, map[int]int{}
	overlap := false
	f.delay = func(ix int) time.Duration {
		mu.Lock()
		inFlight[ix]++
		most[ix] = max(most[ix], inFlight[ix])
		if len(inFlight) > 0 {
			busy := 0
			for _, n := range inFlight {
				if n > 0 {
					busy++
				}
			}
			overlap = overlap || busy > 1
		}
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		inFlight[ix]--
		mu.Unlock()
		return 0
	}
	seasons := []int{1, 2, 3, 4, 5, 6}
	c := f.client(true)
	_, st, err := c.FetchQuery(context.Background(), Query{Type: "series", TVDB: 81189, Title: "Breaking Bad", Seasons: seasons}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Complete || !st.Strict {
		t.Fatalf("status %+v", st)
	}
	for ix, n := range most {
		if n > 1 {
			t.Errorf("indexer %d had %d requests in flight at once", ix, n)
		}
	}
	if len(most) < 2 || !overlap {
		t.Errorf("indexers %v did not run in parallel", most)
	}

	// Indexer 1 fails its first request: it gets no other, and the search is partial.
	f2 := newFake(t)
	f2.answer = func(ix int, q map[string][]string) (int, []ProwlarrResult) {
		if ix == 1 {
			return 500, nil
		}
		return 200, nil
	}
	_, st, err = f2.client(true).FetchQuery(context.Background(), Query{Type: "series", TVDB: 81189, Title: "Breaking Bad", Seasons: seasons}, nil)
	if err != nil {
		t.Fatal(err)
	}
	asked := map[string]bool{} // the client retries a request on its own: count the queries
	for _, line := range f2.sent() {
		if strings.HasPrefix(line, "1 ") {
			asked[line] = true
		}
	}
	if len(asked) != 1 {
		t.Errorf("indexer 1 was asked %v after failing; want its first query only", asked)
	}
	if st.Strict {
		t.Errorf("status %+v: a search with an indexer that failed is strict", st)
	}
}
