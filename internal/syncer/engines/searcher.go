package engines

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/catalog/torrentio"
	"tiramisu/internal/config"
	"tiramisu/internal/library"
	"tiramisu/internal/prowlarr"
)

// torrentioOptions is the filter both engines and the searchers ask Torrentio for.
const torrentioOptions = "sort=qualitysize|qualityfilter=480p,720p,scr,cam"

// prowlarrClients holds one client per configuration, shared by the engines and every
// MCP searcher: the indexer capabilities and what each indexer has shown about IMDb
// searches are learned once, not per search.
var prowlarrClients sync.Map // prowlarr.ConfigProwlarr.Key() -> *prowlarr.Client

func newProwlarrClient(cfg prowlarr.ConfigProwlarr) *prowlarr.Client {
	if !cfg.Enabled {
		return nil
	}
	// The config holds a slice, which a map key cannot: key on its fingerprint.
	if c, ok := prowlarrClients.Load(cfg.Key()); ok {
		return c.(*prowlarr.Client)
	}
	c, _ := prowlarrClients.LoadOrStore(cfg.Key(), prowlarr.NewClient(cfg))
	return c.(*prowlarr.Client)
}

// streamSource names where a stream's release is read from: "usenet" or "torrent".
func streamSource(s prowlarr.Stream) string {
	if s.IsUsenet() {
		return "usenet"
	}
	return "torrent"
}

// SearchConfig is what a searcher reads: no directories, no DB, no caches.
type SearchConfig struct {
	TMDBAPIKey   string
	TorrentioURL string
	ProwlarrCfg  prowlarr.ConfigProwlarr
	Language     config.LanguageConfig
	MovieWeights config.MovieWeights
	TVWeights    config.TVWeights
	Blacklist    BlacklistStore // read only
	// KeepUnresolved lists the releases without a hash too, instead of resolving the best
	// ones: the caller resolves what it picks (ResolveCandidate).
	KeepUnresolved bool
	Logger         *log.Logger
	// ExtraTags adds the Prowlarr indexers carrying these tags to this search only
	// (overrides.prowlarr.extra_tags, REST and MCP only).
	ExtraTags []string
	// Allow720pMovies and Allow720pTV are overrides.movies.allow_720p and
	// overrides.tv.allow_720p: a 720p tier for this search only. ApplyOverrides turns them
	// into the profile's res_720p (allow720pScore when the profile has none).
	Allow720pMovies bool
	Allow720pTV     bool
}

type Candidate struct {
	Hash         string  `json:"hash"`
	Name         string  `json:"name"`   // first line of the release title
	Source       string  `json:"source"` // "torrent" or "usenet": a Usenet release has no seeders
	ReleaseTitle string  `json:"-"`      // full title, what the filename builders parse
	DownloadURL  string  `json:"-"`
	SizeGB       float64 `json:"size_gb"`
	Seeders      int     `json:"seeders"`
	Is4K         bool    `json:"is_4k"`
	Season       int     `json:"season,omitempty"`
	Episode      int     `json:"episode,omitempty"` // TV: 0 = season pack
	Fullpack     bool    `json:"-"`                 // TV: the title says pack; false with Episode 0 = no number found
	Score        int     `json:"score"`             // TV: Priority, the sort key
	QualityScore int     `json:"-"`                 // TV: registry score, no pack bonus
	// Audio is what the name says of its audio languages; Dubbed, that none of them is the
	// original, English or Arabic. Dubbed candidates sort last; file one only when nothing else
	// is healthy and the search was strict.
	Audio  []string `json:"audio"`
	Dubbed bool     `json:"dubbed"`
}

// audioList is a candidate's audio for JSON: an empty list, never null.
func audioList(langs []string) []string {
	if langs == nil {
		return []string{}
	}
	return langs
}

type SeasonStatus struct {
	Complete bool `json:"complete"`
	RawSeen  bool `json:"raw_seen"`
	Strict   bool `json:"strict"`
}

