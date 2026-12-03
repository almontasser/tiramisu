package engines

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/easynews"
	"tiramisu/internal/library"
	"tiramisu/internal/newznab"
	"tiramisu/internal/prowlarr"
)

// WithEasynews puts the filed Easynews items beside the engine's torrents. The library and
// every sync add, list and remove releases through b, so they treat an Easynews id as one
// more torrent: listed, it keeps its stubs (the syncs drop stubs whose hash no one lists);
// added, it never reaches the engine as a magnet nobody seeds.
func WithEasynews(b Backend) Backend { return easynewsBackend{b} }

type easynewsBackend struct{ Backend }

func (b easynewsBackend) Add(ctx context.Context, link, title string) (string, bool, error) {
	if id := library.HashFromMagnet(link); id != "" {
		if _, ok := easynews.Active.Item(id); ok {
			return id, true, easynews.Active.Keep(ctx, id)
		}
	}
	return b.Backend.Add(ctx, link, title)
}

func (b easynewsBackend) Info(ctx context.Context, hash string) (*TorrentStats, error) {
	if it, ok := easynews.Active.Item(hash); ok {
		return &TorrentStats{Hash: hash, Title: it.Name(), Length: it.Size,
			FileStats: []FileStat{{ID: 1, Path: it.Name(), Length: it.Size}}}, nil
	}
	return b.Backend.Info(ctx, hash)
}

func (b easynewsBackend) Remove(ctx context.Context, hash string) error {
	if easynews.Active.Kept(hash) {
		return easynews.Active.Drop(hash)
	}
	return b.Backend.Remove(ctx, hash)
}

func (b easynewsBackend) Refs(ctx context.Context) ([]TorrentRef, error) {
	refs, err := b.Backend.Refs(ctx)
	if err != nil {
		return nil, err
	}
	for id, it := range easynews.Active.Filed() {
		refs = append(refs, TorrentRef{Hash: id, Title: it.Name()})
	}
	return refs, nil
}

func (b easynewsBackend) Hydrated(ctx context.Context) ([]string, error) {
	hs, err := b.Backend.Hydrated(ctx)
	if err != nil {
		return nil, err
	}
	for id := range easynews.Active.Filed() {
		hs = append(hs, id)
	}
	return hs, nil
}

// easynewsMovies searches Easynews for a film and scores the posts that name it with the
// movie profile. A post counts as fully seeded: it is on the provider's servers, not with
// peers. A failed search makes the result incomplete, as a failed indexer does.
func (e *MovieGoEngine) easynewsMovies(ctx context.Context, title string, year int, out *SearchResult) {
	if !easynews.Active.CanSearch() || title == "" {
		return
	}
	streams, answered, err := e.easynewsMovieStreams(ctx, title, year)
	if err != nil {
		e.logger.Printf("[Search] %v", err)
		out.Complete = false
	}
	if !answered {
		return
	}
	if out.RawBy == nil {
		out.RawBy = map[string]int{}
	}
	out.RawBy["easynews"] = len(streams)
	out.Raw += len(streams)
	out.HadRaw = out.HadRaw || len(streams) > 0
	for _, m := range e.filterMovieStreams(streams) {
		out.Candidates = append(out.Candidates, Candidate{
			Hash: m.Hash, Name: firstLine(m.Title), ReleaseTitle: m.Title, Source: easynewsSource(m.Hash),
			SizeGB: m.SizeGB, Seeders: m.Seeders, Is4K: m.Is4K, Score: m.QualityScore, QualityScore: m.QualityScore,
		})
	}
}

// easynewsMovieStreams returns the Easynews posts, and with NNTP servers the RAR sets, that
// name the film. answered is false when the post search failed, and nothing came back; a
// failed set search keeps the posts and returns its error.
func (e *MovieGoEngine) easynewsMovieStreams(ctx context.Context, title string, year int) (streams []prowlarr.Stream, answered bool, err error) {
	query := title
	if year > 0 {
		query += " " + strconv.Itoa(year)
	}
	items, err := easynews.Active.Search(ctx, query)
	if err != nil {
		return nil, false, fmt.Errorf("Easynews search failed for %q: %w", query, err)
	}
	if easynews.Active.CanSearchSets() {
		sets, serr := easynews.Active.SearchSets(ctx, query+setQuerySuffix)
		if serr != nil {
			err = fmt.Errorf("Easynews set search failed for %q: %w", query, serr)
		}
		items = append(items, sets...)
	}
	for _, it := range items {
		if !library.NamesMovie(it.Filename+it.Ext, title, year) {
			continue
		}
		streams = append(streams, easynewsStream(it, e.weights.SeederCap))
	}
	return streams, true, err
}

