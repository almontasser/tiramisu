package engines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/time/rate"

	"tiramisu/internal/catalog/mediaserver"
	"tiramisu/internal/catalog/rottentomatoes"
	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/catalog/torrentio"
	"tiramisu/internal/config"
	"tiramisu/internal/library"
	"tiramisu/internal/metadb"
	"tiramisu/internal/prowlarr"
)

// MovieGoEngine is the pure Go implementation of movie sync.
type MovieGoEngine struct {
	movieReleaseTitleCheck  string
	movieRequireHomeRelease bool
	movieFilenameCheck      string

	gostorm   *GoStormClient
	tmdb      *tmdb.Client
	torrentio *torrentio.Client
	prowlarr  *prowlarr.Client
	extraTags []string // a REST or MCP search's prowlarr.extra_tags; the syncs never set it
	rt        *rottentomatoes.Client
	plexURL   string
	plexToken string
	plexLib   int
	mediasrv  mediaserver.Client
	moviesDir string
	stateDir  string
	limiter   *rate.Limiter
	logger    *log.Logger

	// Negative caches
	noMKVCache     map[string]CacheEntry
	noStreamsCache map[string]CacheEntry
	recheckCache   map[string]CacheEntry
	addFailCache   map[string]CacheEntry
	imdbCache      map[string]IMDBCacheEntry

	blacklist      BlacklistData
	blacklistStore BlacklistStore

	db       *metadb.DB
	audioReg library.AudioRegistry
	release  ReleaseFunc
	// deadTitles holds the IMDB ids whose current release stopped resolving its
	// metadata. They are re-searched this run, and dropped only if nothing live
	// turns up.
	deadTitles map[string]bool

	invalidatePath func(string)

	// usenet says, at the start of a run, whether it may ask the Usenet indexers; nil is no.
	// usenetRun is what it said for this run.
	usenet    func() bool
	usenetRun bool
	// releaseFiles reads a filed release's own name (nil: score films by their stub name).
	releaseFiles ReleaseFilesFunc
	// maxUpgrades caps a run's upgrades (nil: none); upgrades counts them this run.
	maxUpgrades func() int
	upgrades    int
	// hp is the health job's pass in progress (health_entry.go); nil for the sync.
	hp *movieHealthPass
	// personStarted: a replace a person asked for (FilmReplacer), which spends none of the day's
	// change budget.
	personStarted bool

	reITA         *regexp.Regexp
	exclLanguages map[string]bool

	weights config.MovieWeights
}

// CacheEntry is a generic cache entry with timestamp.
type CacheEntry struct {
	Reason string `json:"reason,omitempty"`
	Title  string `json:"title,omitempty"`
	TS     int64  `json:"ts"`
}

// IMDBCacheEntry caches TMDB→IMDB mapping.
type IMDBCacheEntry struct {
	IMDBID string `json:"imdb_id"`
	Title  string `json:"title"`
	TS     int64  `json:"ts"`
}

// BlacklistData holds blocked hashes and titles.
type BlacklistData struct {
	Hashes map[string]string `json:"hashes,omitempty"`
	Titles []string          `json:"titles,omitempty"`
}

// MovieEngineConfig holds config for the movie engine.
type MovieEngineConfig struct {
	MovieReleaseTitleCheck  string
	MovieRequireHomeRelease bool
	MovieFilenameCheck      string

	GoStormURL      string
	Torrents        Backend // the engine (stub URLs still use GoStormURL)
	TMDBAPIKey      string
	TorrentioURL    string
	PlexURL         string
	PlexToken       string
	MediaServerType string
	PlexLib         int
	MoviesDir       string
	StateDir        string
	LogsDir         string
	ProwlarrCfg     prowlarr.ConfigProwlarr
	DB              *metadb.DB
	// AudioRegistry lets the host say "audio is configured but its registry is
	// unavailable", which a nil DB cannot express and must not be read as "no audio".
	AudioRegistry library.AudioRegistry
	Release       ReleaseFunc
	Language      config.LanguageConfig
	Weights       config.MovieWeights
	// InvalidatePath, when set, is called after removing a stub file so the FUSE
	// layer drops its cached state for it (see main.invalidateSyncRemovedPath).
	InvalidatePath func(string)
	// Usenet, ReleaseFiles and MaxUpgrades: see MoviesSyncerConfig.
	Usenet       func() bool
	ReleaseFiles ReleaseFilesFunc
	MaxUpgrades  func() int
}

// mMovieMetadataWait/mMovie4KMetadataWait are how long a candidate is given to
// produce its metadata. Vars, not consts, so a test can exercise the timeout path
// without waiting on the wall clock.
var (
	mMovieMetadataWait   = 12
	mMovie4KMetadataWait = 45
)

// Movie thresholds
const (
	mMovieUpgradePct   = 1.1
	mMovieProcessSleep = 1 * time.Second
	noMKVCacheTTL      = 12 * time.Hour
	// deadReleaseFailures/deadReleaseSpan: what tells a dead swarm from a bad
	// evening is failures spread over time, not how many arrived together.
	deadReleaseFailures = 3
	deadReleaseSpan     = 24 * time.Hour
	noStreamsCacheTTL   = 24 * time.Hour
	recheckCacheTTL     = 48 * time.Hour
	recheck1080pTTL     = 6 * time.Hour
	recheckNoFileTTL    = 24 * time.Hour
	addFailCacheTTL     = 168 * time.Hour
)

var (
	reM1080p = regexp.MustCompile(`(?i)1080p|1080i|fhd`)
	// \b treats "_" as a word char, so "\bhdr\b" misses "_HDR_" - use a custom boundary.
	reMHDR    = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])hdr(?:$|[^A-Za-z0-9])|hdr10\+?`)
	reMDV     = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])dv(?:$|[^A-Za-z0-9])|dovi|dolby.?vision`)
	reMAtmos  = regexp.MustCompile(`(?i)atmos`)
	reM51     = regexp.MustCompile(`(?i)5\.1|dts|ddp5|ddp|dd\+|eac3|ac3`)
	reMStereo = regexp.MustCompile(`(?i)stereo|aac|mp3|2\.0`)
	// Same rule as library.BuildMovieFilename: no separator required before the word,
	// so "BDRemux" and "UHDRemux" count as the remux they are.
	reMRemux = regexp.MustCompile(`(?i)remux(?:$|[^A-Za-z0-9])`)
	// The sources Radarr parses as CAM, TELESYNC, TELECINE, DVDSCR and WORKPRINT (Radarr
	// 33b361f3b2, src/NzbDrone.Core/Parser/QualityParser.cs lines 28-32), a bare "CAM"
	// included. Torrentio filtered these before; Prowlarr does not. The TV path and the film
	// upgrade pass (on the stored release name) use it too (gap G9).
	reMGarbage = regexp.MustCompile(`(?i)camrip|hdcam|hdts|telesync|\bts\b|telecine|\btc\b|\bscr\b|screener|webscreener|` +
		`\b(?:new)?cam\b|\bhd-cam|\bhqcam\b|\bpdvd\b|\btsrip\b|\bhd-?tc\b|\bdvdscr\b|\bworkprint\b`)
	reMSeeders = regexp.MustCompile(`👤\s*(\d+)`)
	// reQualityMarker: where a stub filename stops being the title and starts being
	// release metadata. No audio-channel alternative (5.1, 7.1): titleFromStubName
	// splits on "." before matching, so such a token never reaches here whole.
	reQualityMarker = regexp.MustCompile(`(?i)^(2160p|1080p|720p|480p|4k|uhd|hdr|dv|atmos|remux|bluray|web|webrip|web-dl|hevc|x264|x265|multi|ita|eng)$`)
	reMHashURL      = regexp.MustCompile(`(?i)link=([a-f0-9]{40})`)
	reMMKVHash8     = regexp.MustCompile(`(?i)_([a-f0-9]{8})\.mkv$`)
	reMYear         = regexp.MustCompile(`[._]((?:19|20)\d{2})[._]`)
	reMNonWord      = regexp.MustCompile(`[^a-z0-9]`)
	reMQuality      = regexp.MustCompile(`(?i)(2160p|1080p|720p|4k|uhd)`)
)

