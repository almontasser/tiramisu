package health

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"tiramisu/internal/catalog/mediaserver"
	"tiramisu/internal/library"
	"tiramisu/internal/metadb"
	"tiramisu/internal/syncer/engines"
)

// The undub pass (release-selection.md, Language rules, "The undub pass"): a filed release
// whose audio holds none of the title's original language, English or Arabic is replaced by a
// healthy non-dubbed one when one exists, within the day's upgrade budget. Jellyfin's tracks
// judge a stub; when none of them is tagged, its names do. A stub whose original language is
// unknown is not judged.

// undubKey is the health_tries key of an undub search: a season of a show, or a film.
func undubKey(folder string, season int) string { return fmt.Sprintf("undub:%s:S%02d", folder, season) }

// dubJudge reads a stub's names when Jellyfin's tracks say nothing (*engines.HealthTV and
// *engines.HealthMovies).
type dubJudge interface {
	NameDubbed(path, orig string) bool
}

// SetAudio gives the job Jellyfin's audio tracks of stubs and its series' original languages.
func (j *Job) SetAudio(tracks func(ctx context.Context, paths []string) (map[string]mediaserver.AudioInfo, error),
	series func(ctx context.Context) (map[string]string, error)) {
	j.d.AudioTracks, j.d.SeriesLanguages = tracks, series
}

// undubState is what the undub pass knows and did in a run.
type undubState struct {
	on     bool                             // Jellyfin's tracks could be asked for
	audio  map[string]mediaserver.AudioInfo // by stub path, stored or just read
	series map[string]string                // a show folder's original language
	// unread: stubs Jellyfin was asked for and did not answer. Their tags are unknown, not
	// absent, so their names must not judge them: they wait for the next run.
	unread map[string]bool
	// searched: the seasons ("folder:S01") and films ("film:tt1") searched this run, which
	// the upgrade pass leaves out.
	searched map[string]bool
	seasons  int // seasons searched, out of health.upgrade_seasons_per_run

	episodes, inSeasons, films int // dubbed stubs found
	replaced, none             int // replaced (or planned), and searched with no non-dubbed release
}

// readAudio reads the audio of every stub: the stored answers, then Jellyfin for the stubs
// without one, by id in batches. A stub with no audio stream is not stored and is asked again
// next run. Done before the trees are taken: the first run asks for every stub.
func (j *Job) readAudio(ctx context.Context, w *work) {
	u := &undubState{audio: map[string]mediaserver.AudioInfo{}, series: map[string]string{}, unread: map[string]bool{},
		searched: map[string]bool{}}
	w.undub = u
	if j.d.AudioTracks == nil {
		return
	}
	stored, err := j.d.DB.AudioTracks()
	if err != nil {
		j.logf("WARNING: the stored audio tracks: %v: no dub judged this run", err)
		return
	}
	keep := map[string]bool{}
	var ask []string
	byPath := map[string]row{}
	for _, r := range w.m.rows {
		if r.Hash == "" {
			continue
		}
		keep[r.Hash] = true
		if s, ok := stored[metadb.AudioKey{Hash: r.Hash, FileIndex: r.FileIndex}]; ok {
			var info mediaserver.AudioInfo
			if json.Unmarshal([]byte(s), &info) == nil {
				u.audio[r.Path] = info
				continue
			}
		}
		ask = append(ask, r.Path)
		byPath[r.Path] = r
	}
	if _, err := j.d.DB.PruneAudioTracks(keep); err != nil {
		j.logf("WARNING: could not prune the audio tracks of releases gone: %v", err)
	}
	u.on = true
	if len(ask) > 0 {
		got, err := j.d.AudioTracks(ctx, ask)
		if err != nil {
			j.logf("audio: Jellyfin did not answer for %d stub(s): %s; they are judged next run", len(ask), errString(err))
			for _, p := range ask {
				u.unread[p] = true
			}
		}
		for p, info := range got {
			u.audio[p] = info
			r := byPath[p]
			if b, err := json.Marshal(info); err == nil {
				if err := j.d.DB.PutAudioTracks(r.Hash, r.FileIndex, string(b), w.now); err != nil {
					j.logf("WARNING: could not store the audio tracks of %s: %v", filepath.Base(p), err)
				}
			}
		}
		j.logf("audio: %d stub(s) asked of Jellyfin, %d with audio tracks", len(ask), len(got))
	}
	if j.d.SeriesLanguages != nil {
		if u.series, err = j.d.SeriesLanguages(ctx); err != nil {
			u.series = map[string]string{}
			j.logf("WARNING: the series' original languages: %s: no episode judged this run", errString(err))
		}
	}
}

