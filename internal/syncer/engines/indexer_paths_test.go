package engines

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/easynews"
	"tiramisu/internal/newznab"
	"tiramisu/internal/usenet"
)

// fakeIndexer answers each query with the titles answer gives it and records the queries.
type fakeIndexer struct {
	mu      sync.Mutex
	queries []string
	answer  func(q map[string]string) (titles []string, status int)
}

func (f *fakeIndexer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := map[string]string{}
	for k := range r.URL.Query() {
		if k != "apikey" {
			q[k] = r.URL.Query().Get(k)
		}
	}
	f.mu.Lock()
	f.queries = append(f.queries, fmt.Sprintf("%s tvdbid=%s q=%s season=%s ep=%s cat=%s", q["t"], q["tvdbid"], q["q"], q["season"], q["ep"], q["cat"]))
	f.mu.Unlock()
	titles, status := f.answer(q)
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, `<rss xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel><newznab:response offset="0" total="%d"/>`, len(titles))
	for i, t := range titles {
		fmt.Fprintf(&b, `<item><title>%s</title><newznab:attr name="guid" value="%s%d"/><newznab:attr name="size" value="2000000000"/></item>`, t, q["t"], i)
	}
	b.WriteString(`</channel></rss>`)
	fmt.Fprint(w, b.String())
}

// withIndexer makes a fresh indexer client (no request waits for its turn on a new client)
// the active service's, and puts the old service back after.
func withIndexer(t *testing.T, f *fakeIndexer) {
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	sv, err := easynews.Start(t.TempDir(), nil, newznab.New(srv.URL, "KEY", srv.Client()), usenet.Servers{&usenet.Server{Addr: "unused:563"}})
	if err != nil {
		t.Fatal(err)
	}
	old := easynews.Active
	easynews.Active = sv
	t.Cleanup(func() { easynews.Active = old })
}

func TestIndexerSeasonAsksByNameOnlyWhenTheIDFindsNothing(t *testing.T) {
	e := &TVGoEngine{logger: log.New(io.Discard, "", 0)}
	f := &fakeIndexer{answer: func(q map[string]string) ([]string, int) {
		if q["tvdbid"] == "269641" {
			return []string{"Chicago.P.D.S05E06.1080p.WEB.x264-GRP", "Chicago.PD.S05.1080p.WEB.x264-PACK"}, 0
		}
		return []string{"Chicago.Fire.S05E06.1080p.WEB.x264-GRP", "Chicago.PD.S05E07.1080p.WEB.x264-GRP"}, 0
	}}
	withIndexer(t, f)
	known := []string{"Chicago P.D.", "Chicago PD"}
	ctx := context.Background()

	streams, err := e.indexerSeason(ctx, 269641, "Chicago P.D.", known, 5, 0)
	if err != nil || len(streams) != 1 || firstLine(streams[0].Title) != "Chicago.P.D.S05E06.1080p.WEB.x264-GRP" || streams[0].Name != "NZBGeek" {
		t.Fatalf("by id: %v, %+v", err, streams) // the pack is left out
	}
	if len(f.queries) != 1 || !strings.HasPrefix(f.queries[0], "tvsearch tvdbid=269641 q= season=5 ep= cat=5000,") {
		t.Fatalf("by id asked %q", f.queries)
	}

	streams, err = e.indexerSeason(ctx, 0, "Chicago P.D.", known, 5, 7)
	if err != nil || len(streams) != 1 || firstLine(streams[0].Title) != "Chicago.PD.S05E07.1080p.WEB.x264-GRP" {
		t.Fatalf("by name: %v, %+v", err, streams) // Chicago Fire is not the show
	}
	if last := f.queries[len(f.queries)-1]; !strings.HasPrefix(last, "tvsearch tvdbid= q=chicago p d season=5 ep=7") {
		t.Fatalf("by name asked %q", last)
	}
}

func TestARestingIndexerIsNotAskedForTheOtherSeasons(t *testing.T) {
	e := &TVGoEngine{logger: log.New(io.Discard, "", 0), registry: map[string]TVEpisodeEntry{}, deadEpisodeKeys: map[string]bool{}}
	e.tvdbIDs.Store(1, 269641)
	f := &fakeIndexer{answer: func(map[string]string) ([]string, int) { return nil, http.StatusBadGateway }}
	withIndexer(t, f)
	details := &tmdb.TVDetail{FirstAirDate: "2014-01-08", Seasons: []tmdb.Season{
		{SeasonNumber: 1, EpisodeCount: 2, AirDate: "2014-01-08"},
		{SeasonNumber: 2, EpisodeCount: 2, AirDate: "2015-01-08"},
	}}
	if got := e.indexerFocus(context.Background(), 1, "Show", nil, details, []int{1, 2}, map[int]bool{}); len(got) != 0 {
		t.Fatalf("streams %v", got)
	}
	if len(f.queries) != 1 {
		t.Fatalf("asked %d times, want once: the failure rests it for the next season", len(f.queries))
	}

	out := &SearchResult{Seasons: map[int]SeasonStatus{1: {Complete: true}, 2: {Complete: true}}, Complete: true}
	e.easynewsEpisodes(context.Background(), 1, "Show", []string{"Show"}, out)
	if out.Complete || out.Seasons[1].Complete || out.Seasons[2].Complete {
		t.Fatalf("a resting indexer left the search complete: %+v", out)
	}
	if len(f.queries) != 1 {
		t.Fatalf("asked %d times while resting", len(f.queries))
	}
}
