package health

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"tiramisu/internal/metadb"
	"tiramisu/internal/syncer/engines"
)

// TVEngine is the TV engine as the job drives it (*engines.HealthTV).
type TVEngine interface {
	Begin(ctx context.Context) (end func(), err error)
	Season(ctx context.Context, req engines.SeasonRequest) (engines.SeasonResult, error)
	RowLocked(key string) string
	NoteRefile(folder string, season int, why string)
	Drop(ctx context.Context, key string) error
	FillHoles(ctx context.Context, entries []metadb.EpisodeEntry, seasons []int, exclude []string, dryRun bool) (filled int, airing bool, err error)
}

// MovieEngine is the movie engine as the job drives it (*engines.HealthMovies).
type MovieEngine interface {
	Begin(ctx context.Context) (end func(), err error)
	Film(ctx context.Context, req engines.FilmRequest) (engines.FilmResult, error)
	Drop(ctx context.Context, imdb string) error
	Score(imdb string) (int, bool)
}

// HoleShow is a show with holes, as the library view lists it (libraryview.HoleShow).
type HoleShow struct {
	Key     string
	Name    string
	Entries []metadb.EpisodeEntry
	Seasons []int
}

const (
	// retryAfter keeps a stub, season or film searched without a result out for a week, as
	// refile-dead.py's RETRY_AFTER did: the same hopeless show once took every run's cap.
	retryAfter = 7 * 24 * time.Hour
	// dropSpan is how far apart the two Strict searches that found nothing must be before a dead
	// row is dropped (design P13b section 3 step 4, owner decision 8): upstream's failure span.
	dropSpan = engines.DeadReleaseSpan
)

// reRangeStub is a stub holding several episodes, which no single release replaces
// (refile-dead.py's RANGE_STUB).
var reRangeStub = regexp.MustCompile(`_S\d{2}E\d{2,4}-E\d{2,4}_`)

// refile is the run's tally, for the refile: line.
type refile struct {
	epReplaced, epUsenet, epTried int
	filmReplaced, filmTried       int
	dropped, filmsDropped         int
	upSeasons, upEpisodes         int
	upFilms, upFilmsTried         int
}

// work is what replacement and upgrades share in a run.
type work struct {
	cfg      Config
	now      time.Time
	m        *measured
	bad      map[string]bool
	unusable map[string]bool // never filed: unhealthy, failing, bad
	tries    map[string]metadb.HealthTry
	replaced map[string][]string // key -> releases it was replaced from
	episodes map[string][]metadb.EpisodeEntry
	// groups are the show folders ordered by an episode group, never searched by TMDB's
	// default seasons (refile-dead.py's "episode group order").
	groups map[string]bool
	stats  refile
	undub  *undubState
}

func (w *work) triedRecently(key string) bool {
	return w.now.Unix()-w.tries[key].LastTry < int64(retryAfter.Seconds())
}