// NewMovieGoEngine creates a new Go movie sync engine.
func NewMovieGoEngine(cfg MovieEngineConfig) *MovieGoEngine {
	logPath := filepath.Join(cfg.LogsDir, "movies-sync.log")
	logFile, _ := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	logger := log.New(io.MultiWriter(os.Stdout, logFile), "[MovieSync] ", log.LstdFlags)

	e := &MovieGoEngine{
		movieReleaseTitleCheck:  cfg.MovieReleaseTitleCheck,
		movieRequireHomeRelease: cfg.MovieRequireHomeRelease,
		movieFilenameCheck:      cfg.MovieFilenameCheck,

		gostorm:   NewGoStormClient(cfg.Torrents, cfg.GoStormURL),
		tmdb:      tmdb.NewClient(cfg.TMDBAPIKey),
		torrentio: torrentio.NewClient(cfg.TorrentioURL, torrentioOptions),
		prowlarr:  newProwlarrClient(cfg.ProwlarrCfg),
		rt:        rottentomatoes.NewClient(),
		plexURL:   cfg.PlexURL,
		plexToken: cfg.PlexToken,
		plexLib:   cfg.PlexLib,
		mediasrv:  mediaserver.New(cfg.MediaServerType, cfg.PlexURL, cfg.PlexToken),
		moviesDir: cfg.MoviesDir,
		stateDir:  cfg.StateDir,
		limiter:   rate.NewLimiter(rate.Every(250*time.Millisecond), 1),
		logger:    logger,

		invalidatePath: cfg.InvalidatePath,
		usenet:         cfg.Usenet,
		releaseFiles:   cfg.ReleaseFiles,
		maxUpgrades:    cfg.MaxUpgrades,

		reITA:         CompileLanguageRegex(cfg.Language.PreferredTerms, cfg.Language.PreferredFlags),
		exclLanguages: ExcludedLanguageSet(cfg.Language.ExcludedFlags),

		weights: cfg.Weights,
	}

	e.db = cfg.DB
	if cfg.DB != nil {
		e.blacklistStore = cfg.DB
	}
	e.audioReg = cfg.AudioRegistry
	e.release = cfg.Release
	e.noMKVCache = e.loadNoMKVCache()
	e.noStreamsCache = loadMovieCache[CacheEntry](e, "no_streams")
	e.recheckCache = loadMovieCache[CacheEntry](e, "recheck")
	e.addFailCache = loadMovieCache[CacheEntry](e, "add_fail")
	e.imdbCache = loadMovieCache[IMDBCacheEntry](e, "imdb")
	e.blacklist = loadBlacklist(e.blacklistStore, e.logger)
	e.deadTitles = make(map[string]bool)

	e.pruneExpiredCaches()

	return e
}

// removeStub deletes a stub file, invalidates its FUSE cache state, then releases the
// torrent if nothing else references it. The stub goes first: a crash in between leaves
// an orphan torrent, never a stub without one that rehydrate would bring back.
func (e *MovieGoEngine) removeStub(ctx context.Context, path, hash string) {
	if err := library.RemoveStub(path); err != nil {
		e.logger.Printf("[MovieSync] WARNING: failed to remove %s: %v", filepath.Base(path), err)
	}
	if e.invalidatePath != nil {
		e.invalidatePath(path)
	}
	if hash == "" {
		return
	}
	released, err := e.dropTorrent(ctx, hash)
	if err != nil {
		e.logger.Printf("[MovieSync] WARNING: failed to remove torrent %s for %s: %v", hash, filepath.Base(path), err)
	}
	// The failure counter outlives the release otherwise: if this hash is ever selected
	// again, a stale count already past the threshold would condemn it.
	if released && e.db != nil {
		if err := e.db.ClearMetadataFailure(hash); err != nil {
			e.logger.Printf("[MovieSync] WARNING: failed to clear metadata failures for %s: %v", hash, err)
		}
	}
}

// flagDeadTitles marks the titles whose release stopped answering with its
// metadata, so this run re-searches them instead of skipping them as already
// present. The engine counts the failures; the threshold lives here because
// what to do with a dead release is a library decision, not an engine one.
//
// The failing hash goes into noMKVCache, which the candidate loop already
// consults: that keeps the dead release out of this run's selection without
// blacklisting it for good, which only the remover does.
func (e *MovieGoEngine) flagDeadTitles(existingIndex map[string]movieFile) {
	// Rebuilt every run, before the DB guard: a flag is a decision about this pass,
	// and carrying it over would let a later run act on a title whose release has
	// since been replaced.
	e.deadTitles = make(map[string]bool)

	if e.db == nil {
		return
	}
	dead, err := e.db.MetadataFailuresOver(deadReleaseFailures, deadReleaseSpan)
	if err != nil {
		e.logger.Printf("[MovieSync] WARNING: could not read metadata failures: %v", err)
		return
	}
	if len(dead) == 0 {
		return
	}
	deadSet := make(map[string]bool, len(dead))
	for _, h := range dead {
		deadSet[strings.ToLower(h)] = true
	}
	for imdbID, mf := range existingIndex {
		if mf.hash == "" || !deadSet[strings.ToLower(mf.hash)] {
			continue
		}
		// One owner per release per day (P13b section 6): the health job took it this morning.
		if ownedByHealth(mf.hash) {
			e.logger.Printf("[MovieSync] Dead release for %s (%s): the health job took it today, left to it", filepath.Base(mf.path), mf.hash[:8])
			continue
		}
		e.deadTitles[imdbID] = true
		e.setCache(e.noMKVCache, mf.hash, CacheEntry{Reason: "dead_swarm", TS: time.Now().Unix()})
		// Clear stale search failures, but preserve title-scoped name-check cooldowns.
		// A dead existing release does not change the identity of rejected candidates.
		if reason := e.recheckCache[imdbID].Reason; reason != "filename_mismatch" && reason != "release_title_mismatch" {
			delete(e.recheckCache, imdbID)
		}
		delete(e.noStreamsCache, imdbID)
		delete(e.addFailCache, imdbID)
		e.logger.Printf("[MovieSync] Dead release for %s (%s): flagged for replacement search", filepath.Base(mf.path), mf.hash[:8])
	}
}

// dropDeadStub removes the stub of a title flagged dead once this run has
// established there is nothing live to replace it with. A search that failed to
// complete never gets here: it says nothing about the title.
func (e *MovieGoEngine) dropDeadStub(ctx context.Context, imdbID string, existing movieFile, conclusive, rawSeen bool) bool {
	if e.hp != nil {
		e.hp.searched(conclusive)
		return false // the health job drops on its own rule: two strict empty runs a day apart
	}
	if !e.deadTitles[imdbID] || existing.path == "" {
		return false
	}
	// Only a run that actually reached the swarm may condemn a title. An aborted
	// run, or one where candidates failed to be added at all, says nothing: without
	// this an indexer outage would empty the library in a single pass.
	if !conclusive || ctx.Err() != nil {
		e.logger.Printf("[MovieSync] Dead release for %s: search was inconclusive, keeping the stub", filepath.Base(existing.path))
		return false
	}
	// A drop is a change: the day's budget (P13b section 6).
	if !reserveChange(metadb.BudgetFilms) {
		e.logger.Printf("[MovieSync] Dead release for %s: drop deferred, the day's films budget is spent", filepath.Base(existing.path))
		return false
	}
	e.logger.Printf("[MovieSync] No live release for %s (raw releases seen: %t): removing dead stub", filepath.Base(existing.path), rawSeen)
	e.removeStub(ctx, existing.path, existing.hash)
	delete(e.deadTitles, imdbID)
	return true
}

// reapFlaggedTitles gives the titles still flagged at the end of a run their own
// pass. Discovery only returns the last six months plus what is trending, so an
// aging library would otherwise collect flags that are never acted on: neither
// re-searched nor removed.
func (e *MovieGoEngine) reapFlaggedTitles(ctx context.Context, existingIndex map[string]movieFile, diskHashes map[string]bool) {
	if len(e.deadTitles) == 0 {
		return
	}
	pending := make([]string, 0, len(e.deadTitles))
	for imdbID := range e.deadTitles {
		pending = append(pending, imdbID)
	}
	sort.Strings(pending) // deterministic order, so a run is reproducible from the log
	for _, imdbID := range pending {
		select {
		case <-ctx.Done():
			return
		default:
		}
		existing := existingIndex[imdbID]
		if existing.path == "" {
			continue
		}
		title, year := titleFromStubName(filepath.Base(existing.path))
		if title == "" {
			continue
		}
		// An unknown year must stay empty: "0" is not a date, and BuildMovieFilename would
		// drop it and rename the stub, which Plex reads as a different file.
		releaseDate := ""
		if year > 0 {
			releaseDate = strconv.Itoa(year)
		}
		e.logger.Printf("[MovieSync] Dead release outside discovery: evaluating %s (%s)", title, imdbID)
		e.evaluateTitle(ctx, imdbID, title, releaseDate, year, existing, diskHashes)
		time.Sleep(mMovieProcessSleep)
	}
}

// titleFromStubName recovers a searchable title and year from a stub filename. The
// name is built from the title plus quality markers and an 8-char hash, so cutting
// at the first marker is enough; the IMDB id carries the search either way, and this
// only feeds the secondary title query.
func titleFromStubName(name string) (string, int) {
	base := strings.TrimSuffix(name, filepath.Ext(name))
	if i := strings.LastIndex(base, "_"); i > 0 && len(base)-i == 9 {
		base = base[:i] // drop the trailing _hash8
	}
	sep := func(r rune) bool { return r == '_' || r == '.' || r == ' ' }
	parts := strings.FieldsFunc(base, sep)
	var words []string
	for _, p := range parts {
		if reQualityMarker.MatchString(p) {
			break // everything past the first marker is release metadata
		}
		words = append(words, p)
	}
	// The release year is the LAST year-like token, not the first: a title can be a year
	// ("1917", "2012") or end with one ("Blade Runner 2049"), and taking the first would
	// steal it from the title and report the wrong year. Index 0 is never the year, or a
	// title that is just a year would come back empty and never be reaped.
	year := 0
	for i := len(words) - 1; i > 0; i-- {
		if n, err := strconv.Atoi(words[i]); err == nil && n >= 1900 && n <= 2100 {
			year = n
			words = words[:i]
			break
		}
	}
	return strings.Join(words, " "), year
}

