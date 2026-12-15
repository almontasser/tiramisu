package engines

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"tiramisu/internal/library"
	"tiramisu/internal/metadb"
)

// The health job's ways into the engines (P13b): one season of a show, or one film, searched
// as the sync searches it, with the job's exclusions and its dry run. The job decides what to
// search and what to drop; the engines file, compare, reserve the budget and keep the
// numbering rule as for any sync.

// tvHealthPass is the state of a health pass over one season.
type tvHealthPass struct {
	dryRun bool
	// noSkip searches a season the season skip would pass over (protectedScore): an upgrade
	// pass is for seasons the routine sync counts complete.
	noSkip bool
	// offered: a candidate reached the claim for the key; offeredSeasons: a pack was offered
	// for the season, which may hold any of its episodes.
	offered        map[string]bool
	offeredSeasons map[int]bool
	// planned is what a dry run would file, by episode key; usenet the planned Usenet ones.
	planned map[string]string
	usenet  map[string]bool
	// undub: an undub request, which never files a dub. dubAllowed: the dead rows a
	// replacement may file a dub over (nil outside Season: every dead row).
	undub      bool
	dubAllowed map[string]bool
	// usenetFirst tries the Usenet singles before the packs: the release replaced was found
	// slow by its speed probes.
	usenetFirst bool
	// replace: a Replace request, whose episodes are tried until a candidate files, past
	// tvSinglesLimit, up to until (zero: no limit).
	replace bool
	until   time.Time
	// tried: a candidate for the key was tried and the failure was the candidate's own;
	// passedOver: one was left untried (until passed, Usenet unavailable). A key passed over and
	// never tried was not searched to an end: SeasonResult.Deferred.
	tried, passedOver map[string]bool
	// cut: until passed with releases of the season left.
	cut bool
}

// late reports that the pass's time is up.
func (p *tvHealthPass) late() bool {
	if p == nil || p.until.IsZero() || time.Now().Before(p.until) {
		return false
	}
	p.cut = true
	return true
}

// unhealthyKey reports a key the health job asked to replace, not replaced yet.
func (e *TVGoEngine) unhealthyKey(key string) bool {
	return e.hp != nil && e.hp.replace && e.deadEpisodeKeys[key]
}

// singleSpent reports whether a single is left untried: past the pass's time, or past
// tvSinglesLimit tries, which the episodes the health job replaces neither count in nor stop at
// (Sonarr's grab loop goes down an episode's releases until one is grabbed). Left untried, an
// unhealthy episode is noted, so the job searches it again on its next run.
func (e *TVGoEngine) singleSpent(key string, tries int) bool {
	if e.hp.late() {
		e.passOver(key)
		return true
	}
	return tries >= tvSinglesLimit && !e.unhealthyKey(key)
}

// passOver notes a candidate for an unhealthy episode left untried, unless the episode was
// settled already or the candidate is a dub it may not take.
func (e *TVGoEngine) passOver(key string) {
	if e.unhealthyKey(key) && !e.processedThisRun[key] && (!e.dubPass || e.dubKeyAllowed(key)) {
		e.hp.passedOver[key] = true
	}
}

// noteTried notes that a candidate for key was tried to an end.
func (e *TVGoEngine) noteTried(key string) {
	if e.hp != nil && e.hp.tried != nil {
		e.hp.tried[key] = true
	}
}

func (p *tvHealthPass) plan(e *TVGoEngine, key string, s TVStream) {
	p.planned[key] = fmt.Sprintf("%s %s (score %d)", s.Source, firstLine(s.Title), s.QualityScore)
	p.usenet[key] = s.Source == "usenet"
	e.logger.Printf("    would file %s over %s", p.planned[key], key)
}

