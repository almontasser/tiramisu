package engines

import (
	"context"
	"errors"
	"strconv"
	"time"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/easynews"
	"tiramisu/internal/library"
	"tiramisu/internal/newznab"
	"tiramisu/internal/prowlarr"
)

// The indexer (NZBGeek) is searched the way Sonarr and Radarr search a Newznab indexer
// (github.com/Sonarr/Sonarr at 03f822c7, src/NzbDrone.Core): by the title's id first, by its
// name only when the id found nothing (Indexers/HttpIndexerBase.cs#L201-L204). Its releases
// are read from the NNTP servers like Easynews' sets, so they take the same place: beside
// Easynews in the searches people start, and in focus runs for the missing episodes only.

// indexerMovies adds the indexer's releases of a film to out: by IMDb id (NZBGeek's movie
// search takes no TMDB id), else by "title year" as Radarr's second tier does. A failed search
// makes the result incomplete, as a failed Easynews search does.
func (e *MovieGoEngine) indexerMovies(ctx context.Context, imdb, title string, year int, out *SearchResult) {
	if !easynews.Active.CanSearchIndexer() || (imdb == "" && title == "") {
		return
	}
	streams, err := e.indexerMovieStreams(ctx, imdb, title, year)
	if err != nil {
		e.logger.Printf("[Search] NZBGeek search failed for %s %q: %v", imdb, title, err)
		out.Complete = false
		return
	}
	if out.RawBy == nil {
		out.RawBy = map[string]int{}
	}
	out.RawBy["nzbgeek"] = len(streams)
	out.Raw += len(streams)
	out.HadRaw = out.HadRaw || len(streams) > 0
	for _, m := range e.filterMovieStreams(streams) {
		out.Candidates = append(out.Candidates, Candidate{
			Hash: m.Hash, Name: firstLine(m.Title), ReleaseTitle: m.Title, Source: easynewsSource(m.Hash),
			SizeGB: m.SizeGB, Seeders: m.Seeders, Is4K: m.Is4K, Score: m.QualityScore, QualityScore: m.QualityScore,
		})
	}
}

// indexerMovieStreams returns the indexer's releases of a film as streams: by IMDb id, then by
// "title year" when the id found nothing. The id's releases are the film's whatever their names
// say (a translated title); a name search's must name it.
func (e *MovieGoEngine) indexerMovieStreams(ctx context.Context, imdb, title string, year int) ([]prowlarr.Stream, error) {
	var items []easynews.Item
	var err error
	if imdb != "" {
		items, _, err = easynews.Active.SearchIndexer(ctx, newznab.Query{Type: "movie", Cats: newznab.MovieCategories, IMDb: imdb})
	}
	byName := err == nil && len(items) == 0 && title != ""
	if byName {
		q := title
		if year > 0 {
			q += " " + strconv.Itoa(year)
		}
		items, _, err = easynews.Active.SearchIndexer(ctx, newznab.Query{Type: "search", Cats: newznab.MovieCategories, Q: q})
	}
	if err != nil {
		return nil, err
	}
	var streams []prowlarr.Stream
	for _, it := range items {
		if byName && !library.NamesMovie(it.Filename+it.Ext, title, year) {
			continue
		}
		streams = append(streams, easynewsStream(it, e.weights.SeederCap))
	}
	return streams, nil
}

// tvdbID is the show's TVDB id, which the indexer's TV search takes; 0 when TMDB has none.
// It is asked once per show and engine.
func (e *TVGoEngine) tvdbID(ctx context.Context, tmdbID int) int {
	if v, ok := e.tvdbIDs.Load(tmdbID); ok {
		return v.(int)
	}
	id, err := e.tmdb.TVDBID(ctx, tmdbID)
	if err != nil {
		e.logger.Printf("    TVDB id of TMDB %d: %v", tmdbID, err)
		return 0 // asked again next time
	}
	e.tvdbIDs.Store(tmdbID, id)
	return id
}