// easynewsSeederTier is what an Easynews post counts as on the TV profile's seeder tiers:
// the top one, since nothing about its availability depends on peers.
const easynewsSeederTier = 100

// setQuerySuffix narrows a set search to the resolution the profile files. An archive search
// lists at most 1,000 volumes, and without it a film's disc images fill them: on 29 November
// 2026 "Dune Part Two 2024" showed none of the 1080p sets "Dune Part Two 2024 1080p" did.
// ponytail: 1080p only; a query per resolution if 4K sets are ever wanted.
const setQuerySuffix = " 1080p"

// easynewsStream is an Easynews post or set, or an indexer's release, as a stream the
// classifiers take: it counts as fully seeded, its file being on the provider's servers, not
// with peers.
func easynewsStream(it easynews.Item, seeders int) prowlarr.Stream {
	name := "Easynews"
	switch {
	case it.NZB != "":
		name = "NZBGeek"
	case it.Kind == easynews.KindSet:
		name = "Usenet"
	}
	return prowlarr.Stream{Name: name, Title: fmt.Sprintf("%s\n👤 %d", it.Filename, seeders), InfoHash: it.ID(),
		SizeGB: float64(it.Size) / (1 << 30)}
}

// easynewsSource names a candidate's source: "usenet" for a RAR set or an indexer's release,
// read over NNTP, "easynews" for a post read over HTTPS.
func easynewsSource(id string) string {
	if it, ok := easynews.Active.Item(id); ok && it.Kind == easynews.KindSet {
		return "usenet"
	}
	return "easynews"
}

// easynewsSeason returns the Easynews posts, and with NNTP servers the RAR sets, of one season
// whose name is the show's, as streams the TV classifier takes. A set must name one episode: a
// season pack is several files, which a set read in place cannot be.
func (e *TVGoEngine) easynewsSeason(ctx context.Context, name string, known []string, season int) ([]prowlarr.Stream, error) {
	query := fmt.Sprintf("%s S%02d", normalizeShowTitle(name), season)
	items, err := easynews.Active.Search(ctx, query)
	if err != nil {
		return nil, err
	}
	if easynews.Active.CanSearchSets() {
		sets, err := easynews.Active.SearchSets(ctx, query+setQuerySuffix)
		if err != nil {
			return nil, err
		}
		for _, it := range sets {
			if _, first, _ := library.ParseEpisodeRange(it.Filename); first > 0 {
				items = append(items, it)
			}
		}
	}
	var streams []prowlarr.Stream
	for _, it := range items {
		if !namesShowExactly(it.Filename+it.Ext, known) {
			continue
		}
		streams = append(streams, easynewsStream(it, easynewsSeederTier))
	}
	return streams, nil
}

// namesShowExactly reports whether a post's name is one of the show's titles, years aside.
// The torrent check also takes a title extended with more words ("lucky 2026 extended"), which
// a text search turns into spin-offs: "All American Homecoming" is not All American.
func namesShowExactly(name string, known []string) bool {
	prefix := showPrefixFromFilename(name)
	if prefix == "" {
		return false
	}
	for _, k := range known {
		n := normalizeShowTitle(reShowYear.ReplaceAllString(k, " "))
		if n != "" && (prefix == n || squashSpaces(prefix) == squashSpaces(n)) {
			return true
		}
	}
	return false
}