func (e *MovieGoEngine) Name() string { return "movies" }

func (e *MovieGoEngine) Run(ctx context.Context) error {
	// The health job's film pass works on the same tree (P13b).
	for !movieTreeMu.TryLock() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	defer movieTreeMu.Unlock()
	// Deferred so an early return still persists what the run learned about dead
	// candidates. The nominal path saves before the closing phases too: this is the
	// backstop, not the only write.
	defer e.saveAllCaches()
	// Re-read every run: the unlink handler and the Library API add entries while the
	// process runs, and a release blacklisted since the start must not be picked again.
	if bl, ok := readBlacklist(e.blacklistStore, e.logger); ok {
		e.blacklist = bl
	}

	e.usenetRun = e.usenet != nil && e.usenet()
	e.upgrades = 0
	if !e.torrentIndexerOn() {
		// Nothing could be searched: no title is looked at, so none is cached or reaped.
		e.logger.Printf("[MovieSync] %v: discovery and the dead-title reaper skipped", errNoTorrentIndexer)
	} else if err := e.searchDiscovered(ctx); err != nil {
		return err
	}

	// Saved here, and again by the deferred call: what the run learned is on disk
	// before the long rehydrate/cleanup phases, which a SIGKILL would cut through.
	e.saveAllCaches()
	e.rehydrateMissingTorrents(ctx)
	e.cleanupOrphanedFiles(ctx)

	// Plex skips this without a section ID; Jellyfin skips it too, because each stub
	// written or removed was already reported to it.
	if err := e.mediasrv.RefreshLibrary(context.Background(), e.plexLib); err != nil {
		e.logger.Printf("[MovieSync] Warning: media server library refresh failed: %v", err)
	}

	return nil
}

// searchDiscovered searches the discovered titles and then the flagged ones discovery left out.
func (e *MovieGoEngine) searchDiscovered(ctx context.Context) error {
	e.logger.Printf("[MovieSync] Starting discovery...")
	movies, err := e.discoverMovies(ctx)
	if err != nil {
		return fmt.Errorf("discover movies: %w", err)
	}
	e.logger.Printf("[MovieSync] Discovered %d movies", len(movies))

	existingIndex, diskHashes := e.buildExistingMovieIndex()
	e.logger.Printf("[MovieSync] Existing index: %d movies, %d hashes on disk", len(existingIndex), len(diskHashes))
	e.sizeUnnamed(ctx, existingIndex)

	e.flagDeadTitles(existingIndex)

	created := 0
	for i, m := range movies {
		select {
		case <-ctx.Done():
			e.logger.Printf("[MovieSync] Stopped after %d/%d movies (%d created)", i, len(movies), created)
			return ctx.Err()
		default:
		}

		if e.processMovie(ctx, m, existingIndex, diskHashes) {
			created++
		}
		time.Sleep(mMovieProcessSleep)
	}

	e.reapFlaggedTitles(ctx, existingIndex, diskHashes)

	e.logger.Printf("[MovieSync] Processing complete: %d created out of %d discovered", created, len(movies))
	return nil
}

func (e *MovieGoEngine) discoverMovies(ctx context.Context) ([]tmdb.Movie, error) {
	cutoff := time.Now().AddDate(0, -6, 0).Format("2006-01-02")
	currentYear := time.Now().Year() + 1
	dateLTE := fmt.Sprintf("%d-12-31", currentYear)

	var all []tmdb.Movie
	seen := make(map[int]bool)

	endpoints := []func(context.Context) ([]tmdb.Movie, error){
		func(ctx context.Context) ([]tmdb.Movie, error) {
			return e.tmdb.DiscoverMovies(ctx, "en", cutoff, dateLTE, 12)
		},
		func(ctx context.Context) ([]tmdb.Movie, error) {
			return e.tmdb.DiscoverMovies(ctx, "it", cutoff, dateLTE, 3)
		},
		func(ctx context.Context) ([]tmdb.Movie, error) {
			return e.tmdb.DiscoverMoviesByRegion(ctx, "/movie/now_playing", "US", 1)
		},
		func(ctx context.Context) ([]tmdb.Movie, error) {
			return e.tmdb.DiscoverMoviesByRegion(ctx, "/movie/now_playing", "GB", 1)
		},
		func(ctx context.Context) ([]tmdb.Movie, error) {
			return e.tmdb.DiscoverMoviesByRegion(ctx, "/movie/popular", "US", 3)
		},
		func(ctx context.Context) ([]tmdb.Movie, error) {
			return e.tmdb.TrendingMovies(ctx, 1)
		},
	}

	for _, fn := range endpoints {
		movies, err := fn(ctx)
		if err != nil {
			continue
		}
		for _, m := range movies {
			if !seen[m.ID] && !e.exclLanguages[m.Language] {
				seen[m.ID] = true
				all = append(all, m)
			}
		}
	}

	// Rotten Tomatoes "Movies at Home": recent digital/streaming releases. Titles overlap only
	// ~20% with the TMDB endpoints above (checked 2026-07-13), so each one is resolved against
	// TMDB by title+year to fold into the same dedup/filter path as everything else.
	if e.rt != nil {
		if rtMovies, err := e.rt.FetchMoviesAtHome(ctx); err == nil {
			for _, rm := range rtMovies {
				m, err := e.tmdb.SearchMovieBest(ctx, rm.Title, rm.Year)
				if err != nil {
					continue
				}
				if !seen[m.ID] && !e.exclLanguages[m.Language] {
					seen[m.ID] = true
					all = append(all, m)
				}
			}
		}
	}

	return all, nil
}

type movieFile struct {
	path  string
	imdb  string
	hash  string
	score int
	// is4K is stored, not inferred from score: the 4K weight is user-configurable.
	is4K bool
	// size is the width and height of the video Jellyfin probed, read only for a film whose
	// release name states no resolution (sizeUnnamed); zero when unknown.
	size [2]int
}

func (e *MovieGoEngine) buildExistingMovieIndex() (map[string]movieFile, map[string]bool) {
	index := make(map[string]movieFile)
	diskHashes := make(map[string]bool)
	if _, err := os.Stat(e.moviesDir); err != nil {
		return index, diskHashes
	}

	filepath.Walk(e.moviesDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || !strings.HasSuffix(strings.ToLower(path), ".mkv") {
			return nil
		}
		// Collect hash8 from filename (last 8 hex chars before .mkv)
		if m := reMMKVHash8.FindStringSubmatch(info.Name()); len(m) >= 2 {
			diskHashes[strings.ToLower(m[1])] = true
		}
		data, err := os.ReadFile(path)
		if err != nil || len(data) > 10240 {
			return nil
		}

		var imdb string
		content := strings.TrimSpace(string(data))

		var url string
		// Try JSON format first (new Go format)
		if strings.HasPrefix(content, "{") {
			var obj map[string]interface{}
			if err := json.Unmarshal([]byte(content), &obj); err == nil {
				imdb, _ = obj["imdb"].(string)
				url, _ = obj["url"].(string)
			}
		} else {
			// Text format (old Python format): line 1 = URL, line 4 = IMDB ID
			lines := strings.SplitN(content, "\n", 4)
			if len(lines) >= 1 {
				url = strings.TrimSpace(lines[0])
			}
			if len(lines) >= 4 {
				imdb = strings.TrimSpace(lines[3])
			}
		}

		if imdb == "" {
			return nil
		}
		var hash string
		if m := reMHashURL.FindStringSubmatch(url); len(m) >= 2 {
			hash = strings.ToLower(m[1])
		}
		is4K := is4KName(info.Name())
		score := e.movieQuality(info.Name(), 0, is4K)
		if existing, ok := index[imdb]; !ok || score > existing.score {
			index[imdb] = movieFile{path: path, imdb: imdb, hash: hash, score: score, is4K: is4K}
		}
		return nil
	})

	return index, diskHashes
}

func (e *MovieGoEngine) processMovie(ctx context.Context, movie tmdb.Movie, existingIndex map[string]movieFile, diskHashes map[string]bool) bool {
	title := movie.Title
	if title == "" {
		title = movie.OriginalTitle
	}
	if title == "" {
		return false
	}

	// Blacklist check
	if e.isBlacklisted(title) {
		return false
	}

	// Resolve IMDB
	imdbID := e.resolveIMDB(ctx, movie.ID, title)
	if imdbID == "" {
		return false
	}

	year := 0
	if len(movie.ReleaseDate) >= 4 {
		year, _ = strconv.Atoi(movie.ReleaseDate[:4])
	}
	return e.evaluateTitle(ctx, imdbID, title, movie.ReleaseDate, year, existingIndex[imdbID], diskHashes)
}