// act replaces the unhealthy releases, fills the holes of shows off the air and upgrades.
func (j *Job) act(ctx context.Context, cfg Config, m *measured) error {
	w := &work{cfg: cfg, now: j.d.Now(), m: m, bad: badHashes(cfg.BadHashesFile), unusable: map[string]bool{}}
	var err error
	if w.tries, err = j.d.DB.HealthTries(); err != nil {
		return fmt.Errorf("read the searches: %w", err)
	}
	if w.replaced, err = j.d.DB.ReplacedFrom(); err != nil {
		return fmt.Errorf("read the replaced releases: %w", err)
	}
	rows, err := j.d.DB.AllEpisodes()
	if err != nil {
		return fmt.Errorf("read the episode registry: %w", err)
	}
	w.episodes = map[string][]metadb.EpisodeEntry{}
	for _, r := range rows {
		h := strings.ToLower(r.Hash)
		w.episodes[h] = append(w.episodes[h], r)
	}
	// A candidate is not filed when it is dead or thin, has failed, or is a bad hash.
	failing, err := j.d.DB.MetadataFailuresOver(1, 0)
	if err != nil {
		return fmt.Errorf("read the failure counters: %w", err)
	}
	for _, h := range failing {
		w.unusable[strings.ToLower(h)] = true
	}
	for h := range w.bad {
		w.unusable[h] = true
	}
	var owned []string
	for h, f := range m.findings {
		// A torrent slow in two probes in a row is no candidate either.
		if f.Verdict == Dead || f.Verdict == Thin || f.Verdict == Holed || f.Probe {
			w.unusable[h] = true
		}
		if f.Verdict.unhealthy() {
			owned = append(owned, h)
		}
	}
	// One owner per release per day: the syncs' reapers leave these to the job today. A dry run
	// takes nothing, or it would keep them from the reapers while it changes nothing.
	if !cfg.DryRun {
		sort.Strings(owned)
		if err := j.d.DB.OwnReleases(dayOf(w.now), owned); err != nil {
			return fmt.Errorf("take the unhealthy releases: %w", err)
		}
	}

	groups, gerr := engines.EpisodeGroupFolders(ctx)
	w.groups = groups
	if j.d.TV != nil && gerr != nil {
		// Without it a show in an episode group's order could be searched by TMDB's seasons.
		j.logf("WARNING: the episode order of the shows is unknown (%s): no episode replaced, dropped or upgraded this run", errString(gerr))
	}
	j.readAudio(ctx, w)
	if j.d.TV != nil && gerr == nil {
		end, err := j.d.TV.Begin(ctx)
		if err != nil {
			return fmt.Errorf("take the series trees: %w", err)
		}
		scores := j.backfill(ctx, w)
		j.replaceEpisodes(ctx, w)
		j.fillHoles(ctx, w)
		// Dubs and upgrades after replacements, from what the day's upgrade budget has left.
		j.undubEpisodes(ctx, w)
		j.upgradeEpisodes(ctx, w, scores)
		end()
	}
	if j.d.Movies != nil && ctx.Err() == nil {
		end, err := j.d.Movies.Begin(ctx)
		if err != nil {
			return fmt.Errorf("take the movies tree: %w", err)
		}
		j.replaceFilms(ctx, w)
		j.undubFilms(ctx, w)
		j.upgradeFilms(ctx, w)
		end()
	}
	dry := ""
	if cfg.DryRun {
		dry = " (dry run)"
	}
	// refile-dead.py's line, which swarm-health.sh sends to Telegram.
	j.summary("refile: episodes %d replaced (%d from Usenet) of %d tried; films %d replaced of %d tried%s",
		w.stats.epReplaced, w.stats.epUsenet, w.stats.epTried, w.stats.filmReplaced, w.stats.filmTried, dry)
	j.summary("upgrade: episodes %d in %d season(s) searched; films %d of %d tried%s",
		w.stats.upEpisodes, w.stats.upSeasons, w.stats.upFilms, w.stats.upFilmsTried, dry)
	if u := w.undub; u.on {
		j.summary("language: dubbed %d episodes in %d seasons, %d films; replaced %d; no non-dubbed release %d%s",
			u.episodes, u.inSeasons, u.films, u.replaced, u.none, dry)
	}
	if w.stats.dropped+w.stats.filmsDropped > 0 {
		j.logf("dropped with no replacement: %d episodes, %d films%s", w.stats.dropped, w.stats.filmsDropped, dry)
	}
	return ctx.Err()
}

// epItem is one unhealthy episode in the work list.
type epItem struct {
	entry   metadb.EpisodeEntry
	verdict Verdict
	probe   bool // slow on the word of its speed probes alone (Finding.Probe)
	rank    int
	folder  string
	season  int
}

// workRank orders the work list: dead releases played in the last 14 days (the slow window),
// other dead, slow, thin (design P13b section 3).
func workRank(v Verdict, played bool) int {
	if v == Dead {
		if played {
			return 0
		}
		return 1
	}
	return 1 + v.rank()
}

// group is one season of one show.
type group struct {
	folder string
	season int
	rank   int
	items  []epItem
}

