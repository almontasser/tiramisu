package engines

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"time"

	"tiramisu/internal/catalog/tmdb"
)

// otherShowLookups bounds the search results whose translated names are fetched.
const otherShowLookups = 3

// showNames are the normalized names one TMDB show goes by.
type showNames []string

func (n showNames) has(name string) bool {
	return slices.ContainsFunc(n, func(s string) bool { return squashSpaces(s) == squashSpaces(name) })
}

func normalizedNames(titles ...string) showNames {
	var out showNames
	for _, t := range titles {
		if n := normalizeShowTitle(t); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// reReleaseCut finds where a release title stops naming the show when it carries no
// SxxEyy marker, or carries it only after a spelled-out season.
var reReleaseCut = regexp.MustCompile(`(?i)\b(seasons?[\s._-]*\d|complete\b|\d{3,4}p\b)`)

// releaseNameEnd is where the show's name ends in a release title's first line, or -1
// when nothing in the title says.
func releaseNameEnd(title string) int {
	title = firstLine(title)
	cut := -1
	for _, re := range []*regexp.Regexp{reShowMarker, reReleaseCut} {
		if m := re.FindStringIndex(title); m != nil && (cut < 0 || m[0] < cut) {
			cut = m[0]
		}
	}
	return cut
}

// releaseShowName returns the show a release title names, or "" when nothing in the
// title says where the name ends.
func releaseShowName(title string) string {
	cut := releaseNameEnd(title)
	if cut < 0 {
		return ""
	}
	// Bilingual titles separate the names with a slash: the last one is the original.
	return showPrefixFromFilename(strings.TrimRight(firstLine(title)[:cut], " /._-([") + " S01")
}

// airedLimit is the last air date taken as out: tomorrow, since a release can be up
// where the date has already turned.
func airedLimit() string { return time.Now().UTC().AddDate(0, 0, 1).Format("2006-01-02") }

// airedEpisodes returns the last episode of next's season that is out. TMDB keeps
// calling today's episode the next one, and names only the first of several.
func (e *TVGoEngine) airedEpisodes(ctx context.Context, tmdbID int, next *tmdb.NextEpisode) int {
	limit := airedLimit()
	// seasonNumbering reads a season's episodes once a run, and logs a TMDB failure.
	if n := e.seasonNumbering(ctx, tmdbID, next.SeasonNumber); n != nil && len(n.aired) > 0 {
		aired := 0
		for _, ep := range n.aired {
			if ep.AirDate != "" && ep.AirDate <= limit {
				aired = max(aired, ep.EpisodeNumber)
			}
		}
		return aired
	}
	if next.AirDate != "" && next.AirDate <= limit {
		return next.EpisodeNumber
	}
	return next.EpisodeNumber - 1
}

// beyondAired reports an episode past those of its season that are out. A season TMDB
// does not list has no limit. Past the count, TMDB's own numbers decide: an absolutely
// numbered season (ONE PIECE S22 runs 1089 on) holds none within it.
func (e *TVGoEngine) beyondAired(ctx context.Context, season, episode int) bool {
	last, ok := e.airedEps[season]
	if !ok || episode <= last {
		return false
	}
	n, done := e.showNumbers[season]
	if !done || n == nil {
		n = e.seasonNumbering(ctx, e.airedShow, season)
	}
	return n == nil || !n.absolute || !n.acceptsAired(episode, last, time.Now())
}

// namesAnotherShow reports a name that extends a known title and is exactly another
// show's: "Harry Potter Wizards of Baking" is not Harry Potter. A name TMDB does not
// know ("Lucky Extended") proves nothing.
func (e *TVGoEngine) namesAnotherShow(ctx context.Context, name string, known showNames) (bool, error) {
	extends := slices.ContainsFunc(known, func(k string) bool { return strings.HasPrefix(name, k+" ") })
	if !extends || known.has(name) || e.tmdb == nil {
		return false, nil
	}
	shows, cached := e.otherShows[name]
	if !cached {
		var err error
		if shows, err = e.lookupShows(ctx, name); err != nil {
			e.logger.Printf("    [ShowMatch] lookup of %q failed: %v", name, err)
			return false, err
		}
		if e.otherShows == nil {
			e.otherShows = map[string][]showNames{}
		}
		e.otherShows[name] = shows
	}
	return slices.ContainsFunc(shows, func(s showNames) bool {
		// A result sharing a known title is, or may be, the show itself.
		return s.has(name) && !slices.ContainsFunc(known, s.has)
	}), nil
}

func (e *TVGoEngine) lookupShows(ctx context.Context, name string) ([]showNames, error) {
	results, err := e.tmdb.SearchTV(ctx, name, "")
	if err != nil {
		return nil, err
	}
	var shows []showNames
	for i, r := range results {
		names := normalizedNames(r.Name, r.OriginalName)
		if !names.has(name) {
			if i >= otherShowLookups {
				continue
			}
			translated, err := e.tmdb.TVTranslatedNames(ctx, r.ID)
			if err != nil {
				return nil, err
			}
			names = append(names, normalizedNames(translated...)...)
		}
		shows = append(shows, names)
	}
	return shows, nil
}

// otherShowFilter drops, within one search, the releases whose title names another show.
type otherShowFilter struct {
	e        *TVGoEngine
	showName string
	names    map[string]bool // the other shows met so far
	failed   bool            // TMDB stopped answering: keep the rest without asking again
}

func (f *otherShowFilter) drop(ctx context.Context, tmdbID int, details *tmdb.TVDetail, streams []TVStream) []TVStream {
	if f.e.tmdb == nil || len(streams) == 0 {
		return streams
	}
	known := normalizedNames(f.e.showKnownTitles(ctx, tmdbID, details)...)
	return slices.DeleteFunc(streams, func(s TVStream) bool {
		name := releaseShowName(s.Title)
		if f.names[name] {
			return true
		}
		if f.failed {
			return false
		}
		another, err := f.e.namesAnotherShow(ctx, name, known)
		f.failed = err != nil
		if another {
			f.names[name] = true
			f.e.logger.Printf("    [ShowMatch] %s: %q is another show — skipped", f.showName, name)
		}
		return another
	})
}

// filesNameAnotherShow reports files that match the known titles only by extending them
// into another show's name. One file that is the show's own settles it.
func (e *TVGoEngine) filesNameAnotherShow(ctx context.Context, files, knownTitles []string) bool {
	known := normalizedNames(knownTitles...)
	other := false
	for _, f := range files {
		name := showPrefixFromFilename(f)
		if !slices.ContainsFunc(known, func(k string) bool { return titlesMatch(name, k) }) {
			continue
		}
		if another, err := e.namesAnotherShow(ctx, name, known); !another || err != nil {
			return false
		}
		other = true
	}
	return other
}
