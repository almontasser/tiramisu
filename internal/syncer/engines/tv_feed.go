package engines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/library"
	"tiramisu/internal/metadb"
	"tiramisu/internal/prowlarr"
)

// TVFeedSyncer is the scheduler job tv_feed (P12c): every 15 minutes it reads the indexers'
// recent TV releases, as Sonarr's RSS sync does, and files the absent, aired episodes of the
// library's shows. It never upgrades: the daily syncs do.
type TVFeedSyncer struct{ engine *TVGoEngine }

// NewTVFeedSyncer builds the feed over the TV and anime trees, logging to tv_feed-sync.log.
func NewTVFeedSyncer(cfg TVSyncerConfig) *TVFeedSyncer {
	cfg.Name = "tv_feed"
	cfg.Mode = nil // both trees: the feed matches releases to any library show
	return &TVFeedSyncer{engine: NewTVSyncer(cfg).engine}
}

func (s *TVFeedSyncer) Name() string { return "tv_feed" }

func (s *TVFeedSyncer) Run(ctx context.Context) error {
	if err := s.engine.runFeed(ctx); err != nil {
		return fmt.Errorf("tv feed: %w", err)
	}
	return nil
}

// feedMarksKey stores each indexer's feed mark in the state DB's upstream cache; a mark older
// than dailyKeep is gone, and the indexer is read from its first page again (Sonarr's rule).
const feedMarksKey = "tv_feed:marks"

// feedShowRef is a library show a feed release names, or none (ok false) for one that is not
// in the library.
type feedShowRef struct {
	Show tmdb.TVShow `json:"show"`
	OK   bool        `json:"ok"`
}

// runFeed is one pass of the feed. It runs only while no TV or anime run or Library search
// holds the engines: those take hours, and the next pass is 15 minutes away.
func (e *TVGoEngine) runFeed(ctx context.Context) error {
	if e.prowlarr == nil {
		return nil
	}
	if !e.runMu.TryLock() {
		e.logger.Printf("[Feed] skipped: the engine is busy")
		return nil
	}
	defer e.runMu.Unlock()
	if !seriesMu.TryLock() {
		e.logger.Printf("[Feed] skipped: a TV or anime run is in progress")
		return nil
	}
	defer seriesMu.Unlock()

	t0 := time.Now()
	e.reloadBlacklist()
	e.processedThisRun = make(map[string]bool)
	e.stats = TVSyncStats{}
	e.deadEpisodeKeys = make(map[string]bool)
	e.deadPackHashes = make(map[string]bool)
	e.resetNumbering()
	if e.db != nil {
		reg, err := e.loadRegistry()
		if err != nil {
			return fmt.Errorf("read the episode registry: %w", err)
		}
		e.registry = reg
	}

	marks := e.loadFeedMarks()
	usenet := e.usenet != nil && (e.usenet(false) || e.usenet(true))
	if e.feedBackoff == nil {
		e.feedBackoff = newFeedBackoff(e.feedNow)
	}
	e.feedBackoff.begin()
	res, err := e.prowlarr.FetchRecentTV(ctx, marks, usenet, func(id int) bool { return e.feedBackoff.skip(id, e.logger.Printf) })
	if err != nil {
		return err
	}
	// A failed indexer waits Sonarr's escalating back-off, not the rest of the process: a
	// saturated link once timed every indexer out at once (2026-12-04).
	e.feedBackoff.end(res.Failed, e.logger.Printf)

	index := e.feedFolders()
	byShow := map[int][]prowlarr.Stream{}
	shows := map[int]tmdb.TVShow{}
	unknown := 0
	for _, s := range res.Streams {
		show, ok := e.feedShow(ctx, s, index)
		if !ok {
			unknown++
			continue
		}
		byShow[show.ID] = append(byShow[show.ID], s)
		shows[show.ID] = show
	}
	ids := make([]int, 0, len(byShow))
	for id := range byShow {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		e.feedFileShow(ctx, shows[id], byShow[id])
	}

	for id, m := range res.Marks {
		marks[id] = m
	}
	e.saveFeedMarks(marks)
	e.logger.Printf("[Feed] %d release(s), %d of library shows (%d show(s)), %d unknown: %d episode(s) filed in %s",
		len(res.Streams), len(res.Streams)-unknown, len(byShow), unknown, e.stats.EpisodesCreated, time.Since(t0).Round(time.Second))
	if e.stats.EpisodesCreated > 0 {
		if err := e.mediasrv.RefreshLibrary(context.Background(), e.plexTVLib); err != nil {
			e.logger.Printf("[Feed] media server refresh failed: %v", err)
		}
	}
	return nil
}