// candidateBlocked reports what a candidate that fails the quality bar means for the
// title. The bar is the existing score plus the upgrade margin, and it is the user's: a
// dead stub never gets to win it, but it is never replaced by a downgrade either, it is
// dropped after the run. blocked alone (live stub) just parks the title.
func candidateBlocked(stubDead bool, candidateScore, existingScore int) (blocked, dropDead bool) {
	if float64(candidateScore) > float64(existingScore)*mMovieUpgradePct {
		return false, false
	}
	return true, stubDead
}

// evaluateTitle runs the candidate search for one title and acts on the result. It is
// separate from processMovie so a title the discovery feed never returns - anything
// older than the six-month window - can still be reached, which is the only way the
// reaper sees an aging library.
func (e *MovieGoEngine) evaluateTitle(ctx context.Context, imdbID, title, releaseDate string, year int, existing movieFile, diskHashes map[string]bool) bool {
	if ctx.Err() != nil {
		return false
	}
	// TTL recheck upgrade-aware: 1080p esistente → 6h (cerca upgrade 4K),
	// 4K esistente → 48h, nessun file → 24h.
	recheckTTL := recheckNoFileTTL
	if existing.path != "" {
		if existing.is4K {
			recheckTTL = recheckCacheTTL
		} else {
			recheckTTL = recheck1080pTTL
		}
	}

	reason := e.recheckCache[imdbID].Reason
	if reason == "filename_mismatch" || reason == "release_title_mismatch" {
		mode := e.movieFilenameCheck
		if reason == "release_title_mismatch" {
			mode = e.movieReleaseTitleCheck
		}
		if mode != "enforce" {
			delete(e.recheckCache, imdbID)
		} else if e.hp == nil && e.isInCache(e.recheckCache, imdbID, recheckTTL) {
			// The cooldown is for the syncs, dead stubs included, as upstream has it; the health
			// job's requests skip it, as they skip the negative caches below.
			return false
		}
	}

	// Check negative caches. A title flagged dead this run skips them: its stub is
	// unplayable, so a cached "nothing better" from a healthy release no longer applies,
	// and honouring it would make the reaper log a search it never ran. An undub request skips
	// them too: a cached "nothing better" says nothing of a non-dubbed release at equal quality.
	if !e.deadTitles[imdbID] && (e.hp == nil || !e.hp.undub) {
		if e.isInCache(e.noStreamsCache, imdbID, noStreamsCacheTTL) {
			return false
		}
		if e.isInCache(e.recheckCache, imdbID, recheckTTL) {
			return false
		}
		if e.isInCache(e.addFailCache, imdbID, addFailCacheTTL) {
			return false
		}
	}

	// Usenet only for a film the library lacks or holds as a dead stub (fork 3e13757): the
	// gate leaves the Usenet indexers out of the search, it filters nothing afterwards.
	usenetOK := e.usenetRun && (existing.path == "" || e.deadTitles[imdbID])

	// The home-release requirement keeps a film the library lacks from being filed off a
	// theatrical rip. A film already filed is upgraded or replaced whatever TMDB lists: many
	// older films have no digital or physical date there.
	if existing.path == "" && e.hp == nil && !movieHomeReleaseAllowed(ctx, e.movieRequireHomeRelease, imdbID, e.tmdb, e.logger) {
		return false
	}

	// Get streams
	e.logger.Printf("[MovieSync] Processing: %s (%s)", title, imdbID)
	candidates, search, err := e.getMovieStreams(ctx, imdbID, title, year, 0, usenetOK)
	if ctx.Err() != nil {
		return false
	}
	if err != nil {
		// A search that never completed says nothing about the title. Caching it would
		// hide the film for a day over a transient indexer timeout.
		e.logger.Printf("[MovieSync] Search failed for %s, not caching: %v", title, err)
		return false
	}
	if len(candidates) == 0 {
		// A Usenet search that failed while it found nothing says nothing either: resting the
		// film a day on half an answer would hide it from the next run (fork 3e13757).
		if usenetOK && !search.Strict {
			e.logger.Printf("[MovieSync] %s: the search was not answered in full, not caching", title)
			return false
		}
		// Completeness is what matters, not whether releases came back: every indexer
		// answering with nothing usable is a statement about the title, while one
		// indexer down is a statement about the search.
		e.dropDeadStub(ctx, imdbID, existing, search.Strict, search.HadRaw)
		if search.HadRaw {
			e.setCache(e.recheckCache, imdbID, CacheEntry{Title: title, Reason: "no_valid_stream", TS: time.Now().Unix()})
		} else {
			e.setCache(e.noStreamsCache, imdbID, CacheEntry{Title: title, TS: time.Now().Unix()})
		}
		return false
	}
	delete(e.noStreamsCache, imdbID)

	// Check if we already have this movie. The bar is the film's own release, scored for
	// quality alone, as the candidates are (gap G1): never by seeders on either side.
	existingPath := existing.path
	existingScore := e.incumbentScore(existing)

	// addFailed marks candidates the engine could not even take: their silence is
	// about us, not about the swarm, so the title must not be condemned for it.
	addFailed := false
	tried := make(map[string]bool, len(candidates))
	// unresolved counts links that gave no hash, resolved the candidates that had one,
	// whatever the gates then decided. As with the old up-front resolution, failed links
	// make the search inconclusive only when no candidate had a hash: an indexer that
	// never resolves must not keep the reaper off for good.
	unresolved, resolved := 0, 0
	// A Usenet candidate means Usenet may hold the film: its answer never drops a dead stub
	// (fork 3e13757). usenetDown stops the film's Usenet tries once Usenet is unavailable.
	usenetSeen, usenetDown := false, false
	// change is what replacing the film on disk reserved (P13b): given back unless a stub is
	// written.
	change := ""
	defer func() { e.releaseFilmChange(change) }()

	// file writes the film's stub from a candidate's torrent; true once it exists.
	file := func(c MovieStream, hash, magnet string, bestFile FileStat) bool {
		filename := e.buildMovieFilename(title, releaseDate, c)
		mkvPath := filepath.Join(e.moviesDir, filename)
		streamURL := fmt.Sprintf("%s/stream?link=%s&index=%d&play", e.gostorm.baseURL, hash, bestFile.ID)
		if !e.createMKV(mkvPath, streamURL, bestFile.Length, magnet, imdbID) {
			return false
		}
		change = "" // spent
		// The old release goes only once the new one exists: a failed create no
		// longer leaves the title with nothing.
		if existingPath != "" && existingPath != mkvPath {
			e.logger.Printf("[MovieSync] Upgrade: removing %s", filepath.Base(existingPath))
			e.removeStub(ctx, existingPath, existing.hash)
		}
		res := "4K"
		if !c.Is4K {
			res = "1080p"
		}
		// The title has a live release again: the flag must not survive, or a later
		// run with no candidates would drop the replacement we just created.
		delete(e.deadTitles, imdbID)
		// The index was built before the run: without this the reap pass, which
		// runs at the end with the same map, cannot see what the loop just wrote
		// and would add the very same release a second time.
		if len(hash) >= 8 {
			diskHashes[strings.ToLower(hash[len(hash)-8:])] = true
		}
		e.logger.Printf("[MovieSync] Created: %s (%s, %.1fGB, score:%d)", filename, res, float64(bestFile.Length)/1024/1024/1024, c.QualityScore)
		if c.Dubbed {
			e.logger.Printf("[MovieSync] %s: filed a dub (%s): no healthy non-dubbed release (search Strict)", title, strings.Join(c.Audio, ","))
		}
		e.setCache(e.recheckCache, imdbID, CacheEntry{Title: title, Reason: "processed", TS: time.Now().Unix()})
		return true
	}
	// held is the best candidate a speed probe found slow, still added: filed when nothing
	// else is (slowAllowed), dropped otherwise. probedSlow: some candidate was passed over as
	// slow, so the search found no live release only because it judged them too slow.
	var held *heldSlow
	probedSlow := false
	defer func() {
		if held != nil {
			_, _ = e.dropTorrent(ctx, held.hash)
		}
	}()
	// The health job's replacement of a film its speed probes found slow tries Usenet first.
	if e.hp != nil && e.hp.usenetFirst {
		usenetFirst(candidates, func(c MovieStream) bool { return c.Source == "usenet" })
	}

	filenameCheck := movieFilenameValidator{mode: e.movieFilenameCheck, imdb: imdbID, client: e.tmdb, logger: e.logger}
	filenameRejected, releaseTitleRejected := false, false

	// Try candidates
	for _, c := range candidates {
		if ctx.Err() != nil {
			return false
		}
		isUsenet := c.Source == "usenet"
		// A release the health job excludes (the incumbent, an unhealthy or failing one) says
		// nothing about what Usenet holds for the film.
		if e.hp != nil && c.Hash != "" && e.hp.exclude[c.Hash] {
			continue
		}
		usenetSeen = usenetSeen || isUsenet
		if c.Dubbed && !e.dubAllowed(imdbID, existingPath != "", search.Strict) {
			continue
		}
		// The health job's replacement of a dead, thin or slow film takes any healthy candidate:
		// the margin is for upgrades only (design P13b section 3, step 2), and an undub request
		// replaces a dub at any quality.
		if existingPath != "" && (e.hp == nil || !e.hp.replace && !e.hp.undub) {
			blocked, dropDead := candidateBlocked(e.deadTitles[imdbID], c.QualityScore, existingScore)
			if dropDead {
				// The stub cannot play, but the bar still applies: no candidate clears
				// it, so the post-loop drop removes the title instead of downgrading it.
				continue
			}
			if blocked {
				// Candidates come in priority order, availability included, so a
				// better release may still follow: the bar is quality alone.
				continue
			}
		}
		if isUsenet && usenetDown {
			continue
		}

		// Cheap hash gates first when the hash is known, so a skipped release costs no
		// fetch; a hashless one is resolved here, for the release about to be tried.
		if c.Hash != "" {
			if !isUsenet {
				resolved++
			}
			if e.skipMovieHash(c.Hash, tried, diskHashes) || replacedFrom("film:"+imdbID, c.Hash) {
				continue
			}
		}
		// Replacing the film on disk costs the day's budget, an upgrade the run's cap too:
		// reserved once, at the first candidate that clears the bar, before anything is fetched.
		if e.hp != nil {
			e.hp.offered = true
			if e.hp.dryRun {
				e.hp.planned = fmt.Sprintf("%s %s (score %d)", c.Source, firstLine(c.Title), c.QualityScore)
				return false
			}
		}
		if existingPath != "" && change == "" {
			k, ok := e.claimFilmChange(imdbID, title)
			if !ok {
				return false
			}
			change = k
		}
		hash, src, ok := fetchRelease(ctx, e.prowlarr, c.Hash, title, c.DownloadURL, e.logger.Printf)
		if !ok {
			unresolved++
			continue
		}
		if c.Hash == "" {
			resolved++
		}
		if c.Hash == "" && (e.skipMovieHash(hash, tried, diskHashes) || replacedFrom("film:"+imdbID, hash)) {
			continue
		}
		tried[hash] = true
		allowedRelease := filenameCheck.allowsRelease(ctx, e.movieReleaseTitleCheck, c.Title, hash)
		if ctx.Err() != nil {
			return false
		}
		if !allowedRelease {
			releaseTitleRejected = true
			continue
		}

		magnet := releaseMagnetFrom(ctx, e.gostorm, hash, title, src, e.logger.Printf)
		addedHash, confirmed, err := e.gostorm.AddTorrentConfirmed(ctx, magnet, title)
		if ctx.Err() != nil {
			return false
		}
		// Sonarr's grab loop (ProcessDownloadDecisions.cs, 03f822c782, lines 51-114 and
		// 196-227): a release that is not available is passed for the next one, with no cap;
		// once the download client is unavailable, no other release of that protocol is tried.
		if isUsenet && err != nil && !usenetUnavailable(err) {
			e.logger.Printf("[MovieSync] %s: Usenet release %s refused: %v", title, hash[:8], err)
			e.setCache(e.noMKVCache, hash, CacheEntry{Reason: "usenet_refused", TS: time.Now().Unix()})
			continue
		}
		if isUsenet && err != nil {
			e.logger.Printf("[MovieSync] %s: Usenet unavailable, no other Usenet release tried: %v", title, err)
			usenetDown = true
		}
		hash = addedHash
		if err != nil || hash == "" || !confirmed {
			// The engine refused the release, or answered without acknowledging it:
			// either way nothing was learned about the swarm.
			addFailed = true
			e.setCache(e.addFailCache, imdbID, CacheEntry{Title: title, Reason: "add_failed", TS: time.Now().Unix()})
			continue
		}
		delete(e.addFailCache, imdbID)

		maxWait := mMovieMetadataWait
		if c.Is4K {
			maxWait = mMovie4KMetadataWait
		}

		info, err := e.gostorm.GetTorrentInfo(ctx, hash, maxWait)
		if ctx.Err() != nil {
			return false
		}
		if err != nil {
			e.setCache(e.noMKVCache, hash, CacheEntry{Reason: "metadata_timeout", TS: time.Now().Unix()})
			_, _ = e.dropTorrent(ctx, hash)
			continue
		}

		videoFiles := e.filterVideoFiles(info.FileStats, c.Is4K)
		if len(videoFiles) == 0 {
			e.setCache(e.noMKVCache, hash, CacheEntry{Reason: "no_valid_files", TS: time.Now().Unix()})
			_, _ = e.dropTorrent(ctx, hash)
			continue
		}

		// The file named for this movie, never simply the largest: in a pack of films
		// the largest is another film.
		bestFile := library.MovieFile(videoFiles, title, year)
		if bestFile == nil {
			e.logger.Printf("[MovieSync] %s: cannot tell which file of %s is the movie, skipping it", title, c.Hash[:8])
			e.setCache(e.noMKVCache, hash, CacheEntry{Reason: "ambiguous_files", TS: time.Now().Unix()})
			_, _ = e.dropTorrent(ctx, hash)
			continue
		}
		allowed := filenameCheck.allows(ctx, bestFile.Path, c.Title, hash)
		if ctx.Err() != nil {
			return false
		}
		if !allowed {
			filenameRejected = true
			_, _ = e.dropTorrent(ctx, hash)
			continue
		}

		// A torrent is filed once a speed probe of the film found it fast enough to play.
		if slow := e.probeFilm(ctx, c, hash, *bestFile); slow != "" {
			probedSlow = true
			e.logger.Printf("[MovieSync] %s: %s probed slow (%s): the next candidate is tried", title, hash[:8], slow)
			if held == nil {
				held = &heldSlow{c: c, hash: hash, magnet: magnet, bestFile: *bestFile, slow: slow}
			} else {
				_, _ = e.dropTorrent(ctx, hash)
			}
			continue
		}

		if file(c, hash, magnet, *bestFile) {
			return true
		}

		_, _ = e.dropTorrent(ctx, hash)
	}

	if ctx.Err() != nil {
		return false
	}
	// Every candidate a probe passed over was slow: an absent or dead film takes the best of
	// them rather than nothing. Its slow probe is stored, so the health job probes it again
	// first.
	if held != nil && e.slowAllowed(imdbID, existingPath != "") {
		h := held
		held = nil
		if file(h.c, h.hash, h.magnet, h.bestFile) {
			e.logger.Printf("[MovieSync] %s: filed %s though its speed probe was slow: no other candidate was fast enough", title, h)
			return true
		}
		_, _ = e.dropTorrent(ctx, h.hash)
	}

	// Every candidate was exhausted without a live one: the stub points at a swarm
	// that cannot serve it. A live candidate would have returned above through the
	// ordinary upgrade path.
	// A drop without replacement needs every targeted indexer to have answered (Strict), and
	// no Usenet release in play; nor a candidate passed over only because its probe was slow.
	// Upstream's name checks: a release refused as another film counts as tried, one refused
	// only for its year keeps the stub, as the search's own name rule does.
	e.dropDeadStub(ctx, imdbID, existing, !addFailed && !usenetSeen && !probedSlow && !filenameCheck.yearRefused && search.Strict && (unresolved == 0 || resolved > 0), search.HadRaw)

	reason = "no_better_stream"
	if releaseTitleRejected {
		reason = "release_title_mismatch"
	}
	if filenameRejected {
		reason = "filename_mismatch"
	}
	e.setCache(e.recheckCache, imdbID, CacheEntry{Title: title, Reason: reason, TS: time.Now().Unix()})
	return false
}