// easynewsEpisodes searches Easynews and the indexer once per season and scores the episodes
// whose name is the show's with the TV profile. Both list single files, so they never offer a
// pack. A failed season search makes that season, and the result, incomplete; a resting
// indexer is not asked for the other seasons.
func (e *TVGoEngine) easynewsEpisodes(ctx context.Context, tmdbID int, name string, known []string, out *SearchResult) []TVStream {
	posts, idx := easynews.Active.CanSearch(), easynews.Active.CanSearchIndexer()
	if !(posts || idx) || name == "" {
		return nil
	}
	tvdb := 0
	if idx {
		tvdb = e.tvdbID(ctx, tmdbID)
	}
	var all []TVStream
	resting := false // the indexer is resting: the seasons not yet asked go without it
	for season := range out.Seasons {
		var streams []prowlarr.Stream
		complete := true
		if posts {
			found, err := e.easynewsSeason(ctx, name, known, season)
			if err != nil {
				e.logger.Printf("[Search] Easynews search failed for %s S%02d: %v", name, season, err)
				complete = false
			}
			streams = append(streams, found...)
		}
		switch {
		case resting:
			complete = false
		case idx:
			found, err := e.indexerSeason(ctx, tvdb, name, known, season, 0)
			if err != nil {
				e.logger.Printf("[Search] NZBGeek search failed for %s S%02d: %v", name, season, err)
				complete = false
				resting = errors.Is(err, newznab.ErrDisabled)
			}
			streams = append(streams, found...)
		}
		if !complete {
			st := out.Seasons[season]
			st.Complete = false
			out.Seasons[season] = st
			out.Complete = false
		}
		eps := e.classifyAndFilter(streams, season, season, nil)
		if len(eps) > 0 {
			st := out.Seasons[season]
			st.RawSeen = true
			out.Seasons[season] = st
			out.HadRaw = true
		}
		all = append(all, eps...)
	}
	return all
}

// easynewsFocus adds the Easynews posts and the indexer's releases of the seasons a run
// searches (the scheduled syncs, Find missing episodes, Replace release) to its streams, for the
// episodes not on disk or whose release died. Only those: a post counts as fully seeded, so it
// would outscore and replace the working torrents of a season. A season with no such aired
// episode is not searched at all, as Sonarr's missing search asks only for missing episodes
// (IndexerSearch/EpisodeSearchService.cs#L121-L174). A failed season search only logs: the
// torrent side says whether it was searched.
func (e *TVGoEngine) easynewsFocus(ctx context.Context, tmdbID int, showName string, details *tmdb.TVDetail, seasons []int, rawSeen map[int]bool) []prowlarr.Stream {
	if !e.easynewsOn || !(easynews.Active.CanSearch() || easynews.Active.CanSearchIndexer()) {
		return nil
	}
	var wanted []int
	for _, season := range seasons {
		if len(e.airedMissing(showName, details, season)) > 0 {
			wanted = append(wanted, season)
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	seasons = wanted
	known := e.showKnownTitles(ctx, tmdbID, details)
	all := e.indexerFocus(ctx, tmdbID, showName, known, details, seasons, rawSeen)
	if !easynews.Active.CanSearch() {
		return all
	}
	for _, season := range seasons {
		streams, err := e.easynewsSeason(ctx, showName, known, season)
		if err != nil {
			e.logger.Printf("    Easynews search failed for S%02d: %v", season, err)
			continue
		}
		if len(streams) > 0 {
			rawSeen[season] = true
		}
		missing := e.missingEpisodePosts(streams, showName, details.FirstAirDate)
		e.logger.Printf("    Easynews: %d posts of S%02d, %d for missing episodes", len(streams), season, len(missing))
		all = append(all, missing...)
	}
	return all
}

// missingEpisodePosts keeps the posts of episodes the registry lacks or holds as dead.
func (e *TVGoEngine) missingEpisodePosts(streams []prowlarr.Stream, showName, firstAirDate string) []prowlarr.Stream {
	var out []prowlarr.Stream
	for _, st := range streams {
		s, first, _ := library.ParseEpisodeRange(firstLine(st.Title))
		key := e.episodeKey(showName, firstAirDate, s, first)
		if _, onDisk := e.registry[key]; first == 0 || (onDisk && !e.isDeadEpisode(key)) {
			continue
		}
		out = append(out, st)
	}
	return out
}