// packOffered notes a pack for its season; in a dry run it is planned, not fetched (its files
// are unknown until it is), and true says so.
func (p *tvHealthPass) packOffered(e *TVGoEngine, s TVStream) bool {
	p.offeredSeasons[s.Season] = true
	if !p.dryRun {
		return false
	}
	e.logger.Printf("    would try the pack %s for season %d (score %d)", firstLine(s.Title), s.Season, s.QualityScore)
	return true
}

// HealthTV is the TV engine the health job drives, over both trees.
type HealthTV struct{ e *TVGoEngine }

// NewHealthTV builds it; it logs to health-sync.log.
func NewHealthTV(cfg TVSyncerConfig) *HealthTV {
	cfg.Name, cfg.Mode, cfg.MaxUpgrades = "health", nil, nil
	return &HealthTV{e: NewTVSyncer(cfg).engine}
}

// Begin takes the series trees for a pass, waiting for a TV or anime run or a Library search
// as a scheduled run does, and loads the registry. end releases them.
func (h *HealthTV) Begin(ctx context.Context) (end func(), err error) {
	e := h.e
	e.runWaiting.Store(true)
	for !e.runMu.TryLock() {
		select {
		case <-ctx.Done():
			e.runWaiting.Store(false)
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	e.runWaiting.Store(false)
	for !seriesMu.TryLock() {
		select {
		case <-ctx.Done():
			e.runMu.Unlock()
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	e.reloadBlacklist()
	e.processedThisRun = make(map[string]bool)
	e.stats = TVSyncStats{}
	e.deadEpisodeKeys = make(map[string]bool)
	e.deadPackHashes = make(map[string]bool)
	e.resetNumbering()
	// The registry as stored, as the feed reads it: prepareRegistry would adopt stubs and drop
	// ghost rows, which a dry run must not, and the job works on stored rows only.
	if e.db != nil {
		reg, err := e.loadRegistry()
		if err != nil {
			seriesMu.Unlock()
			e.runMu.Unlock()
			return nil, err
		}
		e.registry = reg
	}
	return func() {
		e.hp = nil
		seriesMu.Unlock()
		e.runMu.Unlock()
	}, nil
}

// SeasonRequest is one season of one show for the health job.
type SeasonRequest struct {
	// Entries are the rows to replace or upgrade (keys, paths, hashes, show ids).
	Entries []metadb.EpisodeEntry
	Season  int
	// Replace counts the entries absent, so any healthy candidate replaces them (no margin);
	// false compares them at their stored score with the upgrade margin.
	Replace bool
	// Exclude are releases never filed: the incumbents, the unhealthy and failing ones, the bad
	// hashes and those an episode was replaced from before.
	Exclude []string
	DryRun  bool
	// Scores are the entries' scores to compare at for this search, by key: the backfill's,
	// stored after Begin loaded the registry, or in a dry run computed and not stored.
	Scores map[string]int
	// Undub counts the entries absent, as Replace does, but spends the upgrade budget and never
	// files a dub: they are filed dubs, replaced by any non-dubbed release.
	Undub bool
	// DubAllowed lets a replacement file a dub over an entry when no other release is healthy:
	// true for the entries whose release is dead.
	DubAllowed map[string]bool
	// UsenetFirst tries the Usenet releases before the torrents: every entry's release was found
	// slow by its speed probes, and a torrent candidate must pass a probe before it is filed.
	UsenetFirst bool
	// Until ends the tries of a Replace request, zero for none: the episodes not tried by then
	// are Deferred.
	Until time.Time
}

// SeasonResult is what the search did.
type SeasonResult struct {
	Show   string // the show's folder
	Locked string // why the season is left for a hand re-file, "" when it is not
	// Strict: every targeted indexer answered; Complete: every source that should have did;
	// RawSeen: releases naming the season came back at all (upstream's drop conditions).
	Strict, Complete, RawSeen bool
	// Replaced maps the keys now filed from another release to it; Planned, in a dry run, what
	// would be filed; Offered, the keys some candidate was offered for (a pack offered counts
	// for its whole season); Usenet, the keys replaced or planned from Usenet.
	Replaced map[string]string
	Planned  map[string]string
	Offered  map[string]bool
	Usenet   map[string]bool
	// Deferred are the keys with a candidate none of which was tried, for want of time or of
	// Usenet: nothing is known of them, so they are neither stamped nor dropped.
	Deferred map[string]bool
}

// Season searches one season of a show; the caller holds Begin.
func (h *HealthTV) Season(ctx context.Context, req SeasonRequest) (SeasonResult, error) {
	e := h.e
	res := SeasonResult{Replaced: map[string]string{}, Planned: map[string]string{}, Offered: map[string]bool{}, Usenet: map[string]bool{}, Deferred: map[string]bool{}}
	entries := e.focusEntries(req.Entries)
	show, _, err := e.resolveShow(ctx, entries)
	if err != nil {
		return res, err
	}
	name := show.Name
	if name == "" {
		name = show.OriginalName
	}
	res.Show = filepath.Base(library.ShowDir(e.showDir(show), name, show.FirstAirDate))
	e.deadEpisodeKeys = make(map[string]bool)
	e.undubKeys = make(map[string]bool)
	e.deadPackHashes = make(map[string]bool)
	for _, h := range req.Exclude {
		e.deadPackHashes[strings.ToLower(h)] = true
	}
	for _, en := range entries {
		if req.Replace && en.EpisodeKey != "" {
			e.deadEpisodeKeys[en.EpisodeKey] = true
		}
		if req.Undub && en.EpisodeKey != "" {
			e.undubKeys[en.EpisodeKey] = true
		}
		e.deadPackHashes[strings.ToLower(en.Hash)] = true
	}
	// Every health search is searched: the season skip is the routine sync's (protectedScore),
	// and a season with more rows than TMDB counts stays "complete" with its dead rows out.
	e.processedThisRun = make(map[string]bool)
	e.hp = &tvHealthPass{dryRun: req.DryRun, noSkip: true, offered: map[string]bool{},
		offeredSeasons: map[int]bool{}, planned: map[string]string{}, usenet: map[string]bool{},
		undub: req.Undub, dubAllowed: map[string]bool{}, usenetFirst: req.UsenetFirst,
		replace: req.Replace, until: req.Until, tried: map[string]bool{}, passedOver: map[string]bool{}}
	for k, ok := range req.DubAllowed {
		e.hp.dubAllowed[k] = ok
	}
	defer func() { e.hp, e.undubKeys = nil, nil }()
	before := map[string]string{}
	for _, en := range entries {
		before[en.EpisodeKey] = strings.ToLower(e.registry[en.EpisodeKey].Hash)
	}
	for k, score := range req.Scores {
		if en, ok := e.registry[k]; ok {
			defer func(k string, was int) {
				if cur, ok := e.registry[k]; ok && cur.Hash == en.Hash {
					cur.QualityScore = was
					e.registry[k] = cur
				}
			}(k, en.QualityScore)
			en.QualityScore = score
			e.registry[k] = en
		}
	}
	searched := e.processShow(ctx, show, req.Season)
	st := searched[req.Season]
	res.Strict, res.Complete, res.RawSeen = st.Strict, st.Complete, st.RawSeen
	if e.lockedSeasons[req.Season] {
		res.Locked = RefileSeasons(res.Show)[req.Season]
		if res.Locked == "" {
			res.Locked = "its episodes are numbered otherwise than TMDB numbers them"
		}
	}
	for _, en := range entries {
		k := en.EpisodeKey
		if now := strings.ToLower(e.registry[k].Hash); now != "" && now != before[k] {
			res.Replaced[k] = now
		}
		if p, ok := e.hp.planned[k]; ok {
			res.Planned[k] = p
			res.Usenet[k] = e.hp.usenet[k]
		}
		if res.Replaced[k] == "" && !e.hp.tried[k] && (e.hp.passedOver[k] || e.hp.cut) {
			res.Deferred[k] = true
		}
		res.Offered[k] = e.hp.offered[k] || e.hp.offeredSeasons[seasonFromEpisodeKey(k)]
	}
	// A dead row not replaced keeps counting as absent for nothing: the next season starts clean.
	for _, en := range entries {
		delete(e.deadEpisodeKeys, en.EpisodeKey)
	}
	return res, nil
}

// RowLocked says why a row may not be replaced or dropped automatically (design Q3), "" when it
// may; the caller holds Begin.
func (h *HealthTV) RowLocked(key string) string {
	if why := h.e.rowLocked(key); why != "" {
		return why
	}
	if why := h.e.seasonNumberingDiffers(showKeyOfEpisodeKey(key), seasonFromEpisodeKey(key), nil); why != "" {
		return why
	}
	return ""
}

// NoteRefile lists a season for a hand re-file on the series drawer (P12's list).
func (h *HealthTV) NoteRefile(folder string, season int, why string) { noteRefile(folder, season, why) }

// Drop removes a dead episode no release replaced and records it as a gap (repairEpisodeGaps
// tries it again; P5 holds its watch state until a release replaces it). The caller reserved
// the change and holds Begin.
func (h *HealthTV) Drop(ctx context.Context, key string) error {
	e := h.e
	cur, ok := e.registry[key]
	if !ok {
		return errors.New("not in the registry")
	}
	e.removeStubFile(cur.FilePath)
	delete(e.registry, key)
	if e.db != nil {
		row, _, _ := e.db.GetEpisode(key)
		imdb := ""
		if row != nil {
			imdb = row.ShowIMDB
		}
		if err := e.db.DeleteEpisode(key); err != nil {
			return err
		}
		if err := e.db.RecordEpisodeGap(metadb.EpisodeGap{EpisodeKey: key, ShowIMDB: imdb,
			Season: seasonFromEpisodeKey(key), FilePath: cur.FilePath, DeadHash: cur.Hash}); err != nil {
			return err
		}
	}
	// The torrent goes once no stub cites it (the release guard checks).
	if _, err := e.dropTorrent(ctx, cur.Hash); err != nil {
		e.logger.Printf("[Health] WARNING: failed to remove torrent %s: %v", cur.Hash[:min(8, len(cur.Hash))], err)
	}
	return nil
}

// movieHealthPass is the state of a health search for one film.
type movieHealthPass struct {
	dryRun  bool
	replace bool            // a dead, thin or slow film: any healthy candidate, no margin
	exclude map[string]bool // releases never filed
	offered bool            // a candidate reached the add
	strict  bool            // the search was conclusive
	planned string

	// undub: a dubbed film, replaced by any non-dubbed candidate, no margin, never a dub.
	// dubAllowed lets a replacement file a dub when nothing else is healthy: a dead film only.
	undub, dubAllowed bool
	// usenetFirst tries the Usenet candidates first (FilmRequest.UsenetFirst).
	usenetFirst bool
}

func (p *movieHealthPass) searched(conclusive bool) { p.strict = p.strict || conclusive }

// movieTreeMu keeps the health job's film pass and the movie sync off the movies tree at once.
var movieTreeMu sync.Mutex

// HealthMovies is the movie engine the health job drives.
type HealthMovies struct {
	e     *MovieGoEngine
	index map[string]movieFile
	disk  map[string]bool
}

// NewHealthMovies builds it; it logs to movies-sync.log.
func NewHealthMovies(cfg MoviesSyncerConfig) *HealthMovies {
	cfg.MaxUpgrades = nil
	return &HealthMovies{e: NewMoviesSyncer(cfg).engine}
}

// Begin takes the movies tree for a pass and indexes it; end releases it.
func (h *HealthMovies) Begin(ctx context.Context) (end func(), err error) {
	for !movieTreeMu.TryLock() {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	e := h.e
	if bl, ok := readBlacklist(e.blacklistStore, e.logger); ok {
		e.blacklist = bl
	}
	e.usenetRun = e.usenet != nil && e.usenet()
	e.upgrades = 0
	e.deadTitles = make(map[string]bool)
	h.index, h.disk = e.buildExistingMovieIndex()
	e.sizeUnnamed(ctx, h.index)
	// The movie sync's negative caches are its own: this engine keeps what it learns in memory,
	// and the job's week between tries does the rest.
	return func() {
		e.hp = nil
		movieTreeMu.Unlock()
	}, nil
}

// FilmRequest is one film for the health job.
type FilmRequest struct {
	IMDB    string
	Replace bool     // dead, thin or slow: any healthy candidate; false: an upgrade, with the margin
	Exclude []string // as SeasonRequest.Exclude
	DryRun  bool
	// Undub replaces a filed dub with any non-dubbed release, spending the upgrade budget.
	Undub bool
	// DubAllowed lets a replacement file a dub when no other release is healthy: a dead film.
	DubAllowed bool
	// UsenetFirst tries the Usenet candidates before the torrents (SeasonRequest.UsenetFirst).
	UsenetFirst bool
}

// FilmResult is what the search did.
type FilmResult struct {
	Replaced bool
	Strict   bool // the search was conclusive
	Offered  bool // some candidate reached the add
	Planned  string
	Usenet   bool // replaced or planned from Usenet
}

// Film searches one film of the index; the caller holds Begin.
func (h *HealthMovies) Film(ctx context.Context, req FilmRequest) (FilmResult, error) {
	e := h.e
	cur, ok := h.index[req.IMDB]
	if !ok || cur.path == "" {
		return FilmResult{}, errors.New("no stub of this film")
	}
	title, year := titleFromStubName(filepath.Base(cur.path))
	if title == "" {
		return FilmResult{}, errors.New("no title in the stub's name")
	}
	releaseDate := ""
	if year > 0 {
		releaseDate = fmt.Sprint(year)
	}
	e.hp = &movieHealthPass{dryRun: req.DryRun, replace: req.Replace, undub: req.Undub, dubAllowed: req.DubAllowed,
		usenetFirst: req.UsenetFirst, exclude: map[string]bool{}}
	defer func() { e.hp = nil }()
	for _, x := range append(req.Exclude, cur.hash) {
		e.hp.exclude[strings.ToLower(x)] = true
	}
	if req.Replace {
		e.deadTitles[req.IMDB] = true // past the negative caches, Usenet asked, a replacement's budget
		defer delete(e.deadTitles, req.IMDB)
	}
	filed := e.evaluateTitle(ctx, req.IMDB, title, releaseDate, year, cur, h.disk)
	res := FilmResult{Replaced: filed, Strict: e.hp.strict, Offered: e.hp.offered, Planned: e.hp.planned}
	if filed {
		h.index, h.disk = e.buildExistingMovieIndex()
		e.sizeUnnamed(ctx, h.index)
		if now := h.index[req.IMDB]; now.hash != "" && e.gostorm != nil {
			res.Usenet = e.gostorm.IsUsenet(now.hash)
		}
	} else if req.DryRun && res.Planned != "" {
		res.Usenet = strings.HasPrefix(res.Planned, "usenet ")
	}
	return res, nil
}

// Drop removes a dead film no release replaced (P5 holds its watch state); the caller reserved
// the change and holds Begin.
func (h *HealthMovies) Drop(ctx context.Context, imdb string) error {
	cur, ok := h.index[imdb]
	if !ok || cur.path == "" {
		return errors.New("no stub of this film")
	}
	h.e.removeStub(ctx, cur.path, cur.hash)
	delete(h.index, imdb)
	return nil
}

// Score is the film's stored quality, scored from its own release name (incumbentScore).
func (h *HealthMovies) Score(imdb string) (int, bool) {
	cur, ok := h.index[imdb]
	if !ok {
		return 0, false
	}
	return h.e.incumbentScore(cur), true
}

// FillHoles searches the hole seasons of a show as Find missing does, unless the show is still
// airing (airing true): the routine sync covers those, and its recency gate passes over the
// rest, whose holes nothing else would search. exclude are releases never filed (as
// SeasonRequest.Exclude, and the releases the gaps were dropped from). The caller holds Begin.
func (h *HealthTV) FillHoles(ctx context.Context, entries []metadb.EpisodeEntry, seasons []int, exclude []string, dryRun bool) (filled int, airing bool, err error) {
	e := h.e
	entries = e.focusEntries(entries)
	show, _, err := e.resolveShow(ctx, entries)
	if err != nil {
		return 0, false, err
	}
	details, err := e.tmdb.TVDetails(ctx, show.ID)
	if err != nil {
		return 0, false, err
	}
	if isShowRecent(details) {
		return 0, true, nil
	}
	e.deadEpisodeKeys = make(map[string]bool)
	e.deadPackHashes = make(map[string]bool)
	for _, x := range exclude {
		e.deadPackHashes[strings.ToLower(x)] = true
	}
	e.processedThisRun = make(map[string]bool)
	e.hp = &tvHealthPass{dryRun: dryRun, offered: map[string]bool{}, offeredSeasons: map[int]bool{},
		planned: map[string]string{}, usenet: map[string]bool{}}
	defer func() { e.hp = nil }()
	before := e.stats.EpisodesCreated
	for _, s := range seasons {
		if ctx.Err() != nil {
			break
		}
		e.processShow(ctx, show, s)
	}
	if dryRun {
		return len(e.hp.planned), false, nil
	}
	return e.stats.EpisodesCreated - before, false, nil
}

// reSDRes is a stated SD resolution or source (Radarr's and Sonarr's SD qualities: DVD, SDTV).
var reSDRes = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:480[pi]|576[pi]|360p|dvdrip|sdtv)(?:[^a-z0-9]|$)`)

// resolutionStated reports a name that says its resolution.
func resolutionStated(name string) bool {
	return is4KName(name) || reRes1080.MatchString(name) || reRes720.MatchString(name) || reSDRes.MatchString(name)
}

// resolutionStatedHD reports a name that says 720p or more.
func resolutionStatedHD(name string) bool {
	return is4KName(name) || reRes1080.MatchString(name) || reRes720.MatchString(name)
}

// RowScore is a registry row scored from its own names (P13b section 4's backfill).
type RowScore struct {
	Score    int
	Resolved bool   // a name stated the resolution
	Readable bool   // the release could be read
	SourceSE string // the number its file carries (sourceNumber): "S01E05", an air date, or ""
}

// stubNames returns the names a stub's release gives its file: the file's own, then the
// release's.
func (e *TVGoEngine) stubNames(path string) ([]string, bool) {
	hash, index := stubTarget(path)
	if hash == "" || e.releaseFiles == nil {
		return nil, false
	}
	rel := e.cachedRelease(hash)
	for _, f := range rel.files {
		if f.ID == index {
			names := []string{filepath.Base(f.Path)}
			if rel.name != "" {
				names = append(names, rel.name)
			}
			return names, true
		}
	}
	return nil, false
}

// ScoreRow scores a row from the first of its file's and release's names that states a
// resolution, with the TV profile's quality alone; Resolved false when neither does. The caller
// holds Begin.
func (h *HealthTV) ScoreRow(path string) RowScore {
	e := h.e
	var rs RowScore
	s, n, day, known := e.sourceNumber(path)
	switch {
	case !known:
	case day != "":
		rs.SourceSE = day
	case n > 0:
		rs.SourceSE = fmt.Sprintf("S%02dE%02d", s, n)
	}
	names, ok := e.stubNames(path)
	rs.Readable = ok
	for _, name := range names {
		if resolutionStated(name) {
			rs.Score = e.storedNameScore(name)
			rs.Resolved = true
			break
		}
	}
	return rs
}

// storedNameScore is the quality of a filed release from its name: 0 for a CAM, telesync,
// screener or workprint, read after the show's name as the sync reads it (gap G9).
func (e *TVGoEngine) storedNameScore(name string) int {
	if reMGarbage.MatchString(showTail(name)) {
		return 0
	}
	score, _ := e.tvQuality(name)
	return score
}

// ScoreAt scores a row whose names state no resolution as a release of res ("1080p", "480p"),
// read from elsewhere (Jellyfin's video height); the names give the rest.
func (h *HealthTV) ScoreAt(path, res string) int {
	names, _ := h.e.stubNames(path)
	return h.e.storedNameScore(strings.Join(append(names, res), " "))
}

// UpgradeBar is the highest stored score an upgrade can still beat: the best quality the TV
// profile gives over the upgrade margin.
func (h *HealthTV) UpgradeBar() float64 {
	w := h.e.weights
	best := max(w.Res4K, w.Res1080p, w.Res720p) + max(w.DolbyVision, w.HDR, 0) + max(w.Atmos, w.Audio51, 0) +
		max(w.Remux, 0) + max(w.PreferredLanguage, 0)
	return float64(best) / tvUpgradeThreshold
}

// UpgradeBar is the highest stored score a film upgrade can still beat.
func (h *HealthMovies) UpgradeBar() float64 {
	w := h.e.weights
	best := max(w.Res4K, w.Res1080p, w.Res720p) + max(w.DolbyVision, w.HDR, 0) + max(w.Atmos, w.Audio51, 0) +
		max(w.Remux, 0) + max(w.PreferredLanguage, 0)
	return float64(best) / mMovieUpgradePct
}

// Films lists the films of the index by IMDb id with their stub paths and hashes.
func (h *HealthMovies) Films() map[string][2]string {
	out := make(map[string][2]string, len(h.index))
	for id, f := range h.index {
		out[id] = [2]string{f.path, f.hash}
	}
	return out
}

// NameDubbed judges a stub by its names when Jellyfin's tracks cannot: the file's name, then
// its release's (stubNames), the first that says anything of its audio. The caller holds Begin.
func (h *HealthTV) NameDubbed(path, orig string) bool {
	return nameDubbed(h.e.stubPathNames(path), showTail, orig)
}

// stubPathNames is stubNames with the file's folders between its name and the release's,
// innermost first: a season folder often names the audio of its files.
func (e *TVGoEngine) stubPathNames(path string) []string {
	hash, index := stubTarget(path)
	if hash == "" || e.releaseFiles == nil {
		return nil
	}
	rel := e.cachedRelease(hash)
	for _, f := range rel.files {
		if f.ID != index {
			continue
		}
		names := []string{filepath.Base(f.Path)}
		for d := filepath.Dir(f.Path); d != "." && d != "/" && d != ""; d = filepath.Dir(d) {
			names = append(names, filepath.Base(d))
		}
		if rel.name != "" {
			names = append(names, rel.name)
		}
		return names
	}
	return nil
}

// NameDubbed judges a film's stub by its release's name (releaseFiles), read after the title
// and year; the caller holds Begin.
func (h *HealthMovies) NameDubbed(path, orig string) bool {
	e := h.e
	if e.releaseFiles == nil {
		return false
	}
	for _, f := range h.index {
		if f.path != path || f.hash == "" {
			continue
		}
		name, _, ok := e.releaseFiles(f.hash)
		if !ok {
			return false
		}
		title, year := titleFromStubName(filepath.Base(path))
		return nameDubbed([]string{name}, func(n string) string { return library.FilmTail(n, []string{title}, year) }, orig)
	}
	return false
}
