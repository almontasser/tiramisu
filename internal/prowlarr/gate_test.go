package prowlarr

import (
	"context"
	"strings"
	"testing"
	"time"
)

// The syncs' Usenet gating (P12 item 1) leaves the Usenet indexers out of the plan itself:
// NoUsenet sends them nothing, UsenetSeasons narrows their seasons, and a daily show's dates
// go to them alone while the torrent indexers keep their season search (owner decision 6).
func TestUsenetGatingShapesThePlan(t *testing.T) {
	f := newFake(t)
	c := f.client(true)
	ctx := context.Background()
	bb := Query{Type: "series", IMDb: "tt0903747", TVDB: 81189, Title: "Breaking Bad", Seasons: []int{1, 2}}

	q := bb
	q.NoUsenet = true
	c.FetchQuery(ctx, q, nil)
	for _, line := range f.sent() {
		if strings.HasPrefix(line, "1 ") || strings.HasPrefix(line, "9 ") {
			t.Errorf("NoUsenet: Usenet asked: %s", line)
		}
	}

	f.reset()
	q = bb
	q.UsenetSeasons = []int{2}
	c.FetchQuery(ctx, q, nil)
	sameLines(t, "Usenet season 2 only", filterLines(f.sent(), "1 ", "9 ", "7 "), []string{
		"1 tvsearch {TvdbId:81189}{Season:2}", "9 tvsearch {TvdbId:81189}{Season:2}",
		"7 tvsearch {TvdbId:81189}{Season:1}", "7 tvsearch {TvdbId:81189}{Season:2}",
	})

	f.reset()
	nxt := Query{Type: "series", IMDb: "tt0841212", TVDB: 144541, Title: "WWE NXT", Seasons: []int{20},
		Daily: []time.Time{time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)}}
	c.FetchQuery(ctx, nxt, nil)
	sameLines(t, "daily show", filterLines(f.sent(), "1 ", "2 ", "7 "), []string{
		"1 tvsearch {TvdbId:144541}{Season:2026}{Episode:11/17}",
		"2 tvsearch WWE NXT s20", "2 tvsearch tt0841212",
		"7 tvsearch {TvdbId:144541}{Season:20}",
	})
}

// Design Q2 rule 2: Usenet answers never make a search complete. Torrent queries that all
// failed leave it partial even when Usenet answered with releases; Usenet failing while the
// torrents answered leaves it complete, but not strict.
func TestUsenetNeverMakesASearchComplete(t *testing.T) {
	ctx := context.Background()
	q := Query{Type: "series", IMDb: "tt0903747", TVDB: 81189, Title: "Breaking Bad", Seasons: []int{1}}

	f := newFake(t)
	f.answer = func(ix int, _ map[string][]string) (int, []ProwlarrResult) {
		if ix == 1 {
			return 200, []ProwlarrResult{nzbgeekResult("d665f62cde919a53dc86cfc5d4803986", "Breaking.Bad.S01E01.1080p.BluRay-GRP")}
		}
		if ix == 9 {
			return 200, nil
		}
		return 400, nil
	}
	streams, st, err := f.client(true).FetchQuery(ctx, q, nil)
	if err != nil || len(streams) != 1 || st.Complete || st.Strict {
		t.Errorf("torrents down, Usenet up: %d streams, %+v, %v; want not complete", len(streams), st, err)
	}

	f = newFake(t)
	f.answer = func(ix int, _ map[string][]string) (int, []ProwlarrResult) {
		if ix == 1 || ix == 9 {
			return 400, nil
		}
		return 200, nil
	}
	_, st, err = f.client(true).FetchQuery(ctx, q, nil)
	if err != nil || !st.Complete || st.Strict {
		t.Errorf("Usenet down, torrents up: %+v, %v; want complete, not strict", st, err)
	}
}

func filterLines(lines []string, prefixes ...string) []string {
	var out []string
	for _, l := range lines {
		for _, p := range prefixes {
			if strings.HasPrefix(l, p) {
				out = append(out, l)
				break
			}
		}
	}
	return out
}