// rotate orders the groups worst first and across shows: within each rank, one season per
// show per round, the shows with most unhealthy episodes first. A Naruto-sized backlog no
// longer takes every slot (2026-12-03: all 200 went to Naruto).
func rotate(groups []group) []group {
	byRank := map[int]map[string][]group{}
	for _, g := range groups {
		if byRank[g.rank] == nil {
			byRank[g.rank] = map[string][]group{}
		}
		byRank[g.rank][g.folder] = append(byRank[g.rank][g.folder], g)
	}
	ranks := make([]int, 0, len(byRank))
	for r := range byRank {
		ranks = append(ranks, r)
	}
	sort.Ints(ranks)
	var out []group
	for _, r := range ranks {
		shows := byRank[r]
		size := map[string]int{}
		names := make([]string, 0, len(shows))
		for name, gs := range shows {
			names = append(names, name)
			sort.Slice(gs, func(a, b int) bool { return gs[a].season < gs[b].season })
			for _, g := range gs {
				size[name] += len(g.items)
			}
		}
		sort.Slice(names, func(a, b int) bool {
			if size[names[a]] != size[names[b]] {
				return size[names[a]] > size[names[b]]
			}
			return names[a] < names[b]
		})
		for round := 0; ; round++ {
			took := false
			for _, name := range names {
				if round < len(shows[name]) {
					out = append(out, shows[name][round])
					took = true
				}
			}
			if !took {
				break
			}
		}
	}
	return out
}

// replaceEpisodes replaces the episodes of unhealthy releases, season by season.
func (j *Job) replaceEpisodes(ctx context.Context, w *work) {
	skipped := map[string]int{}
	var items []epItem
	for h, f := range w.m.findings {
		if !f.Verdict.unhealthy() {
			continue
		}
		for _, en := range w.episodes[h] {
			name := filepath.Base(en.FilePath)
			switch {
			case reRangeStub.MatchString(name):
				skipped["range stub"]++
			case j.d.Playing != nil && j.d.Playing(h):
				skipped["playing"]++
			case w.bad[h]:
				skipped["bad hash"]++
			case w.triedRecently("ep:" + en.EpisodeKey):
				skipped["tried this week"]++
			case w.groups[filepath.Base(filepath.Dir(filepath.Dir(en.FilePath)))]:
				skipped["episode group order"]++
			default:
				items = append(items, epItem{entry: en, verdict: f.Verdict, probe: f.Probe, rank: workRank(f.Verdict, w.m.played[h]),
					folder: filepath.Base(filepath.Dir(filepath.Dir(en.FilePath))), season: seasonOfKey(en.EpisodeKey)})
			}
		}
	}
	byGroup := map[[2]string]*group{}
	for _, it := range items {
		k := [2]string{it.folder, fmt.Sprint(it.season)}
		g := byGroup[k]
		if g == nil {
			g = &group{folder: it.folder, season: it.season, rank: it.rank}
			byGroup[k] = g
		}
		g.items = append(g.items, it)
		g.rank = min(g.rank, it.rank)
	}
	groups := make([]group, 0, len(byGroup))
	for _, g := range byGroup {
		groups = append(groups, *g)
	}
	order := rotate(groups)
	left := j.Budget().left(metadb.BudgetEpisodes)
	probeLeft := w.cfg.ProbeEpisodesPerRun
	j.logf("unhealthy episodes %d in %d seasons; episode budget left today %d, for slow speed probes this run %d; left out %v",
		len(items), len(order), left, probeLeft, skipped)

	// The pass holds the series trees, and with them the feed and people's searches: past its
	// time the rest, unstamped, waits for the next run, the worst first again.
	var until time.Time
	if w.cfg.ReplaceMinutes > 0 {
		until = j.d.Now().Add(time.Duration(w.cfg.ReplaceMinutes) * time.Minute)
	}
	probeCapped, late := 0, 0
	for i, g := range order {
		if ctx.Err() != nil || left <= 0 {
			break
		}
		if !until.IsZero() && !j.d.Now().Before(until) {
			for _, g := range order[i:] {
				late += len(g.items)
			}
			break
		}
		sort.Slice(g.items, func(a, b int) bool { return g.items[a].entry.EpisodeKey < g.items[b].entry.EpisodeKey })
		// Episodes slow on their probes' word alone take this run's probe cap as well.
		kept := g.items[:0]
		for _, it := range g.items {
			if it.probe {
				if probeLeft <= 0 {
					probeCapped++
					continue
				}
				probeLeft--
			}
			kept = append(kept, it)
		}
		g.items = kept
		if len(g.items) == 0 {
			continue
		}
		if len(g.items) > left {
			g.items = g.items[:left]
		}
		left -= len(g.items)
		j.replaceSeason(ctx, w, g, until)
	}
	if ctx.Err() == nil && left <= 0 && len(order) > 0 {
		j.logf("the day's episode budget is spent: the rest waits for tomorrow")
	}
	if late > 0 {
		j.logf("%d episode(s) wait for the next run: the replacement's %d minutes are over", late, w.cfg.ReplaceMinutes)
	}
	if probeCapped > 0 {
		j.logf("%d episode(s) slow in their speed probes wait for the next run: this run's cap of %d is spent",
			probeCapped, w.cfg.ProbeEpisodesPerRun)
	}
}