type MovieStream struct {
	Title string
	Hash  string
	Is4K  bool
	// QualityScore is the release alone (resolution, HDR, audio, language, size): what an
	// upgrade compares. Availability is the seeder bonus, or the profile's usenet_score for a
	// Usenet release; Priority, their sum, orders the candidates.
	QualityScore int
	Availability int
	Priority     int
	Seeders      int
	SizeGB       float64
	DownloadURL  string // the indexer's link, for the .torrent of the release picked
	Source       string // "torrent" or "usenet"
	// Audio is what the name says of its audio languages; Dubbed and OrigEnglish its classes
	// (language_audio.go). They order the candidates, outside every score.
	Audio       []string
	Dubbed      bool
	OrigEnglish bool
}

// dubAllowed reports whether a dubbed candidate may be filed: only after a Strict search, for a
// film absent, or dead with the dub allowed (the health job allows it for a dead release only);
// never over a live release, never in an undub request. The candidates come sorted dubbed last,
// so every other has failed by then.
func (e *MovieGoEngine) dubAllowed(imdbID string, present, strict bool) bool {
	switch {
	case !strict || e.hp != nil && e.hp.undub:
		return false
	case !present:
		return true
	}
	return e.deadTitles[imdbID] && (e.hp == nil || e.hp.dubAllowed)
}