type SearchResult struct {
	Candidates   []Candidate          `json:"candidates"`
	Complete     bool                 `json:"complete"`
	Strict       bool                 `json:"strict"` // every targeted indexer answered: see prowlarr.Status
	HadRaw       bool                 `json:"had_raw"`
	Raw          int                  `json:"raw,omitempty"`    // movies: releases found before the gates
	RawBy        map[string]int       `json:"raw_by,omitempty"` // movies: what each source returned
	Seasons      map[int]SeasonStatus `json:"seasons,omitempty"`
	ShowName     string               `json:"show_name,omitempty"`
	OrigLanguage string               `json:"orig_language,omitempty"` // the title's original language, "" when unknown
	FirstAirDate string               `json:"first_air_date,omitempty"`
	KnownTitles  []string             `json:"-"`
}

func searchLogger(cfg SearchConfig) *log.Logger {
	if cfg.Logger != nil {
		return cfg.Logger
	}
	return log.New(os.Stdout, "[LibrarySearch] ", log.LstdFlags)
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}

// searchResolveBudget is how many candidates listed without a hash a search resolves,
// best first. Each costs a round trip through the indexer; the rest are left out, since
// add_release names a candidate by its hash.
const searchResolveBudget = 10

// resolveCandidates gives the best hashless candidates their hash, in score order, and
// drops the ones left without one, the duplicates resolution reveals and the hashes
// reject refuses. cands must already be sorted best first. failed counts the links that
// were tried and gave no hash.
func resolveCandidates(ctx context.Context, pr *prowlarr.Client, cands []Candidate, reject func(string) bool, logf func(string, ...any)) (out []Candidate, failed int) {
	var picked []int
	for i, c := range cands {
		if c.Hash == "" && c.DownloadURL != "" && len(picked) < searchResolveBudget {
			picked = append(picked, i)
		}
	}
	if len(picked) > 0 && pr != nil {
		sem := make(chan struct{}, 5)
		var wg sync.WaitGroup
		for _, i := range picked {
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				if h, _, ok := fetchRelease(ctx, pr, "", cands[i].ReleaseTitle, cands[i].DownloadURL, logf); ok {
					cands[i].Hash = h
				}
			}()
		}
		wg.Wait()
	}
	out = make([]Candidate, 0, len(cands))
	seen := make(map[string]bool, len(cands))
	dropped := 0
	for _, i := range picked {
		if cands[i].Hash == "" {
			failed++
		}
	}
	for _, c := range cands {
		h := strings.ToLower(c.Hash)
		if h == "" {
			dropped++
			continue
		}
		if seen[h] || (reject != nil && reject(h)) {
			continue
		}
		seen[h] = true
		c.Hash = h
		out = append(out, c)
	}
	if dropped > 0 {
		logf("[Search] %d candidate(s) without a hash left out (%d link(s) failed, budget %d)", dropped, failed, searchResolveBudget)
	}
	return out, failed
}

// finishCandidates resolves out's candidates. Nothing left because links failed is a
// degraded search, not proof nothing exists, exactly as before resolution was deferred.
func finishCandidates(ctx context.Context, pr *prowlarr.Client, out *SearchResult, reject func(string) bool, logf func(string, ...any)) {
	var failed int
	out.Candidates, failed = resolveCandidates(ctx, pr, out.Candidates, reject, logf)
	if len(out.Candidates) == 0 && failed > 0 {
		out.Complete, out.Strict = false, false
		for season, st := range out.Seasons {
			st.Complete, st.Strict = false, false
			out.Seasons[season] = st
		}
	}
}

// MovieSearcher runs getMovieStreams on an engine that holds only what it reads.
type MovieSearcher struct {
	engine         *MovieGoEngine
	keepUnresolved bool
}