// feedFolders lists the library's show folders by normalized title, years aside, with their
// episodes: what a release without a TVDB id is matched to by name.
func (e *TVGoEngine) feedFolders() map[string][]libraryShow {
	var entries []metadb.EpisodeEntry
	if e.db != nil {
		entries, _ = e.db.AllEpisodes() // with the stored show ids, which name the show at once
	} else {
		for key, en := range e.registry {
			entries = append(entries, metadb.EpisodeEntry{EpisodeKey: key, FilePath: en.FilePath, Hash: en.Hash})
		}
	}
	out := map[string][]libraryShow{}
	for _, g := range libraryShowGroups(entries) {
		if !e.followsFolder(g.folder) {
			continue
		}
		name, _ := showQueryFromPath(g.entries[0].FilePath)
		if n := normalizeShowTitle(reShowYear.ReplaceAllString(name, " ")); n != "" {
			out[n] = append(out[n], g)
		}
	}
	return out
}

// feedShow finds the library show a release is of: by the TVDB id the indexer tagged it with
// (NZBGeek does), else by its name, which must be the show's exactly, years aside. False for a
// release of no library show, or of two shows of one name.
func (e *TVGoEngine) feedShow(ctx context.Context, s prowlarr.Stream, folders map[string][]libraryShow) (tmdb.TVShow, bool) {
	if s.TvdbID > 0 {
		ref, ok := e.feedTVDB(ctx, s.TvdbID)
		if !ok || !ref.OK {
			return tmdb.TVShow{}, false
		}
		name := ref.Show.Name
		if name == "" {
			name = ref.Show.OriginalName
		}
		if _, err := os.Stat(library.ShowDir(e.showDir(ref.Show), name, ref.Show.FirstAirDate)); err != nil {
			return tmdb.TVShow{}, false
		}
		return ref.Show, true
	}
	name := firstLine(s.Title)
	if m := reTVAirDate.FindStringSubmatchIndex(name); m != nil {
		name = name[:m[2]]
	}
	groups := folders[showPrefixFromFilename(name)]
	if len(groups) != 1 {
		return tmdb.TVShow{}, false
	}
	g := groups[0]
	if show, ok := e.feedFolderShow(g.folder); ok {
		return show, show.ID != 0
	}
	show, ok := e.libraryShowIdentity(ctx, g)
	e.feedFolderShows.Store(g.folder, show)
	return show, ok
}

func (e *TVGoEngine) feedFolderShow(folder string) (tmdb.TVShow, bool) {
	v, ok := e.feedFolderShows.Load(folder)
	if !ok {
		return tmdb.TVShow{}, false
	}
	return v.(tmdb.TVShow), true
}

// feedTVDB resolves a TVDB id to its TMDB show, kept in the state DB's upstream cache for
// dailyKeep: about a hundred ids come back every pass.
func (e *TVGoEngine) feedTVDB(ctx context.Context, tvdb int) (feedShowRef, bool) {
	key := "tv_feed:tvdb:" + strconv.Itoa(tvdb)
	if v, ok := e.feedFolderShows.Load(key); ok {
		return v.(feedShowRef), true
	}
	if e.db != nil {
		if b, ok := e.db.CacheGet(key, dailyKeep); ok {
			var ref feedShowRef
			if json.Unmarshal(b, &ref) == nil {
				e.feedFolderShows.Store(key, ref)
				return ref, true
			}
		}
	}
	show, err := e.tmdb.FindTVByTVDB(ctx, tvdb)
	if err != nil && !isNotFound(err) {
		return feedShowRef{}, false // TMDB down: ask again next pass
	}
	ref := feedShowRef{Show: show, OK: err == nil && show.ID != 0}
	e.feedFolderShows.Store(key, ref)
	if e.db != nil {
		if b, err := json.Marshal(ref); err == nil {
			e.db.CachePut(key, b)
		}
	}
	return ref, true
}