// getMovieStreams asks both indexers and scores their releases together. Stopping at the
// first source that yields anything hid better releases: the two carry different catalogues,
// and whichever answered first won regardless of quality.
//
// The error return means no search completed. It must stay distinct from "searched and found
// nothing", because the caller caches the latter for a day.
// streamSearch says what a search run actually established. HadRaw means releases
// came back at all; Complete means every configured indexer answered. Condemning a
// title needs Complete: with one indexer down, "no valid release" is a statement
// about the search, not about the title.
type streamSearch struct {
	HadRaw   bool
	Raw      int            // distinct releases the indexers returned, before the gates
	RawBy    map[string]int // releases each source returned (before dedup); absent when it failed
	Complete bool
	Strict   bool   // every targeted indexer answered (prowlarr.Status.Strict)
	Orig     string // the film's original language, "" when unknown
}

// errNoTorrentIndexer is the search error when Prowlarr is off and torrentio_url is empty.
// It is an error, not an empty answer: a search that asked nobody must not condemn a title
// or cache it as having no releases.
var errNoTorrentIndexer = errors.New("no torrent indexer is on (Prowlarr is off and torrentio_url is empty)")

// torrentIndexerOn reports whether the film search has a torrent indexer to ask.
func (e *MovieGoEngine) torrentIndexerOn() bool { return e.prowlarr != nil || e.torrentio.On() }

func (e *MovieGoEngine) getMovieStreams(ctx context.Context, imdbID, title string, year, tmdbID int, usenet bool) ([]MovieStream, streamSearch, error) {
	if !e.torrentIndexerOn() {
		return nil, streamSearch{}, errNoTorrentIndexer
	}
	var streams []prowlarr.Stream
	prowlarrOK, torrentioOK, prowlarrStrict := false, false, false
	rawBy := map[string]int{}
	// Only the film's releases count, as candidates and as evidence of what the indexers hold
	// (HadRaw): filmRef.owns, in classifyFilmStream.
	ref := e.filmRef(ctx, imdbID, title, year, tmdbID)

	if e.prowlarr != nil {
		// Releases listed without a hash keep it empty: only the one the loop picks is
		// resolved, and its hash gates (blacklist, caches, disk) run then. The gate
		// keeps HadRaw meaning what it did when every hash was resolved up front.
		keep := func(s prowlarr.Stream) bool {
			ms, _ := e.classifyFilmStream(s, ref)
			return ms != nil
		}
		ps, status, err := e.prowlarr.FetchQuery(ctx, prowlarr.Query{Type: "movie", IMDb: imdbID, Title: title, Year: year,
			ExtraTags: e.extraTags, NoUsenet: !usenet}, keep)
		complete := status.Complete
		prowlarrStrict = status.Strict
		if err != nil {
			e.logger.Printf("[MovieSync] Prowlarr search failed: %v", err)
		} else {
			// Partial answers still feed the candidate list, but they cannot make the
			// search complete: some of Prowlarr's own queries never ran.
			if !complete {
				e.logger.Printf("[MovieSync] Prowlarr answered partially for %s: search is not conclusive", imdbID)
			}
			prowlarrOK = complete
			rawBy["prowlarr"] = len(ps)
			streams = append(streams, ps...)
		}
	} else {
		prowlarrOK = true // not configured: nothing to fail
	}

	if !e.torrentio.On() || imdbID == "" {
		torrentioOK = true // off, or nothing to ask it by: nothing to fail
	} else if tioStreams, err := e.torrentio.FetchMovieStreams(ctx, imdbID); err != nil {
		e.logger.Printf("[MovieSync] Torrentio search failed: %v", err)
	} else {
		torrentioOK = true
		rawBy["torrentio"] = len(tioStreams)
		for _, s := range tioStreams {
			st := prowlarr.Stream{
				Name:     s.Name,
				Title:    s.Title,
				InfoHash: s.InfoHash,
				SizeGB:   float64(s.Size) / (1024 * 1024 * 1024),
			}
			if mine, _ := ref.owns(st); mine {
				streams = append(streams, st)
			}
		}
	}

	if !prowlarrOK && !torrentioOK {
		return nil, streamSearch{}, fmt.Errorf("every indexer search failed for %s", imdbID)
	}

	streams = dedupStreamsByHash(streams)
	// Raw releases seen: torrents only, as a Usenet answer never says a title exists or not.
	torrents := 0
	for _, s := range streams {
		if !s.IsUsenet() {
			torrents++
		}
	}
	passed := e.filterMovieStreams(streams, ref)
	// A refusal by name that may have been the film's (TMDB unanswered, or only the year
	// differed) leaves the search unable to condemn the film.
	inconclusive := ref.inconclusive()
	if inconclusive {
		e.logger.Printf("[MovieSync] %s: releases were refused by a name check that may be wrong (TMDB titles missing, or a year off): the search is not conclusive", title)
	}
	return passed, streamSearch{
		HadRaw:   torrents > 0,
		Raw:      len(streams),
		RawBy:    rawBy,
		Complete: prowlarrOK && torrentioOK,
		Strict:   e.prowlarr != nil && prowlarrStrict && prowlarrOK && torrentioOK && !inconclusive,
		Orig:     NormalizeLanguage(ref.orig),
	}, nil
}

// skipMovieHash reports a release the loop must not try: already tried under another
// listing, blacklisted, known to carry no playable file, or already on disk.
func (e *MovieGoEngine) skipMovieHash(hash string, tried, diskHashes map[string]bool) bool {
	hash = strings.ToLower(hash)
	if len(hash) < 8 || tried[hash] || (e.hp != nil && e.hp.exclude[hash]) {
		return true
	}
	if _, ok := e.blacklist.Hashes[hash]; ok {
		return true
	}
	if e.isInCache(e.noMKVCache, hash, noMKVCacheTTL) {
		return true
	}
	return diskHashes[hash[len(hash)-8:]]
}

// dedupStreamsByHash keeps the first occurrence of each infohash: the two indexers list the
// same releases, and a duplicate would be scored and attempted twice. A release still
// without its hash is keyed by its download link; the loop catches the duplicates its
// resolution reveals.
func dedupStreamsByHash(in []prowlarr.Stream) []prowlarr.Stream {
	seen := make(map[string]struct{}, len(in))
	out := make([]prowlarr.Stream, 0, len(in))
	for _, s := range in {
		k := strings.ToLower(s.InfoHash)
		if k == "" && s.DownloadURL != "" {
			k = "url:" + s.DownloadURL
		}
		if k == "" {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, s)
	}
	return out
}

func (e *MovieGoEngine) filterMovieStreams(streams []prowlarr.Stream, ref *filmRef) []MovieStream {
	rejectCounts := map[string]int{}
	var passed []MovieStream
	n4K := 0
	for _, s := range streams {
		c, reason := e.classifyFilmStream(s, ref)
		if c == nil {
			rejectCounts[reason]++
			continue
		}
		if c.Is4K {
			n4K++
		}
		passed = append(passed, *c)
	}

	if len(streams) > 0 {
		e.logger.Printf("[filter] streams=%d 4K=%d 1080p=%d rejected=%v",
			len(streams), n4K, len(passed)-n4K, rejectCounts)
	}

	// Dubbed releases last, then original-plus-English first; then Priority decides, and 4K only
	// breaks ties, so custom weights stay in control.
	sort.SliceStable(passed, func(i, j int) bool {
		if c := languageOrder(passed[i].Dubbed, passed[i].OrigEnglish, passed[j].Dubbed, passed[j].OrigEnglish); c != 0 {
			return c < 0
		}
		if passed[i].Priority != passed[j].Priority {
			return passed[i].Priority > passed[j].Priority
		}
		return passed[i].Is4K && !passed[j].Is4K
	})
	return passed
}

// incumbentScore is the quality the film's current release is compared at: its own release
// name scored as a candidate is, with no seeders, when it is known (every stub that is not
// 2160p is named _1080p, whatever the release was), else the stub name's. A CAM, telesync or
// screener scores 0, so any release replaces it (gap G9). A release name that states no
// resolution is scored at the resolution of the video Jellyfin probed (sizeUnnamed), as the TV
// backfill scores such rows; without one the stub name's score stands, never 0. So a 1080p
// incumbent is never upgraded (release-selection.md, "Threshold").
func (e *MovieGoEngine) incumbentScore(f movieFile) int {
	if f.path == "" || e.releaseFiles == nil || f.hash == "" {
		return f.score
	}
	name, _, ok := e.releaseFiles(f.hash)
	if !ok || name == "" {
		return f.score
	}
	// A CAM, telesync or screener, and an SD release (480p, 576p, DVDRip, SDTV), score 0: any
	// 1080p release upgrades them (release-selection.md, upgrades from the release name). The
	// source is read after the title and year, so the film Cam is no CAM.
	title, year := titleFromStubName(filepath.Base(f.path))
	if reMGarbage.MatchString(library.FilmTail(name, []string{title}, year)) || (reSDRes.MatchString(name) && !resolutionStatedHD(name)) {
		return 0
	}
	if !resolutionStated(name) {
		switch res := sizeResolution(f.size); res {
		case "":
			return f.score
		case "480p":
			return 0
		default:
			return e.movieQuality(name+" "+res, 0, res == "2160p")
		}
	}
	return e.movieQuality(name, 0, is4KName(name))
}