func seasonOfKey(key string) int {
	i := strings.LastIndex(key, "_s")
	if i < 0 {
		return 0
	}
	var s int
	fmt.Sscanf(key[i+2:], "%d", &s)
	return s
}

// replaceSeason searches one season for its unhealthy episodes and acts on the outcome.
// Until ends its tries; an episode not tried (Deferred) is not stamped, so the next run takes it.
func (j *Job) replaceSeason(ctx context.Context, w *work, g group, until time.Time) {
	req := engines.SeasonRequest{Season: g.season, Replace: true, DryRun: w.cfg.DryRun, Until: until}
	verdicts := map[string]Verdict{}
	for h := range w.unusable {
		req.Exclude = append(req.Exclude, h)
	}
	req.DubAllowed = map[string]bool{}
	req.UsenetFirst = len(g.items) > 0
	for _, it := range g.items {
		req.Entries = append(req.Entries, it.entry)
		req.Exclude = append(req.Exclude, w.replaced["ep:"+it.entry.EpisodeKey]...)
		verdicts[it.entry.EpisodeKey] = it.verdict
		// A thin or slow release still plays: only a dead one gives way to a dub.
		req.DubAllowed[it.entry.EpisodeKey] = it.verdict == Dead
		// Usenet first when every release replaced was found slow by its probes.
		req.UsenetFirst = req.UsenetFirst && it.probe
	}
	w.stats.epTried += len(g.items)
	res, err := j.d.TV.Season(ctx, req)
	if err != nil {
		j.logf("  ! %s S%02d: %s", g.folder, g.season, errString(err))
		if !w.cfg.DryRun {
			for _, it := range g.items {
				_ = j.d.DB.StampTry("ep:"+it.entry.EpisodeKey, w.now, false)
			}
		}
		return
	}
	replaced, usenetN, planned, deferred := 0, 0, 0, 0
	for _, it := range g.items {
		k := it.entry.EpisodeKey
		tryKey := "ep:" + k
		if now, ok := res.Replaced[k]; ok {
			replaced++
			if res.Usenet[k] || (j.d.Usenet != nil && j.d.Usenet.Listed(now)) {
				usenetN++
			}
			_ = j.d.DB.RecordReplaced(tryKey, it.entry.Hash, w.now)
			_ = j.d.DB.ClearTry(tryKey)
			continue
		}
		if p, ok := res.Planned[k]; ok {
			planned++
			if res.Usenet[k] {
				usenetN++
			}
			j.logf("  %s: would replace (%s) with %s", k, it.verdict, p)
			continue
		}
		if res.Deferred[k] {
			deferred++
			continue
		}
		locked := res.Locked
		if locked == "" {
			if why := j.d.TV.RowLocked(k); why != "" {
				locked = why
				if it.verdict == Dead {
					j.d.TV.NoteRefile(res.Show, g.season, fmt.Sprintf("%s is dead and %s", strings.ToUpper(k[strings.LastIndex(k, "_s")+1:]), why))
				}
			}
		}
		if w.cfg.DryRun {
			if it.verdict == Dead && locked == "" && emptySearch(res, k) {
				j.logf("  %s: dead, nothing found: would be dropped after a second such search a day apart", k)
			}
			continue
		}
		if it.verdict != Dead || locked != "" || !emptySearch(res, k) {
			_ = j.d.DB.StampTry(tryKey, w.now, res.Offered[k])
			continue
		}
		first, err := j.d.DB.RecordEmpty(tryKey, w.now)
		if err != nil || w.now.Sub(first) < dropSpan {
			continue
		}
		if !j.Budget().Reserve(metadb.BudgetEpisodes) {
			j.logf("  %s: drop deferred, the day's episodes budget is spent", k)
			continue
		}
		if err := j.d.TV.Drop(ctx, k); err != nil {
			j.Budget().Refund(metadb.BudgetEpisodes)
			j.logf("  ! %s: drop failed: %s", k, errString(err))
			continue
		}
		w.stats.dropped++
		_ = j.d.DB.ClearTry(tryKey)
		j.logf("  %s: dead, two Strict searches a day apart found nothing: dropped, now a gap", k)
	}
	w.stats.epReplaced += replaced + planned
	w.stats.epUsenet += usenetN
	extra := ""
	if deferred > 0 {
		extra = fmt.Sprintf("; %d not tried, for the next run", deferred)
	}
	if res.Locked != "" {
		extra = "; left for a hand re-file: " + res.Locked
	}
	j.logf("= %-34s S%02d %d unhealthy: %d replaced (%d from Usenet)%s", truncate(g.folder, 34), g.season,
		len(g.items), replaced+planned, usenetN, extra)
}

