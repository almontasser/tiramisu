package engines

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/library"
	"tiramisu/internal/prowlarr"
)

// Every candidate must be the title asked for, in every path that searches for one: the syncs,
// the health job, Find missing, the feed and the Library and MCP searches, torrents and Usenet
// alike, whether an id query or a text query found it. Anime indexers (nekoBT, Anime Tosho,
// Nyaa) answer an id or season query they ignore with their newest uploads, so "an id search
// returned it" says nothing: the health job's first dry run (2026-12-04) planned Black Clover
// and Full Metal Panic packs for Mind Field, and a Legend of the Galactic Heroes pack for the
// film Cam.
//
//   - Films follow Radarr 33b361f3b2, src/NzbDrone.Core/Parser/ParsingService.cs (FindMovie and
//     TryGetMovieBySearchCriteria): the release's imdbId, then its tmdbId, then its title and
//     year (library.MovieTitleEnd). Radarr maps a release by its id before its title.
//   - Shows follow Sonarr 03f822c782, src/NzbDrone.Core/Parser/ParsingService.cs (FindSeries):
//     the release's tvdbId, else its imdbId (Sonarr reads it only when the release has no
//     tvdbId), else its title, cleaned as CleanSeriesTitle cleans it (Parser.cs), equal to one
//     of the show's titles. Sonarr has no tmdbId; one is read here after the IMDb id.
//
// An id the release carries and the title has decides: equal accepts, different refuses
// (Radarr and Sonarr then map the release to the other title, which is not the one asked
// for). Without one, the name decides.

// imdbNumber is an IMDb id's number ("tt0123456" -> 123456), 0 for none.
func imdbNumber(id string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(id)), "tt"))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// filmRef is the film a search is for: its ids and every title it goes by.
type filmRef struct {
	imdb   int
	tmdb   int
	year   int
	titles []string
	orig   string // TMDB's original language, "" when unknown
	// lookupFailed: TMDB did not answer, so titles holds the searched title alone. wrongYear: a
	// release was refused only for its year (Radarr's SecondaryYear, not ported, may take it).
	// Either way a refusal may be a release of the film: the search cannot condemn it.
	lookupFailed bool
	wrongYear    atomic.Bool
}

// owns reports whether a release is the film's, and by what: "imdb", "tmdb" or "title".
func (f *filmRef) owns(s prowlarr.Stream) (bool, string) {
	switch {
	case s.ImdbID > 0 && f.imdb > 0:
		return s.ImdbID == f.imdb, "imdb"
	case s.TmdbID > 0 && f.tmdb > 0:
		return s.TmdbID == f.tmdb, "tmdb"
	}
	end, wrongYear := library.MovieTitleMatch(firstLine(s.Title), f.titles, f.year)
	if wrongYear {
		f.wrongYear.Store(true)
	}
	return end >= 0, "title"
}

// inconclusive reports a search whose name refusals may have refused the film's own releases.
func (f *filmRef) inconclusive() bool { return f.lookupFailed || f.wrongYear.Load() }

// origLanguage is the film's original language, "" for no film or when unknown.
func (f *filmRef) origLanguage() string {
	if f == nil {
		return ""
	}
	return f.orig
}

// tail is the part of a release name after the film's title and year (library.FilmTail).
func (f *filmRef) tail(name string) string {
	if f == nil {
		return library.FilmTail(name, nil, 0)
	}
	return library.FilmTail(name, f.titles, f.year)
}

// filmTitleCache keeps what TMDB said of a film for the process: its TMDB id and titles, by IMDb
// id. A failed lookup is not kept.
var filmTitleCache sync.Map // imdb id -> filmTitles

type filmTitles struct {
	tmdb   int
	titles []string
	orig   string
}

// filmRef builds the film a search is for. Its titles are TMDB's (MovieTitles) with the title
// searched first; without TMDB, the title searched alone. tmdbID, for a search with no IMDb id,
// gives the film's original language only.
func (e *MovieGoEngine) filmRef(ctx context.Context, imdbID, title string, year, tmdbID int) *filmRef {
	ref := &filmRef{imdb: imdbNumber(imdbID), year: year, titles: []string{title}}
	if v, ok := filmTitleCache.Load(imdbID); ok {
		ft := v.(filmTitles)
		ref.tmdb, ref.titles, ref.orig = ft.tmdb, append(ref.titles, ft.titles...), ft.orig
		return ref
	}
	if e.tmdb != nil && imdbID == "" && tmdbID > 0 {
		d, err := e.tmdb.MovieDetails(ctx, tmdbID)
		if err == nil && d.OriginalLanguage == "" {
			err = errors.New("no original language") // MovieDetails reads any answer, a 404 too
		}
		if err != nil {
			// The original language is unknown: no dub may be filed on this search.
			ref.lookupFailed = true
			e.logger.Printf("[TitleMatch] %s: TMDB did not answer (%v): its original language is unknown", title, err)
			return ref
		}
		ref.orig = d.OriginalLanguage
		return ref
	}
	if e.tmdb == nil || imdbID == "" {
		return ref
	}
	// The /find answer FindMovie reads, with the original language.
	found, _, err := e.tmdb.FindByIMDB(ctx, imdbID)
	if err == nil && len(found) == 0 {
		err = tmdb.ErrNotFound
	}
	if err != nil {
		if !errors.Is(err, tmdb.ErrNotFound) {
			ref.lookupFailed = true
			e.logger.Printf("[TitleMatch] %s: TMDB did not answer (%v): matched by its title alone", title, err)
		}
		return ref
	}
	id := found[0].ID
	ref.orig = found[0].Language
	titles, err := e.tmdb.MovieTitles(ctx, id)
	if err != nil {
		e.logger.Printf("[TitleMatch] %s: TMDB titles unavailable (%v): matched by its title alone", title, err)
		ref.tmdb, ref.lookupFailed = id, true
		return ref
	}
	filmTitleCache.Store(imdbID, filmTitles{tmdb: id, titles: titles, orig: ref.orig})
	ref.tmdb, ref.titles = id, append(ref.titles, titles...)
	return ref
}