// sizeResolution reads a video's width and height as release-selection.md reads Jellyfin's
// sizes (health.is1080): a width of 1,800 or more, or a height of 1,000 or more, is 1080p, crops
// included; the same margin over 3840x2160 (3,600 or 2,000) is 2160p. Anything smaller is
// below 1080p ("480p": 720p is not told from SD this way). "" for no size.
func sizeResolution(size [2]int) string {
	switch {
	case size[0] <= 0 && size[1] <= 0:
		return ""
	case size[0] >= 3600 || size[1] >= 2000:
		return "2160p"
	case size[0] >= 1800 || size[1] >= 1000:
		return "1080p"
	}
	return "480p"
}

// sizeUnnamed asks Jellyfin, in one batch, for the video size of every film whose release name
// states no resolution, for incumbentScore. Without Jellyfin, or when it does not answer, the
// films keep their stub name's score.
func (e *MovieGoEngine) sizeUnnamed(ctx context.Context, index map[string]movieFile) {
	sizes := installedVideoSizes()
	if sizes == nil || e.releaseFiles == nil {
		return
	}
	var paths []string
	for _, f := range index {
		if f.hash == "" {
			continue
		}
		if name, _, ok := e.releaseFiles(f.hash); ok && name != "" && !resolutionStated(name) {
			paths = append(paths, f.path)
		}
	}
	if len(paths) == 0 {
		return
	}
	got, err := sizes(ctx, paths)
	if err != nil {
		e.logger.Printf("[MovieSync] Jellyfin did not answer for %d film(s) named with no resolution: they keep their stub's score: %v", len(paths), err)
		return
	}
	for id, f := range index {
		if sz, ok := got[f.path]; ok {
			f.size = sz
			index[id] = f
		}
	}
	e.logger.Printf("[MovieSync] %d film(s) named with no resolution, %d sized by Jellyfin", len(paths), len(got))
}

// classifyMovieStream is classifyFilmStream for no film in particular: the name is not checked,
// and its tags are read from its first year on.
func (e *MovieGoEngine) classifyMovieStream(s prowlarr.Stream) (*MovieStream, string) {
	return e.classifyFilmStream(s, nil)
}

// classifyFilmStream gates and scores a release for the film ref (nil: no film). A release of
// another film is refused first (filmRef.owns). CAM and the other low-quality sources, and the
// audio languages, are read after the title and year (filmRef.tail): Radarr reads the
// languages of a name with the title replaced (Parser.cs, ParseMovieTitle: simpleReleaseTitle,
// "A Movie"), and the film Cam is no CAM.
func (e *MovieGoEngine) classifyFilmStream(s prowlarr.Stream, ref *filmRef) (*MovieStream, string) {
	title := s.Title
	fullText := title + " " + s.Name
	if ref != nil {
		if mine, _ := ref.owns(s); !mine {
			return nil, "wrong_title"
		}
	}
	tagText := releaseText(s, ref.tail)

	if reMGarbage.MatchString(tagText) {
		return nil, "garbage"
	}
	if e.isBlacklisted(title) {
		return nil, "blacklist_title"
	}
	if _, ok := e.blacklist.Hashes[strings.ToLower(s.InfoHash)]; ok {
		return nil, "blacklist_hash"
	}

	// A Usenet release has no seeders: it skips min_seeders and gets the profile's Usenet
	// value as its availability (gap G10).
	seeders, availability := 0, e.weights.Usenet()
	if !s.IsUsenet() {
		seeders = e.extractMovieSeeders(title)
		if seeders < e.weights.MinSeeders {
			return nil, "low_seeders"
		}
		availability = min(seeders, e.weights.SeederCap)
	}

	is4K := is4KName(fullText)
	is1080p := !is4K && reM1080p.MatchString(fullText)
	is720p := !is4K && !is1080p && is720Name(fullText)

	switch {
	case is720p && e.weights.Res720p <= 0:
		return nil, "720p"
	case !is4K && !is1080p && !is720p:
		return nil, "resolution_unknown"
	}

	sizeGB := s.SizeGB

	// 4K: accept unknown size with penalty; 1080p: reject unknown
	if is4K {
		if sizeGB != 0 && (sizeGB < float64(e.weights.Min4KGB) || sizeGB > float64(e.weights.Max4KGB)) {
			return nil, "4k_size_oob"
		}
	} else {
		if sizeGB == 0 || sizeGB < float64(e.weights.Min1080pGB) || sizeGB > float64(e.weights.Max1080pGB) {
			return nil, "1080p_size_oob"
		}
	}

	quality := e.movieQuality(fullText, sizeGB, is4K)
	if quality+availability <= 0 {
		return nil, "zero_score"
	}

	audio := releaseAudio(tagText, ref.origLanguage())
	return &MovieStream{
		Audio:        audio.langs,
		Dubbed:       audio.dubbed(ref.origLanguage()),
		OrigEnglish:  audio.origEnglish(ref.origLanguage()),
		Title:        title,
		Hash:         strings.ToLower(s.InfoHash),
		Is4K:         is4K,
		QualityScore: quality,
		Availability: availability,
		Priority:     quality + availability,
		Seeders:      seeders,
		SizeGB:       sizeGB,
		DownloadURL:  s.DownloadURL,
		Source:       streamSource(s),
	}, ""
}

// movieQuality scores a release for quality alone with the engine's profile.
func (e *MovieGoEngine) movieQuality(text string, sizeGB float64, is4K bool) int {
	return movieQualityScore(text, sizeGB, is4K, e.weights, e.reITA)
}

// scoreMovieRelease scores a candidate with the movie profile, its seeders included. The
// watchlist handles movies only, so a scale of its own would just be a third set of numbers
// to keep in sync.
func scoreMovieRelease(text string, seeders int, sizeGB float64, is4K bool, w config.MovieWeights, preferredLang *regexp.Regexp) int {
	return movieQualityScore(text, sizeGB, is4K, w, preferredLang) + min(seeders, w.SeederCap)
}

// movieQualityScore is the quality part of the movie profile: resolution, HDR, audio, remux,
// language, size. No availability term: this is what upgrades compare (design Q2, rule 4).
func movieQualityScore(text string, sizeGB float64, is4K bool, w config.MovieWeights, preferredLang *regexp.Regexp) int {
	score := 0

	switch {
	case is4K:
		score += w.Res4K
	case is720Name(text):
		score += w.Res720p
	default:
		score += w.Res1080p
	}

	if reMDV.MatchString(text) {
		score += w.DolbyVision
	} else if reMHDR.MatchString(text) {
		score += w.HDR
	}

	if reMAtmos.MatchString(text) {
		score += w.Atmos
	} else if reM51.MatchString(text) {
		score += w.Audio51
	} else if reMStereo.MatchString(text) {
		score += w.StereoPenalty
	}

	if reMRemux.MatchString(text) {
		score += w.Remux
	}

	if preferredLang.MatchString(text) {
		score += w.PreferredLanguage
	}

	if sizeGB == 0 && is4K {
		score += w.UnknownSize4KPenalty
	}

	return score
}