// emptySearch: the season was searched as upstream's drop conditions ask (Complete, RawSeen,
// Strict) and nothing was offered for the episode.
func emptySearch(res engines.SeasonResult, key string) bool {
	return res.Strict && res.Complete && res.RawSeen && !res.Offered[key]
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// filmItem is one unhealthy film.
type filmItem struct {
	r       row
	verdict Verdict
	probe   bool // slow on the word of its speed probes alone (Finding.Probe)
	rank    int
}

// replaceFilms replaces the films of unhealthy releases, worst first.
func (j *Job) replaceFilms(ctx context.Context, w *work) {
	skipped := map[string]int{}
	var items []filmItem
	for h, f := range w.m.findings {
		if !f.Verdict.unhealthy() {
			continue
		}
		for _, r := range w.m.byHash[h] {
			if r.kind != "movie" {
				continue
			}
			switch {
			case r.IMDB == "":
				skipped["no IMDb id"]++
			case j.d.Playing != nil && j.d.Playing(h):
				skipped["playing"]++
			case w.bad[h]:
				skipped["bad hash"]++
			case w.triedRecently("film:" + r.IMDB):
				skipped["tried this week"]++
			default:
				items = append(items, filmItem{r: r, verdict: f.Verdict, probe: f.Probe, rank: workRank(f.Verdict, w.m.played[h])})
			}
		}
	}
	sort.Slice(items, func(a, b int) bool {
		if items[a].rank != items[b].rank {
			return items[a].rank < items[b].rank
		}
		return items[a].r.Path < items[b].r.Path
	})
	left := j.Budget().left(metadb.BudgetFilms)
	probeLeft := w.cfg.ProbeFilmsPerRun
	j.logf("unhealthy films %d; film budget left today %d, for slow speed probes this run %d; left out %v", len(items), left, probeLeft, skipped)
	exclude := make([]string, 0, len(w.unusable))
	for h := range w.unusable {
		exclude = append(exclude, h)
	}
	probeCapped := 0
	defer func() {
		if probeCapped > 0 {
			j.logf("%d film(s) slow in their speed probes wait for the next run: this run's cap of %d is spent",
				probeCapped, w.cfg.ProbeFilmsPerRun)
		}
	}()
	for _, it := range items {
		if ctx.Err() != nil || left <= 0 {
			break
		}
		if it.probe {
			if probeLeft <= 0 {
				probeCapped++
				continue
			}
			probeLeft--
		}
		left--
		w.stats.filmTried++
		key := "film:" + it.r.IMDB
		name := filepath.Base(it.r.Path)
		res, err := j.d.Movies.Film(ctx, engines.FilmRequest{IMDB: it.r.IMDB, Replace: true, DryRun: w.cfg.DryRun, DubAllowed: it.verdict == Dead,
			UsenetFirst: it.probe, Exclude: append(append([]string{}, exclude...), w.replaced[key]...)})
		switch {
		case err != nil:
			j.logf("  ! %s: %s", name, errString(err))
		case res.Replaced:
			w.stats.filmReplaced++
			_ = j.d.DB.RecordReplaced(key, it.r.Hash, w.now)
			_ = j.d.DB.ClearTry(key)
			j.logf("  %s (%s) replaced", name, it.verdict)
			continue
		case res.Planned != "":
			w.stats.filmReplaced++
			j.logf("  %s (%s): would file %s", name, it.verdict, res.Planned)
			continue
		default:
			j.logf("  %s (%s): no healthier release", name, it.verdict)
		}
		if w.cfg.DryRun || err != nil {
			continue
		}
		if it.verdict != Dead || !res.Strict || res.Offered {
			_ = j.d.DB.StampTry(key, w.now, res.Offered)
			continue
		}
		first, err := j.d.DB.RecordEmpty(key, w.now)
		if err != nil || w.now.Sub(first) < dropSpan {
			continue
		}
		if !j.Budget().Reserve(metadb.BudgetFilms) {
			j.logf("  %s: drop deferred, the day's films budget is spent", name)
			continue
		}
		if err := j.d.Movies.Drop(ctx, it.r.IMDB); err != nil {
			j.Budget().Refund(metadb.BudgetFilms)
			j.logf("  ! %s: drop failed: %s", name, errString(err))
			continue
		}
		w.stats.filmsDropped++
		_ = j.d.DB.ClearTry(key)
		j.logf("  %s: dead, two Strict searches a day apart found nothing: dropped", name)
	}
}

// fillHoles runs Find missing for up to 5 shows a run whose library view shows holes, on
// upstream's gap pacing (6 h between tries of a show), skipping those still airing (the
// routine sync's). Filling an absent episode costs no budget.
func (j *Job) fillHoles(ctx context.Context, w *work) {
	holes := j.holes.Load()
	if holes == nil {
		return
	}
	shows, err := (*holes)()
	if err != nil {
		j.logf("WARNING: the library view's holes: %v", err)
		return
	}
	// Never filed back: what the replacement pass excludes, the releases the gaps were dropped
	// from, and every release an episode was replaced from.
	exclude := make([]string, 0, len(w.unusable))
	for h := range w.unusable {
		exclude = append(exclude, h)
	}
	if gaps, err := j.d.DB.EpisodeGaps(); err == nil {
		for _, g := range gaps {
			if g.DeadHash != "" {
				exclude = append(exclude, g.DeadHash)
			}
		}
	}
	for k, hs := range w.replaced {
		if strings.HasPrefix(k, "ep:") {
			exclude = append(exclude, hs...)
		}
	}
	done, filled, grouped := 0, 0, 0
	for _, s := range shows {
		if done >= engines.GapGroupsPerRun || ctx.Err() != nil {
			break
		}
		if w.groups[s.Key] {
			grouped++
			continue
		}
		key := "holes:" + s.Key
		if w.now.Unix()-w.tries[key].LastTry < int64(engines.GapRetryAfter.Seconds()) {
			continue
		}
		n, airing, err := j.d.TV.FillHoles(ctx, s.Entries, s.Seasons, exclude, w.cfg.DryRun)
		if !w.cfg.DryRun {
			_ = j.d.DB.StampTry(key, w.now, false)
		}
		switch {
		case err != nil:
			j.logf("  ! holes of %s: %s", s.Name, errString(err))
		case airing:
			continue // the routine sync's; stamped, so it does not head the list
		default:
			filled += n
			j.logf("  holes of %s, seasons %v: %d episode(s) %s", s.Name, s.Seasons, n, map[bool]string{true: "would be filed", false: "filed"}[w.cfg.DryRun])
		}
		done++
	}
	if done > 0 || grouped > 0 {
		j.logf("holes: %d show(s) off the air searched, %d episode(s) filled; left out %v", done, filled,
			map[string]int{"episode group order": grouped})
	}
}