// indexerSeason returns the indexer's single-episode releases of one season, or of one
// episode when episode is set, as streams the TV classifier takes. It searches by TVDB id, then
// by the show's name when the id found nothing or there is none; those must name the show.
// A season pack is left out: it is several files, which a release read in place cannot be.
func (e *TVGoEngine) indexerSeason(ctx context.Context, tvdb int, name string, known []string, season, episode int) ([]prowlarr.Stream, error) {
	var items []easynews.Item
	var err error
	if tvdb > 0 {
		items, _, err = easynews.Active.SearchIndexer(ctx, newznab.Query{Type: "tvsearch", Cats: newznab.TVCategories, TVDB: tvdb, Season: season, Episode: episode})
		if err != nil {
			return nil, err
		}
	}
	byName := len(items) == 0
	if byName {
		items, _, err = easynews.Active.SearchIndexer(ctx, newznab.Query{Type: "tvsearch", Cats: newznab.TVCategories, Q: normalizeShowTitle(name), Season: season, Episode: episode})
		if err != nil {
			return nil, err
		}
	}
	var streams []prowlarr.Stream
	for _, it := range items {
		if _, first, _ := library.ParseEpisodeRange(it.Filename); first == 0 {
			continue
		}
		if byName && !namesShowExactly(it.Filename+it.Ext, known) {
			continue
		}
		streams = append(streams, easynewsStream(it, easynewsSeederTier))
	}
	return streams, nil
}

// indexerFocus adds the indexer's releases for the missing episodes of the seasons a focus run
// searches, as Sonarr's missing search does (IndexerSearch/EpisodeSearchService.cs#L70-L88):
// a season with more than one missing episode is searched whole, one with a single missing
// episode for that episode. A failed search only logs, as Easynews' does; a resting indexer
// is not asked for the other seasons.
func (e *TVGoEngine) indexerFocus(ctx context.Context, tmdbID int, showName string, known []string, details *tmdb.TVDetail, seasons []int, rawSeen map[int]bool) []prowlarr.Stream {
	if !easynews.Active.CanSearchIndexer() {
		return nil
	}
	tvdb := e.tvdbID(ctx, tmdbID)
	var all []prowlarr.Stream
	for _, season := range seasons {
		wanted := e.airedMissing(showName, details, season)
		if len(wanted) == 0 {
			continue
		}
		episode := 0
		if len(wanted) == 1 {
			episode = wanted[0]
		}
		streams, err := e.indexerSeason(ctx, tvdb, showName, known, season, episode)
		if errors.Is(err, newznab.ErrDisabled) {
			e.logger.Printf("    NZBGeek not searched: %v", err)
			break
		}
		if err != nil {
			e.logger.Printf("    NZBGeek search failed for S%02d: %v", season, err)
			continue
		}
		if len(streams) > 0 {
			rawSeen[season] = true
		}
		missing := e.missingEpisodePosts(streams, showName, details.FirstAirDate)
		e.logger.Printf("    NZBGeek: %d releases of S%02d (%d missing episodes), %d for missing episodes", len(streams), season, len(wanted), len(missing))
		all = append(all, missing...)
	}
	return all
}

// airedMissing lists the season's aired episodes the registry lacks or holds as dead: what
// Sonarr's missing search asks for (EpisodeSearchService.cs#L121-L174).
func (e *TVGoEngine) airedMissing(showName string, details *tmdb.TVDetail, season int) []int {
	count := 0
	for _, sd := range details.Seasons {
		if sd.SeasonNumber == season {
			count = sd.EpisodeCount
			if sd.AirDate == "" || sd.AirDate > time.Now().Format(time.DateOnly) {
				return nil
			}
		}
	}
	if n := details.NextEpisodeToAir; n != nil {
		if season > n.SeasonNumber {
			return nil
		}
		if season == n.SeasonNumber {
			count = min(count, n.EpisodeNumber-1)
		}
	}
	var out []int
	for ep := 1; ep <= count; ep++ {
		key := e.episodeKey(showName, details.FirstAirDate, season, ep)
		if _, onDisk := e.registry[key]; !onDisk || e.isDeadEpisode(key) {
			out = append(out, ep)
		}
	}
	return out
}