// showRef is the show a search is for: its ids, every title it goes by (showKnownTitles) and
// the year it first aired (TMDB's first_air_date, 0 when unknown).
type showRef struct {
	tvdb   int
	imdb   int
	tmdb   int
	year   int
	titles []string
	// wrongYear, when set, records a release refused only for its year (showTitleEnd): it may
	// be the show's own when TMDB's first-air year differs from the release's (Sonarr reads
	// TVDB's), so the search cannot condemn a season. Nil where nothing is condemned (the feed).
	wrongYear *atomic.Bool
	// namesakes, when the show has any on TMDB, checks further what owns accepts
	// (release_namesakes.go). Nil without TMDB.
	namesakes *showNamesakes
}

// showRef builds the show a search is for, its namesakes included.
func (e *TVGoEngine) showRef(ctx context.Context, tvdbID int, imdbID string, tmdbID int, details *tmdb.TVDetail) showRef {
	return showRef{tvdb: tvdbID, imdb: imdbNumber(imdbID), tmdb: tmdbID, year: showYear(details),
		titles: e.showKnownTitles(ctx, tmdbID, details), wrongYear: new(atomic.Bool),
		namesakes: e.showNamesakes(ctx, tmdbID, details)}
}

// showYear is a show's first-air year, 0 when TMDB lists no date.
func showYear(details *tmdb.TVDetail) int {
	if details == nil || len(details.FirstAirDate) < 4 {
		return 0
	}
	y, _ := strconv.Atoi(details.FirstAirDate[:4])
	return y
}

// owns reports whether a release is the show's, and by what: "tvdb", "imdb", "tmdb" or "title";
// "namesake" when it was refused as another show's of the same name (showNamesakes.accepts).
// A season pack is checked the same way before any of its files is numbered.
func (r showRef) owns(s prowlarr.Stream) (bool, string) {
	ok, by := r.ownsByIDOrName(s)
	if ok && !r.namesakes.accepts(firstLine(s.Title), r.year) {
		return false, "namesake"
	}
	return ok, by
}

func (r showRef) ownsByIDOrName(s prowlarr.Stream) (bool, string) {
	switch {
	case s.TvdbID > 0 && r.tvdb > 0:
		return s.TvdbID == r.tvdb, "tvdb"
	case s.TvdbID <= 0 && s.ImdbID > 0 && r.imdb > 0:
		return s.ImdbID == r.imdb, "imdb"
	case s.TvdbID <= 0 && s.TmdbID > 0 && r.tmdb > 0:
		return s.TmdbID == r.tmdb, "tmdb"
	}
	end, wrongYear := showTitleEnd(firstLine(s.Title), r.titles, r.year)
	if wrongYear && r.wrongYear != nil {
		r.wrongYear.Store(true)
	}
	return end >= 0, "title"
}

// keepShowReleases drops the releases that are not the show's (showRef.owns) and logs how many
// went, with one example. The namesake rule's refusals are logged once per search instead
// (showNamesakes.report).
func (e *TVGoEngine) keepShowReleases(streams []prowlarr.Stream, ref showRef, showName string) []prowlarr.Stream {
	out := streams[:0:0]
	refused, example := 0, ""
	for _, s := range streams {
		if ok, by := ref.owns(s); !ok {
			if by == "namesake" {
				continue
			}
			if refused == 0 {
				example = firstLine(s.Title)
			}
			refused++
			continue
		}
		out = append(out, s)
	}
	if refused > 0 {
		e.logger.Printf("    [ShowMatch] %s: %d release(s) of another title refused, such as %q", showName, refused, example[:min(90, len(example))])
	}
	return out
}

// reShowTitleStop marks where a show's name may end in a release name besides the episode
// markers (reShowMarker) and an air date: an episode past E999 ("S23E1157"), a season word with
// its number ("Season 1", "Seasons S1"), "Complete", an anime episode number (" - 01") or a
// resolution. Each is tried,
// since a title may hold one of these words ("The Four Seasons"): the name is the show's when
// the part before any of them is one of its titles.
var reShowTitleStop = regexp.MustCompile(`(?i)[\s._\-(\[]+(?:s\d{1,2}e\d{1,4}|seasons?[\s._-]*s?\d|(?:the[\s._-]+)?complete\b|(?:480|576|720|1080|2160)[pi]\b)|[\s._]+-[\s._]*\d{1,4}\b`)

