package prowlarr

import (
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Query is one title search.
type Query struct {
	Type    string // "movie" or "series"
	IMDb    string // tt…
	TVDB    int    // series: TMDB's external TVDB id, 0 unknown
	Title   string
	Year    int   // movie: the release year
	Seasons []int // series
	// Daily lists the air dates of the episodes wanted of a daily show: each is searched as
	// {TvdbId}{Season:YYYY}{Episode:MM/DD}, Sonarr's daily search. With Seasons set too, the
	// dates go to the Usenet indexers alone and the torrent indexers keep their season
	// searches (owner decision 6).
	Daily []time.Time
	// ExtraTags adds the indexers carrying these tags to this search only (a REST or MCP
	// override; the syncs never set it). One with no search params for the type gets a basic
	// text search in its own categories.
	ExtraTags []string
	// NoUsenet leaves the Usenet indexers out of this search: the syncs' gating (usenet.movies,
	// usenet.tv, usenet.anime and what a title lacks). They get no request at all; nothing is
	// filtered afterwards.
	NoUsenet bool
	// UsenetSeasons, when not nil, are the only seasons the Usenet indexers are asked for:
	// those with absent or unhealthy episodes. Torrent indexers still get every season.
	UsenetSeasons []int
}

func (q Query) cacheKey() string {
	days := make([]string, len(q.Daily))
	for i, d := range q.Daily {
		days[i] = d.Format("2006-01-02")
	}
	return fmt.Sprint("prowlarr\x00", q.IMDb, "\x00", q.Type, "\x00", q.Title, "\x00", q.Year, "\x00", q.Seasons,
		"\x00", q.TVDB, "\x00", days, "\x00", strings.Join(q.ExtraTags, ","), "\x00", q.NoUsenet,
		"\x00", q.UsenetSeasons == nil, q.UsenetSeasons)
}

// request is one search request to one indexer.
type request struct {
	indexer int
	usenet  bool
	params  url.Values // type, query, indexerIds, categories
	group   string     // the logical query it belongs to, for Complete
	byID    bool       // a structured id search
	idText  bool       // the IMDb id as free text to a text indexer
}

func (r request) query() string { return r.params.Get("query") }

// cleanTitle is a title as a text query: indexers choke on colons.
func cleanTitle(t string) string { return strings.TrimSpace(strings.ReplaceAll(t, ":", "")) }

func newRequest(ix indexerInfo, typ, query, group string) request {
	p := url.Values{"type": {typ}, "query": {query}, "indexerIds": {strconv.Itoa(ix.ID)}}
	return request{indexer: ix.ID, usenet: ix.Usenet, params: p, group: group}
}

// basicRequest is the text search an indexer reached only through an extra tag gets when it
// lists no search params for the type (Sukebei): type=search in its own categories.
func basicRequest(ix indexerInfo, query string) request {
	r := newRequest(ix, "search", query, "basic")
	for _, c := range ix.Categories {
		r.params.Add("categories", strconv.Itoa(c))
	}
	return r
}

// plan builds the requests of a search, one or more per indexer, from each indexer's own
// search params (Sonarr's and Radarr's order: the best id the indexer takes, else text):
//   - film: {ImdbId} when it lists imdbId, else "<title> <year>"; nothing without movie search.
//   - TV: {TvdbId}{Season:N} when it lists tvdbId and the id is known, else
//     {ImdbId}{Season:N} when it lists imdbId, else "<show> sNN"; nothing without TV search.
//   - daily show: {TvdbId}{Season:YYYY}{Episode:MM/DD} per date, likewise.
//
// A torrent indexer searched by text also gets the IMDb id as free text while that finds
// something (idTextWorth). An indexer only an extra tag let in, with no params for the type,
// gets the bare title as a basic search: batch names carry no sNN.
func plan(q Query, targets []target, idTextWorth func(int) bool) []request {
	var out []request
	for _, ix := range targets {
		if q.Type == "series" {
			out = append(out, planTV(q, ix, idTextWorth)...)
		} else {
			out = append(out, planMovie(q, ix, idTextWorth)...)
		}
	}
	// Stable order: indexer, then query, so tests and logs read the same every run.
	sort.SliceStable(out, func(i, j int) bool { return out[i].indexer < out[j].indexer })
	return out
}

func planMovie(q Query, ix target, idTextWorth func(int) bool) []request {
	title := cleanTitle(q.Title)
	text := title
	if q.Year > 0 && title != "" {
		text = fmt.Sprintf("%s %d", title, q.Year)
	}
	switch {
	case len(ix.Movie) == 0:
		if ix.extra && text != "" {
			return []request{basicRequest(ix.indexerInfo, text)}
		}
		return nil
	case ix.Movie["imdbid"] && q.IMDb != "":
		r := newRequest(ix.indexerInfo, "movie", fmt.Sprintf("{ImdbId:%s}", q.IMDb), "id")
		r.byID = true
		return []request{r}
	}
	var out []request
	if text != "" {
		out = append(out, newRequest(ix.indexerInfo, "movie", text, "text"))
	}
	if !ix.Usenet && q.IMDb != "" && (idTextWorth == nil || idTextWorth(ix.ID) || len(out) == 0) {
		r := newRequest(ix.indexerInfo, "movie", q.IMDb, "id")
		r.idText = true
		out = append(out, r)
	}
	return out
}

func planTV(q Query, ix target, idTextWorth func(int) bool) []request {
	title := cleanTitle(q.Title)
	if len(ix.TV) == 0 {
		if ix.extra && title != "" {
			return []request{basicRequest(ix.indexerInfo, title)}
		}
		return nil
	}
	var id string
	switch {
	case ix.TV["tvdbid"] && q.TVDB > 0:
		id = fmt.Sprintf("{TvdbId:%d}", q.TVDB)
	case ix.TV["imdbid"] && q.IMDb != "":
		id = fmt.Sprintf("{ImdbId:%s}", q.IMDb)
	}
	var out []request
	add := func(query, group string, byID bool) {
		r := newRequest(ix.indexerInfo, "tvsearch", query, group)
		r.byID = byID
		out = append(out, r)
	}
	daily := q.Daily
	if !ix.Usenet && len(q.Seasons) > 0 {
		daily = nil
	}
	for _, d := range daily {
		season, ep := d.Format("2006"), d.Format("01/02")
		if id != "" {
			add(fmt.Sprintf("%s{Season:%s}{Episode:%s}", id, season, ep), "id", true)
		} else if title != "" {
			add(fmt.Sprintf("%s %s", title, d.Format("2006 01 02")), "text:"+d.Format("2006-01-02"), false)
		}
	}
	if len(daily) > 0 {
		return out
	}
	seasons := q.Seasons
	if ix.Usenet && q.UsenetSeasons != nil {
		if seasons = q.UsenetSeasons; len(seasons) == 0 {
			return nil
		}
	}
	if len(seasons) == 0 {
		seasons = []int{0} // the whole show
	}
	for _, s := range seasons {
		switch {
		case id != "" && s > 0:
			add(fmt.Sprintf("%s{Season:%d}", id, s), "id", true)
		case id != "":
			add(id, "id", true)
		case title != "" && s > 0:
			add(fmt.Sprintf("%s s%02d", title, s), fmt.Sprintf("text:%d", s), false)
		case title != "":
			add(title, "text:0", false)
		}
	}
	if id == "" && !ix.Usenet && q.IMDb != "" && (idTextWorth == nil || idTextWorth(ix.ID) || len(out) == 0) {
		r := newRequest(ix.indexerInfo, "tvsearch", q.IMDb, "id")
		r.idText = true
		out = append(out, r)
	}
	return out
}