func NewMovieSearcher(cfg SearchConfig) *MovieSearcher {
	e := &MovieGoEngine{
		torrentio:     torrentio.NewClient(cfg.TorrentioURL, torrentioOptions),
		prowlarr:      newProwlarrClient(cfg.ProwlarrCfg),
		limiter:       rate.NewLimiter(rate.Every(250*time.Millisecond), 1),
		logger:        searchLogger(cfg),
		reITA:         CompileLanguageRegex(cfg.Language.PreferredTerms, cfg.Language.PreferredFlags),
		exclLanguages: ExcludedLanguageSet(cfg.Language.ExcludedFlags),
		weights:       cfg.MovieWeights,
	}
	if cfg.TMDBAPIKey != "" {
		e.tmdb = tmdb.NewClient(cfg.TMDBAPIKey) // the film's other titles (filmRef)
	}
	e.extraTags = cfg.ExtraTags
	e.blacklistStore = cfg.Blacklist
	e.blacklist = loadBlacklist(e.blacklistStore, e.logger)
	return &MovieSearcher{engine: e, keepUnresolved: cfg.KeepUnresolved}
}

// Search searches a film; tmdbID gives its original language when imdb is empty.
func (s *MovieSearcher) Search(ctx context.Context, imdb, title string, year, tmdbID int) (SearchResult, error) {
	streams, search, err := s.engine.getMovieStreams(ctx, imdb, title, year, tmdbID, true)
	if err != nil {
		return SearchResult{}, err
	}
	out := SearchResult{Complete: search.Complete, Strict: search.Strict, HadRaw: search.HadRaw, Raw: search.Raw, RawBy: search.RawBy,
		Candidates: []Candidate{}, OrigLanguage: search.Orig}
	for _, m := range streams {
		out.Candidates = append(out.Candidates, Candidate{
			Hash: m.Hash, Name: firstLine(m.Title), ReleaseTitle: m.Title, DownloadURL: m.DownloadURL, Source: m.Source,
			SizeGB: m.SizeGB, Seeders: m.Seeders, Is4K: m.Is4K, Score: m.Priority, QualityScore: m.QualityScore,
			Audio: audioList(m.Audio), Dubbed: m.Dubbed,
		})
	}
	if s.keepUnresolved {
		return out, nil
	}
	finishCandidates(ctx, s.engine.prowlarr, &out, func(h string) bool {
		_, banned := s.engine.blacklist.Hashes[h]
		return banned
	}, s.engine.logger.Printf)
	return out, nil
}

// ShowSearcher runs getStreams the way processShow does, without the run's gates.
type ShowSearcher struct {
	engine         *TVGoEngine
	keepUnresolved bool
}

func NewShowSearcher(cfg SearchConfig) *ShowSearcher {
	e := &TVGoEngine{
		tmdb:          tmdb.NewClient(cfg.TMDBAPIKey),
		torrentio:     torrentio.NewClient(cfg.TorrentioURL, torrentioOptions),
		prowlarr:      newProwlarrClient(cfg.ProwlarrCfg),
		limiter:       rate.NewLimiter(rate.Every(500*time.Millisecond), 1),
		logger:        searchLogger(cfg),
		knownTitles:   make(map[int][]string),
		reITA:         CompileLanguageRegex(cfg.Language.PreferredTerms, cfg.Language.PreferredFlags),
		exclLanguages: ExcludedLanguageSet(cfg.Language.ExcludedFlags),
		weights:       cfg.TVWeights,
		tmdbLangs:     TMDBEpisodeLanguages(cfg.Language.PreferredFlags),
	}
	e.extraTags = cfg.ExtraTags
	e.blacklistStore = cfg.Blacklist
	e.blacklist = loadBlacklist(e.blacklistStore, e.logger)
	return &ShowSearcher{engine: e, keepUnresolved: cfg.KeepUnresolved}
}

// KnownTitles fetches the show's details and every name its releases may carry.
func (s *ShowSearcher) KnownTitles(ctx context.Context, tmdbID int) (*tmdb.TVDetail, []string, error) {
	details, err := s.engine.tmdb.TVDetails(ctx, tmdbID)
	if err != nil {
		return nil, nil, fmt.Errorf("tmdb details for %d: %w", tmdbID, err)
	}
	return details, s.engine.showKnownTitles(ctx, tmdbID, details), nil
}

