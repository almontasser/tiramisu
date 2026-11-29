package engines

import (
	"context"
	"fmt"
	"strconv"

	"tiramisu/internal/easynews"
	"tiramisu/internal/library"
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
	query := title
	if year > 0 {
		query += " " + strconv.Itoa(year)
	}
	items, err := easynews.Active.Search(ctx, query)
	if err != nil {
		e.logger.Printf("[Search] Easynews search failed for %q: %v", query, err)
		out.Complete = false
		return
	}
	var streams []prowlarr.Stream
	for _, it := range items {
		if !library.NamesMovie(it.Name(), title, year) {
			continue
		}
		streams = append(streams, prowlarr.Stream{
			Name:     "Easynews",
			Title:    fmt.Sprintf("%s\n👤 %d", it.Filename, e.weights.SeederCap),
			InfoHash: it.ID(),
			SizeGB:   float64(it.Size) / (1 << 30),
		})
	}
	if out.RawBy == nil {
		out.RawBy = map[string]int{}
	}
	out.RawBy["easynews"] = len(streams)
	out.Raw += len(streams)
	out.HadRaw = out.HadRaw || len(streams) > 0
	for _, m := range e.filterMovieStreams(streams) {
		out.Candidates = append(out.Candidates, Candidate{
			Hash: m.Hash, Name: firstLine(m.Title), ReleaseTitle: m.Title, Source: "easynews",
			SizeGB: m.SizeGB, Seeders: m.Seeders, Is4K: m.Is4K, Score: m.QualityScore, QualityScore: m.QualityScore,
		})
	}
}

// easynewsSeederTier is what an Easynews post counts as on the TV profile's seeder tiers:
// the top one, since nothing about its availability depends on peers.
const easynewsSeederTier = 100

// easynewsEpisodes searches Easynews once per season and scores the episodes whose name is
// the show's with the TV profile. Easynews posts single files, so it never offers a pack. A
// failed season search makes that season, and the result, incomplete.
func (e *TVGoEngine) easynewsEpisodes(ctx context.Context, name string, known []string, out *SearchResult) []TVStream {
	if !easynews.Active.CanSearch() || name == "" {
		return nil
	}
	var all []TVStream
	for season := range out.Seasons {
		query := fmt.Sprintf("%s S%02d", normalizeShowTitle(name), season)
		items, err := easynews.Active.Search(ctx, query)
		if err != nil {
			e.logger.Printf("[Search] Easynews search failed for %q: %v", query, err)
			st := out.Seasons[season]
			st.Complete = false
			out.Seasons[season] = st
			out.Complete = false
			continue
		}
		var streams []prowlarr.Stream
		for _, it := range items {
			if matched, decidable := filesMatchShow([]string{it.Name()}, known); !matched || !decidable {
				continue
			}
			streams = append(streams, prowlarr.Stream{
				Name:     "Easynews",
				Title:    fmt.Sprintf("%s\n👤 %d", it.Filename, easynewsSeederTier),
				InfoHash: it.ID(),
				SizeGB:   float64(it.Size) / (1 << 30),
			})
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