// feedFileShow files the absent, aired episodes the releases of one show carry, through the
// sync's own single-episode path: the same gates, size floor, show check and numbering guard.
func (e *TVGoEngine) feedFileShow(ctx context.Context, show tmdb.TVShow, streams []prowlarr.Stream) {
	ids, err := e.tmdb.TVExternalIDSet(ctx, show.ID)
	if err != nil || ids.IMDb == "" {
		return
	}
	details, err := e.tmdb.TVDetails(ctx, show.ID)
	if err != nil {
		return
	}
	name := show.Name
	if name == "" {
		name = show.OriginalName
	}
	e.showMinutes, e.showOrig, e.showSeasons = details.RuntimeMinutes(), details.OriginalLanguage, tmdbSeasons(details)
	usenet := e.usenet != nil && e.usenet(e.isAnimeShow(show))
	var kept []prowlarr.Stream
	for _, s := range streams {
		if !s.IsUsenet() || usenet {
			kept = append(kept, s)
		}
	}
	ref := e.showRef(ctx, ids.TVDB, ids.IMDb, show.ID, details)
	ref.wrongYear = nil // the feed condemns nothing
	kept = e.keepShowReleases(kept, ref, name)
	ref.namesakes.report(e.logger.Printf, name)
	airedEps := map[int]int{}
	for _, sd := range details.Seasons {
		if sd.SeasonNumber > 0 && sd.EpisodeCount > 0 {
			airedEps[sd.SeasonNumber] = sd.EpisodeCount
		}
	}
	if next := details.NextEpisodeToAir; next != nil && next.EpisodeNumber > 0 {
		// TMDB may still list as next the episode that aired today, whose release the feed
		// is carrying now: it counts as aired once its date is not after today.
		aired := next.EpisodeNumber - 1
		if d, err := time.Parse("2006-01-02", next.AirDate); err == nil && !d.After(time.Now().UTC()) {
			aired = next.EpisodeNumber
		}
		airedEps[next.SeasonNumber] = aired
	}
	numSeasons := max(details.NumberOfSeasons, 1)
	// A feed release is recent: a dated one is not a backfill.
	e.usenetDatedAfter = time.Unix(0, 0)
	e.showNumbers, e.datedSeen, e.usenetDown = map[int]*seasonNumbers{}, false, false
	nb := tvNumbering{details: details, showKey: library.ShowKey(name, show.FirstAirDate),
		numbering: func(season int) *seasonNumbers { return e.seasonNumbering(ctx, show.ID, season) }}
	cands := e.classifyAndFilter(kept, 1, numSeasons, airedEps, nb)
	sort.SliceStable(cands, func(i, j int) bool { return lessTVStream(cands[i], cands[j]) })

	e.lockedSeasons, e.absoluteOnly = map[int]bool{}, map[int]int{}
	e.triedHashes = map[string]bool{}
	e.slowCands = nil
	// An episode every release of which probed slow takes the best of them rather than nothing
	// (it is absent: the feed files nothing else).
	defer func() {
		e.stats.EpisodesCreated += e.fileSlowCandidates(ctx, name, ids.IMDb, e.showDir(show), show.FirstAirDate, ref.titles)
	}()
	e.unresolvedSeasons, e.resolvedSeasons = map[int]bool{}, map[int]bool{}
	folder := filepath.Base(library.ShowDir(e.showDir(show), name, show.FirstAirDate))
	checked := map[int]bool{}
	for _, c := range cands {
		if ctx.Err() != nil {
			return
		}
		if c.IsFullpack || c.EpisodeNum <= 0 || c.Season <= 0 {
			continue // the feed files single new episodes; packs are the daily syncs'
		}
		if c.Dubbed {
			continue // never a dub: the daily sync files one after a full search, if nothing else
		}
		if !checked[c.Season] {
			checked[c.Season] = true
			if why := e.seasonNumberingDiffers(nb.showKey, c.Season, e.showNumbers[c.Season]); why != "" {
				noteRefile(folder, c.Season, why)
				e.lockedSeasons[c.Season] = true
				e.logger.Printf("[Feed] %s S%02d left for a hand re-file: %s", name, c.Season, why)
			}
		}
		key := e.episodeKey(name, show.FirstAirDate, c.Season, c.EpisodeNum)
		if _, present := e.registry[key]; present || e.processedThisRun[key] {
			continue // never an upgrade: only an absent episode
		}
		// A release the feed already tried stays on the indexer's first page for a while:
		// trying it every 15 minutes would cost a metadata wait, or an NZB grab, each time.
		if at, ok := e.feedTried[c.Hash]; ok && c.Hash != "" && time.Since(at) < usenetRefusedTTL {
			continue
		}
		n, tried := e.processSingle(ctx, name, ids.IMDb, e.showDir(show), c, show.FirstAirDate, ref.titles)
		e.stats.EpisodesCreated += n
		if tried && n == 0 && c.Hash != "" && !e.usenetDown {
			if e.feedTried == nil {
				e.feedTried = map[string]time.Time{}
			}
			e.feedTried[c.Hash] = time.Now()
		}
	}
}

func isNotFound(err error) bool { return errors.Is(err, tmdb.ErrNotFound) }

func (e *TVGoEngine) loadFeedMarks() map[int]prowlarr.FeedMark {
	marks := map[int]prowlarr.FeedMark{}
	if e.db == nil {
		for k, v := range e.feedMarks {
			marks[k] = v
		}
		return marks
	}
	if b, ok := e.db.CacheGet(feedMarksKey, dailyKeep); ok {
		_ = json.Unmarshal(b, &marks)
	}
	return marks
}

func (e *TVGoEngine) saveFeedMarks(marks map[int]prowlarr.FeedMark) {
	if e.db == nil {
		e.feedMarks = marks
		return
	}
	if b, err := json.Marshal(marks); err == nil {
		e.db.CachePut(feedMarksKey, b)
	}
}