// Aired is the last episode out per season of the show.
func (s *ShowSearcher) Aired(ctx context.Context, tmdbID int, details *tmdb.TVDetail) map[int]int {
	return s.engine.airedBySeason(ctx, tmdbID, details)
}

func (s *ShowSearcher) Search(ctx context.Context, imdb string, tmdbID int, seasons ...int) (SearchResult, error) {
	details, known, err := s.KnownTitles(ctx, tmdbID)
	if err != nil {
		return SearchResult{}, err
	}
	name := details.Name
	if name == "" {
		name = details.OriginalName
	}
	// The TVDB id is what Usenet indexers search TV by. Without it (or the IMDb id) the
	// plan falls back to text queries.
	tvdb := 0
	if ids, err := s.engine.tmdb.TVExternalIDSet(ctx, tmdbID); err == nil {
		tvdb = ids.TVDB
		if imdb == "" {
			imdb = ids.IMDb
		}
	}
	// A search the user starts asks Usenet for every season and lists its dated releases of
	// any day: the syncs' gating and no-backfill rule are theirs alone.
	s.engine.usenetDatedAfter = time.Unix(0, 0)
	streams, searched := s.engine.getStreams(ctx, imdb, tvdb, tmdbID, name, details, usenetGate{}, seasons...)
	sort.SliceStable(streams, func(i, j int) bool { return lessTVStream(streams[i], streams[j]) })

	out := SearchResult{
		Candidates: []Candidate{}, Seasons: map[int]SeasonStatus{}, Complete: len(searched) > 0, Strict: len(searched) > 0,
		ShowName: name, FirstAirDate: details.FirstAirDate, KnownTitles: known, OrigLanguage: NormalizeLanguage(details.OriginalLanguage),
	}
	for season, st := range searched {
		out.Seasons[season] = SeasonStatus{Complete: st.Complete, RawSeen: st.RawSeen, Strict: st.Strict}
		out.Complete = out.Complete && st.Complete
		out.Strict = out.Strict && st.Strict
		out.HadRaw = out.HadRaw || st.RawSeen
	}
	for _, t := range streams {
		out.Candidates = append(out.Candidates, Candidate{
			Hash: t.Hash, Name: firstLine(t.Title), ReleaseTitle: t.Title, DownloadURL: t.DownloadURL, Source: t.Source,
			SizeGB: t.SizeGB, Seeders: t.Seeders, Is4K: is4KName(t.Title),
			Season: t.Season, Episode: t.EpisodeNum, Fullpack: t.IsFullpack, Score: t.Priority, QualityScore: t.QualityScore,
			Audio: audioList(t.Audio), Dubbed: t.Dubbed,
		})
	}
	if s.keepUnresolved {
		return out, nil
	}
	finishCandidates(ctx, s.engine.prowlarr, &out, func(h string) bool {
		return s.engine.isHashBlacklisted(h) || s.engine.isDeadPackHash(h)
	}, s.engine.logger.Printf)
	return out, nil
}