// isDubbed judges one stub: Jellyfin's known tags first, else its names. judged is false when
// its original language is unknown.
func (u *undubState) isDubbed(r row, judge dubJudge) (dubbed, judged bool) {
	if u.unread[r.Path] {
		return false, false
	}
	info, have := u.audio[r.Path]
	orig := u.series[r.folder]
	if r.kind == "movie" {
		orig = info.OriginalLanguage
	}
	if engines.NormalizeLanguage(orig) == "" {
		return false, false
	}
	if have {
		tags := make([]string, len(info.Tracks))
		for i, t := range info.Tracks {
			tags[i] = t.Language
		}
		if d, known := engines.TracksDubbed(tags, orig); known {
			return d, true
		}
	}
	return judge != nil && judge.NameDubbed(r.Path, orig), true
}

// undubEpisodes searches the seasons holding dubbed episodes, the most dubbed first and one
// season per show a round (rotate), within the day's upgrade_episodes budget and ahead of the
// upgrade pass in health.upgrade_seasons_per_run. Left out: unhealthy releases (the replacement
// pass's), range stubs, shows in an episode group's order, bad hashes, anything playing, rows
// the numbering rule locks, and seasons searched for this in the last 7 days.
func (j *Job) undubEpisodes(ctx context.Context, w *work) {
	u := w.undub
	if !u.on {
		return
	}
	judge, _ := j.d.TV.(dubJudge)
	entries, err := j.d.DB.AllEpisodes()
	if err != nil {
		j.logf("WARNING: undub: %v", err)
		return
	}
	byPath := map[string]metadb.EpisodeEntry{}
	for _, e := range entries {
		byPath[e.FilePath] = e
	}
	// A row stored under another root (an older mount) is found by its release and file name.
	entryOf := func(r row) (metadb.EpisodeEntry, bool) {
		if en, ok := byPath[r.Path]; ok {
			return en, true
		}
		for _, en := range w.episodes[r.Hash] {
			if filepath.Base(en.FilePath) == filepath.Base(r.Path) {
				return en, true
			}
		}
		return metadb.EpisodeEntry{}, false
	}
	skipped := map[string]int{}
	byGroup := map[[2]string]*group{}
	dubbedSeasons := map[[2]string]bool{}
	for _, r := range w.m.rows {
		if r.kind == "movie" || r.Hash == "" {
			continue
		}
		dubbed, judged := u.isDubbed(r, judge)
		if !judged {
			skipped["not judged"]++
			continue
		}
		if !dubbed {
			continue
		}
		u.episodes++
		en, ok := entryOf(r)
		if !ok {
			skipped["no registry row"]++
			continue
		}
		season := seasonOfKey(en.EpisodeKey)
		k := [2]string{r.folder, fmt.Sprint(season)}
		dubbedSeasons[k] = true
		switch {
		case w.m.findings[r.Hash].Verdict.unhealthy():
			skipped["unhealthy"]++
		case reRangeStub.MatchString(filepath.Base(r.Path)):
			skipped["range stub"]++
		case w.groups[r.folder]:
			skipped["episode group order"]++
		case w.bad[r.Hash]:
			skipped["bad hash"]++
		case j.d.Playing != nil && j.d.Playing(r.Hash):
			skipped["playing"]++
		case j.d.TV.RowLocked(en.EpisodeKey) != "":
			skipped["numbering locked"]++
		case w.triedRecently(undubKey(r.folder, season)):
			skipped["season tried this week"]++
		default:
			g := byGroup[k]
			if g == nil {
				g = &group{folder: r.folder, season: season}
				byGroup[k] = g
			}
			g.items = append(g.items, epItem{entry: en, folder: r.folder, season: season})
		}
	}
	u.inSeasons = len(dubbedSeasons)
	groups := make([]group, 0, len(byGroup))
	for _, g := range byGroup {
		groups = append(groups, *g)
	}
	order := rotate(groups)
	left := j.Budget().left(metadb.BudgetUpgradeEpisodes)
	j.logf("dubbed episodes %d in %d season(s); %d season(s) to search; upgrade budget left today %d; left out %v",
		u.episodes, u.inSeasons, len(order), left, skipped)
	exclude := make([]string, 0, len(w.unusable))
	for h := range w.unusable {
		exclude = append(exclude, h)
	}
	done := 0
	for _, g := range order {
		if ctx.Err() != nil || u.seasons >= w.cfg.UpgradeSeasonsPerRun || done >= left ||
			(!w.cfg.DryRun && j.Budget().left(metadb.BudgetUpgradeEpisodes) <= 0) {
			break
		}
		u.seasons++
		u.searched[fmt.Sprintf("%s:S%02d", g.folder, g.season)] = true
		sort.Slice(g.items, func(a, b int) bool { return g.items[a].entry.EpisodeKey < g.items[b].entry.EpisodeKey })
		req := engines.SeasonRequest{Season: g.season, Undub: true, DryRun: w.cfg.DryRun, Exclude: append([]string{}, exclude...)}
		for _, it := range g.items {
			req.Entries = append(req.Entries, it.entry)
			req.Exclude = append(req.Exclude, w.replaced["ep:"+it.entry.EpisodeKey]...)
		}
		res, err := j.d.TV.Season(ctx, req)
		// Every attempt is stamped, a replacement too: a replacement whose file Jellyfin later
		// tags as a dub waits the week, as one with no other release does.
		if !w.cfg.DryRun {
			_ = j.d.DB.StampTry(undubKey(g.folder, g.season), w.now, false)
		}
		if err != nil {
			j.logf("  ! undub %s S%02d: %s", g.folder, g.season, errString(err))
			continue
		}
		got := 0
		for _, it := range g.items {
			k := it.entry.EpisodeKey
			if _, ok := res.Replaced[k]; ok {
				got++
				_ = j.d.DB.RecordReplaced("ep:"+k, it.entry.Hash, w.now)
				continue
			}
			if p, ok := res.Planned[k]; ok {
				got++
				j.logf("  %s: would replace the dub with %s", k, p)
				continue
			}
			u.none++
		}
		done += got
		u.replaced += got
		j.logf("= undub %-28s S%02d: %d of %d dubbed episode(s) %s", truncate(g.folder, 28), g.season, got, len(g.items),
			map[bool]string{true: "planned", false: "replaced"}[w.cfg.DryRun])
	}
}