// showNameCuts lists where a show's name may end in a release name, after its leading [group]
// tags (start): every stop, and the end of the name.
func showNameCuts(name string) (start int, cuts []int) {
	start = library.LeadingGroupEnd(name)
	rest := name[start:]
	seen := map[int]bool{}
	add := func(i int) {
		if i > 0 && !seen[i] {
			seen[i] = true
			cuts = append(cuts, start+i)
		}
	}
	if m := reTVAirDate.FindStringSubmatchIndex(rest); m != nil {
		add(m[2]) // a daily show's name ends where its air date starts
	}
	for _, m := range reShowMarker.FindAllStringIndex(rest, -1) {
		add(m[0])
	}
	for _, m := range reShowTitleStop.FindAllStringIndex(rest, -1) {
		add(m[0])
	}
	return start, cuts
}

// cleanShowTitle is Sonarr's CleanSeriesTitle (03f822c782, Parser.cs: NormalizeRegex drops "a",
// "an", "the", "and", "or" and "of" inside a title, then every non-word character; diacritics
// removed): the show's name as words, then joined. years drops the years ("Shetland (2013)").
func cleanShowTitle(s string, years bool) string {
	if years {
		s = reShowYear.ReplaceAllString(s, " ")
	}
	ws := strings.Fields(normalizeShowTitle(strings.ReplaceAll(s, "%", " percent")))
	var b strings.Builder
	for i, w := range ws {
		switch w {
		case "a", "à", "an", "the", "and", "or", "of":
			if i > 0 && i < len(ws)-1 {
				continue
			}
		}
		b.WriteString(w)
	}
	return b.String()
}

// showTitleEnd returns where one of the show's titles ends in a release name, or -1 when the
// name is not the show's: the part before a season, episode, date or quality marker, cleaned,
// equals a known title. A title extended with more words ("All American Homecoming") or a word
// inside another ("Hanazakari" for "NAZA") is no match.
//
// Years follow Sonarr 03f822c782, ParsingService.cs FindSeries (line 517; 591-606): the series
// title as parsed, year included, is looked up first (FindAllByTitle(SeriesTitle)), so a title
// that holds a year matches it ("1923", "Space: 1999", "Shetland (2013)"); then, when the name
// carries a year (Parser.cs:554 YearInTitleRegex, Parser.cs:987-1002 GetSeriesTitleInfo), the
// title without it and that year: FindAllByTitle(TitleWithoutYear, Year), whose query is
// "(CleanOriginalTitle == cleanTitle || CleanTitle == cleanTitle) && s.Year == year"
// (SeriesRepository.cs:53). A name of the show's title with another year is another show's
// ("Dark Matter (2015)" for Dark Matter, 2024): refused, and wrongYear says so. Sonarr's Year is
// TVDB's, year here TMDB's first-air year; 0 (unknown) leaves years aside, as before. Only a year
// before the marker counts: "Chicago.P.D.S08E12.2020" ends its name at S08E12. Unlike Sonarr,
// which takes the first four digits after the title, every 19xx or 20xx year of the name is
// tried, as films try every year (library.MovieTitleMatch): "Space.1999.1975" is Space: 1999.
func showTitleEnd(name string, known []string, year int) (end int, wrongYear bool) {
	kept, aside := map[string]bool{}, map[string]bool{}
	for _, k := range known {
		if c := cleanShowTitle(k, false); c != "" {
			kept[c], aside[c] = true, true
		}
		if c := cleanShowTitle(k, true); c != "" {
			aside[c] = true
		}
	}
	y := strconv.Itoa(year)
	start, cuts := showNameCuts(name)
	for _, cut := range append(cuts, len(name)) {
		prefix := name[start:cut]
		if kept[cleanShowTitle(prefix, false)] {
			return cut, false // the name, its years included, is a title
		}
		if c := cleanShowTitle(prefix, true); c == "" || !aside[c] {
			continue
		}
		years := reShowYear.FindAllString(prefix, -1)
		if len(years) == 0 || year <= 0 || slices.Contains(years, y) {
			return cut, false
		}
		wrongYear = true
	}
	return -1, wrongYear
}

// showTail is the part of a release name after its show name: from the first season, episode,
// date or quality marker, else all of it after the leading [group] tags. CAM and language tags
// are read there.
func showTail(name string) string {
	start, cuts := showNameCuts(name)
	if len(cuts) == 0 {
		return name[start:] // no marker: the name's end is unknown, so all of it is read
	}
	return name[slices.Min(cuts):]
}

// releaseText is a release's text with its first line, the name, cut to tail: what the quality
// and language gates read. The other lines (seeders, size) and the indexer's Name line stay.
func releaseText(s prowlarr.Stream, tail func(string) string) string {
	name, rest, _ := strings.Cut(s.Title, "\n")
	return tail(strings.TrimSpace(name)) + "\n" + rest + " " + s.Name
}