// ShowMatcher is the add hook: the torrent's video files must belong to the show.
func (s *ShowSearcher) ShowMatcher(showName string, knownTitles []string, releaseTitle string) func([]string) error {
	return func(paths []string) error {
		var files []FileStat
		for _, p := range paths {
			if library.IsVideoFile(p) {
				files = append(files, FileStat{Path: p})
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if len(files) == 0 || s.engine.contentsBelongToShow(ctx, files, knownTitles, showName, releaseTitle) {
			return nil
		}
		return fmt.Errorf("the torrent's files do not belong to %s", showName)
	}
}

// Overrides has the shape of config.json's quality_scoring and language blocks, plus a
// prowlarr block that only a search takes.
type Overrides struct {
	Movies   json.RawMessage `json:"movies,omitempty"`
	TV       json.RawMessage `json:"tv,omitempty"`
	Language json.RawMessage `json:"language,omitempty"`
	Prowlarr json.RawMessage `json:"prowlarr,omitempty"`
}

// ProwlarrOverride is overrides.prowlarr: extra_tags adds the indexers carrying those
// Prowlarr tags (such as "private" for Sukebei) to this search only.
type ProwlarrOverride struct {
	ExtraTags []string `json:"extra_tags"`
}

// allow720pScore is res_720p for a search whose override sets allow_720p while the profile
// rejects 720p (res_720p 0). A derived value (release-selection.md, gap G7): a 720p release
// then never beats a non-DV 1080p one, and is upgraded once a 1080p release appears.
const allow720pScore = 500

// movieOverride and tvOverride are a profile's fields plus allow_720p, which turns the
// profile's res_720p on for the search (res_720p may also be set directly).
type movieOverride struct {
	*config.MovieWeights
	Allow720p *bool `json:"allow_720p"`
}

type tvOverride struct {
	*config.TVWeights
	Allow720p *bool `json:"allow_720p"`
}

// ApplyOverrides merges raw onto base for one search; nothing is written back.
func ApplyOverrides(base SearchConfig, raw json.RawMessage) (SearchConfig, *Overrides, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return base, nil, nil
	}
	var o Overrides
	if err := strictDecode(trimmed, &o); err != nil {
		return base, nil, fmt.Errorf("overrides: %w", err)
	}
	// The profiles share their usenet_score pointers with the live config, and decoding into
	// a pointer writes through it: copy them, as the language slices below.
	base.MovieWeights.UsenetScore = clonePtr(base.MovieWeights.UsenetScore)
	base.TVWeights.UsenetScore = clonePtr(base.TVWeights.UsenetScore)
	mo := movieOverride{MovieWeights: &base.MovieWeights}
	if err := mergeInto(o.Movies, &mo); err != nil {
		return base, nil, fmt.Errorf("overrides.movies: %w", err)
	}
	if mo.Allow720p != nil {
		base.Allow720pMovies = *mo.Allow720p
	}
	if base.Allow720pMovies && base.MovieWeights.Res720p <= 0 {
		base.MovieWeights.Res720p = allow720pScore
	}
	to := tvOverride{TVWeights: &base.TVWeights}
	if err := mergeInto(o.TV, &to); err != nil {
		return base, nil, fmt.Errorf("overrides.tv: %w", err)
	}
	if to.Allow720p != nil {
		base.Allow720pTV = *to.Allow720p
	}
	if base.Allow720pTV && base.TVWeights.Res720p <= 0 {
		base.TVWeights.Res720p = allow720pScore
	}
	// base shares its slices with the live config, and decoding into a slice reuses its
	// backing array: copy them, or a one-search override rewrites the sync's languages.
	base.Language.PreferredTerms = slices.Clone(base.Language.PreferredTerms)
	base.Language.PreferredFlags = slices.Clone(base.Language.PreferredFlags)
	base.Language.ExcludedFlags = slices.Clone(base.Language.ExcludedFlags)
	if err := mergeInto(o.Language, &base.Language); err != nil {
		return base, nil, fmt.Errorf("overrides.language: %w", err)
	}
	var po ProwlarrOverride
	if err := mergeInto(o.Prowlarr, &po); err != nil {
		return base, nil, fmt.Errorf("overrides.prowlarr: %w", err)
	}
	for _, t := range po.ExtraTags {
		if strings.TrimSpace(t) == "" {
			return base, nil, fmt.Errorf("overrides.prowlarr.extra_tags: an empty tag")
		}
	}
	base.ExtraTags = slices.Clone(po.ExtraTags)
	return base, &o, nil
}

// mergeInto decodes onto a filled struct, so fields raw does not name keep their value.
func mergeInto(raw json.RawMessage, dst any) error {
	if len(raw) == 0 {
		return nil
	}
	return strictDecode(raw, dst)
}

func strictDecode(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