// undubFilms searches the dubbed films in path order within the day's upgrade_films budget.
// Left out: unhealthy releases, bad hashes, anything playing, films with no IMDb id (the index
// leaves them out) and films searched for this in the last 7 days.
func (j *Job) undubFilms(ctx context.Context, w *work) {
	u := w.undub
	fs, ok := j.d.Movies.(FilmScorer)
	if !u.on || !ok {
		return
	}
	judge, _ := j.d.Movies.(dubJudge)
	rowOf := map[string]row{}
	for _, r := range w.m.rows {
		if r.kind == "movie" {
			rowOf[r.Path] = r
		}
	}
	type film struct{ imdb, path, hash string }
	var films []film
	skipped := map[string]int{}
	for imdb, ph := range fs.Films() {
		r, ok := rowOf[ph[0]]
		if !ok {
			r = row{Item: library.Item{Path: ph[0], Hash: strings.ToLower(ph[1])}, kind: "movie"}
		}
		dubbed, judged := u.isDubbed(r, judge)
		if !judged {
			skipped["not judged"]++
			continue
		}
		if !dubbed {
			continue
		}
		u.films++
		h := strings.ToLower(ph[1])
		switch {
		case w.m.findings[h].Verdict.unhealthy():
			skipped["unhealthy"]++
		case w.bad[h]:
			skipped["bad hash"]++
		case j.d.Playing != nil && j.d.Playing(h):
			skipped["playing"]++
		case w.triedRecently("undub:film:" + imdb):
			skipped["tried this week"]++
		default:
			films = append(films, film{imdb, ph[0], h})
		}
	}
	sort.Slice(films, func(a, b int) bool { return films[a].path < films[b].path })
	j.logf("dubbed films %d; %d to search; film upgrade budget left today %d; left out %v",
		u.films, len(films), j.Budget().left(metadb.BudgetUpgradeFilms), skipped)
	exclude := make([]string, 0, len(w.unusable))
	for h := range w.unusable {
		exclude = append(exclude, h)
	}
	for _, f := range films {
		if ctx.Err() != nil || (!w.cfg.DryRun && j.Budget().left(metadb.BudgetUpgradeFilms) <= 0) {
			break
		}
		u.searched["film:"+f.imdb] = true
		res, err := j.d.Movies.Film(ctx, engines.FilmRequest{IMDB: f.imdb, Undub: true, DryRun: w.cfg.DryRun,
			Exclude: append(append([]string{}, exclude...), w.replaced["film:"+f.imdb]...)})
		if !w.cfg.DryRun {
			_ = j.d.DB.StampTry("undub:film:"+f.imdb, w.now, false)
		}
		name := filepath.Base(f.path)
		switch {
		case err != nil:
			j.logf("  ! undub %s: %s", name, errString(err))
		case res.Replaced:
			u.replaced++
			_ = j.d.DB.RecordReplaced("film:"+f.imdb, f.hash, w.now)
			j.logf("  %s: the dub replaced", name)
		case res.Planned != "":
			u.replaced++
			j.logf("  %s: would replace the dub with %s", name, res.Planned)
		default:
			u.none++
			j.logf("  %s: dubbed, no non-dubbed release", name)
		}
	}
}