func (e *MovieGoEngine) extractMovieSeeders(title string) int {
	m := reMSeeders.FindStringSubmatch(title)
	if len(m) > 1 {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return 0
}

func (e *MovieGoEngine) filterVideoFiles(files []FileStat, is4K bool) []FileStat {
	var valid []FileStat
	for _, f := range files {
		ext := strings.ToLower(filepath.Ext(f.Path))
		if ext != ".mkv" && ext != ".mp4" && ext != ".avi" && ext != ".mov" && ext != ".m4v" {
			continue
		}
		minSize := int64(e.weights.Min4KGB) * 1024 * 1024 * 1024
		maxSize := int64(e.weights.Max4KGB) * 1024 * 1024 * 1024
		if !is4K {
			minSize = int64(e.weights.Min1080pGB) * 1024 * 1024 * 1024
			maxSize = int64(e.weights.Max1080pGB) * 1024 * 1024 * 1024
		}
		if f.Length >= minSize && f.Length <= maxSize {
			valid = append(valid, f)
		}
	}
	return valid
}

func (e *MovieGoEngine) buildMovieFilename(title, releaseDate string, stream MovieStream) string {
	return library.BuildMovieFilename(library.MovieName{
		Title: title, ReleaseDate: releaseDate, ReleaseTitle: stream.Title,
		Is4K: stream.Is4K, Hash: stream.Hash,
	})
}

func (e *MovieGoEngine) sanitizeMovieFilename(s string) string {
	return library.SanitizeMovieName(s)
}

func (e *MovieGoEngine) resolveIMDB(ctx context.Context, tmdbID int, title string) string {
	// Check cache
	if entry, ok := e.imdbCache[strconv.Itoa(tmdbID)]; ok {
		if entry.IMDBID != "" {
			return entry.IMDBID
		}
	}

	imdbID, err := e.tmdb.ExternalIDs(ctx, tmdbID)
	if err != nil || imdbID == "" {
		return ""
	}

	e.imdbCache[strconv.Itoa(tmdbID)] = IMDBCacheEntry{
		IMDBID: imdbID,
		Title:  title,
		TS:     time.Now().Unix(),
	}

	return imdbID
}

func (e *MovieGoEngine) isBlacklisted(title string) bool {
	return e.blacklist.blocksMovieTitle(title)
}

// blocksMovieTitle matches a movie title against the squeezed blacklisted titles.
func (b BlacklistData) blocksMovieTitle(title string) bool {
	t := strings.ToLower(title)
	t = reMYear.ReplaceAllString(t, "")
	t = reMQuality.ReplaceAllString(t, "")
	normalized := reMNonWord.ReplaceAllString(t, "")

	for _, bt := range b.Titles {
		if bt == normalized {
			return true
		}
	}

	return false
}

// blocksHash says whether a release's info hash is blacklisted.
func (b BlacklistData) blocksHash(hash string) bool {
	_, ok := b.Hashes[strings.ToLower(strings.TrimSpace(hash))]
	return ok
}

func (e *MovieGoEngine) rehydrateMissingTorrents(ctx context.Context) {
	torrents, err := e.gostorm.ListTorrentRefs(ctx)
	if err != nil {
		return
	}
	activeHashes := make(map[string]bool)
	for _, t := range torrents {
		activeHashes[t.Hash] = true
	}

	filepath.Walk(e.moviesDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || !strings.HasSuffix(strings.ToLower(path), ".mkv") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}

		var url, magnet, imdbID string
		var size float64
		content := strings.TrimSpace(string(data))

		if strings.HasPrefix(content, "{") {
			var obj map[string]interface{}
			if err := json.Unmarshal(data, &obj); err != nil {
				return nil
			}
			url, _ = obj["url"].(string)
			magnet, _ = obj["magnet"].(string)
			size, _ = obj["size"].(float64)
			imdbID, _ = obj["imdb"].(string)
		} else {
			lines := strings.SplitN(content, "\n", 4)
			if len(lines) < 3 {
				return nil
			}
			url = strings.TrimSpace(lines[0])
			magnet = strings.TrimSpace(lines[2])
			if len(lines) > 1 {
				size, _ = strconv.ParseFloat(strings.TrimSpace(lines[1]), 64)
			}
			if len(lines) >= 4 {
				imdbID = strings.TrimSpace(lines[3])
			}
		}

		m := reMHashURL.FindStringSubmatch(url)
		if len(m) < 2 {
			return nil
		}
		hash := strings.ToLower(m[1])

		if activeHashes[hash] {
			return nil
		}

		if strings.HasPrefix(magnet, "magnet:?") {
			displayTitle := TitleFromFilename(info.Name())
			freshMagnet := BuildMagnet(hash, displayTitle, DefaultTrackers())
			if _, err := e.gostorm.AddTorrent(ctx, freshMagnet, displayTitle); err == nil {
				// Preserve the original imdb field — previously hardcoded to "", which silently
				// wiped dedup metadata on every rehydration and let buildExistingMovieIndex's
				// imdb=="" skip make the file invisible to future dedup checks (root cause of
				// duplicate movie files after a torrent expired and got rehydrated).
				e.createMKV(path, url, int64(size), freshMagnet, imdbID)
			}
		}

		return nil
	})
}

func (e *MovieGoEngine) cleanupOrphanedFiles(ctx context.Context) {
	torrents, err := e.gostorm.ListTorrentRefs(ctx)
	if err != nil {
		return
	}
	activeHashes := make(map[string]bool)
	for _, t := range torrents {
		activeHashes[t.Hash] = true
	}

	filepath.Walk(e.moviesDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || !strings.HasSuffix(strings.ToLower(path), ".mkv") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}

		var url string
		content := strings.TrimSpace(string(data))
		if strings.HasPrefix(content, "{") {
			var obj map[string]interface{}
			if err := json.Unmarshal(data, &obj); err != nil {
				return nil
			}
			url, _ = obj["url"].(string)
		} else {
			lines := strings.SplitN(content, "\n", 2)
			if len(lines) < 1 {
				return nil
			}
			url = strings.TrimSpace(lines[0])
		}

		m := reMHashURL.FindStringSubmatch(url)
		if len(m) < 2 {
			return nil
		}
		hash := strings.ToLower(m[1])
		if !activeHashes[hash] {
			e.removeStub(ctx, path, hash)
		}
		return nil
	})
}

func (e *MovieGoEngine) isInCache(cache map[string]CacheEntry, key string, ttl time.Duration) bool {
	entry, ok := cache[key]
	if !ok {
		return false
	}
	if time.Since(time.Unix(entry.TS, 0)) > ttl {
		delete(cache, key)
		return false
	}
	return true
}

func (e *MovieGoEngine) setCache(cache map[string]CacheEntry, key string, entry CacheEntry) {
	cache[key] = entry
}

func (e *MovieGoEngine) pruneExpiredCaches() {
	now := time.Now()

	for k, v := range e.noMKVCache {
		if now.Sub(time.Unix(v.TS, 0)) > noMKVCacheTTL {
			delete(e.noMKVCache, k)
		}
	}
	for k, v := range e.noStreamsCache {
		if now.Sub(time.Unix(v.TS, 0)) > noStreamsCacheTTL {
			delete(e.noStreamsCache, k)
		}
	}
	for k, v := range e.recheckCache {
		if now.Sub(time.Unix(v.TS, 0)) > recheckCacheTTL {
			delete(e.recheckCache, k)
		}
	}
	for k, v := range e.addFailCache {
		if now.Sub(time.Unix(v.TS, 0)) > addFailCacheTTL {
			delete(e.addFailCache, k)
		}
	}
}

func (e *MovieGoEngine) saveAllCaches() {
	e.saveNoMKVCache()
	saveMovieCache(e, "no_streams", e.noStreamsCache)
	saveMovieCache(e, "recheck", e.recheckCache)
	saveMovieCache(e, "add_fail", e.addFailCache)
	saveMovieCache(e, "imdb", e.imdbCache)
}

// loadNoMKVCache reads the hashes to skip from the state DB; without a DB (tests) the
// cache lives only inside one run.
func (e *MovieGoEngine) loadNoMKVCache() map[string]CacheEntry {
	if e.db == nil {
		return make(map[string]CacheEntry)
	}
	neg, err := e.db.LoadNegatives()
	if err != nil {
		e.logger.Printf("WARNING: could not read the negative cache from the state DB: %v", err)
		return make(map[string]CacheEntry)
	}
	out := make(map[string]CacheEntry, len(neg))
	for hash, entry := range neg {
		ts, err := time.Parse(time.RFC3339, entry.Timestamp)
		if err != nil {
			// An unparseable row is one skipped candidate, not a reason to drop the set.
			continue
		}
		out[hash] = CacheEntry{Reason: entry.Reason, TS: ts.Unix()}
	}
	return out
}

// saveNoMKVCache persists the set the run ends with.
func (e *MovieGoEngine) saveNoMKVCache() {
	if e.db == nil {
		return
	}
	now := time.Now()
	entries := make([]metadb.NegativeCacheEntry, 0, len(e.noMKVCache))
	for hash, entry := range e.noMKVCache {
		if now.Sub(time.Unix(entry.TS, 0)) > noMKVCacheTTL {
			// Expired in memory but never read again this run: writing it back would
			// resurrect the rows the hourly cleanup has just deleted.
			delete(e.noMKVCache, hash)
			continue
		}
		entries = append(entries, metadb.NegativeCacheEntry{
			Hash:      hash,
			Reason:    entry.Reason,
			Timestamp: time.Unix(entry.TS, 0).UTC().Format(time.RFC3339),
		})
	}
	if err := e.db.ReplaceNegatives(entries); err != nil {
		e.logger.Printf("WARNING: could not save the negative cache to the state DB: %v", err)
	}
}

func (e *MovieGoEngine) createMKV(path, streamURL string, fileSize int64, magnet, imdbID string) bool {
	return library.WriteStub(path, streamURL, fileSize, magnet, imdbID) == nil
}

// loadMovieCache reads one cache kind from the state DB; without a DB (tests), or when it
// cannot be read, the run starts with an empty cache, as with a missing file before.
func loadMovieCache[T any](e *MovieGoEngine, kind string) map[string]T {
	out := make(map[string]T)
	if e.db == nil {
		return out
	}
	docs, err := e.db.MovieCache(kind)
	if err != nil {
		e.logger.Printf("WARNING: could not read the %s cache from the state DB: %v", kind, err)
		return out
	}
	for k, doc := range docs {
		var v T
		if json.Unmarshal(doc, &v) == nil {
			out[k] = v
		}
	}
	return out
}

// saveMovieCache replaces one cache kind with what the run ends with.
func saveMovieCache[T any](e *MovieGoEngine, kind string, cache map[string]T) {
	if e.db == nil {
		return
	}
	docs := make(map[string][]byte, len(cache))
	for k, v := range cache {
		doc, err := json.Marshal(v)
		if err != nil {
			continue
		}
		docs[k] = doc
	}
	if err := e.db.ReplaceMovieCache(kind, docs); err != nil {
		e.logger.Printf("WARNING: could not save the %s cache to the state DB: %v", kind, err)
	}
}
