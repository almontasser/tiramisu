package health

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"tiramisu/internal/metadb"
	"tiramisu/internal/syncer/engines"
)

// Scorer is what the backfill and the upgrade pass need of the TV engine (*engines.HealthTV).
type Scorer interface {
	ScoreRow(path string) engines.RowScore
	ScoreAt(path, res string) int
	UpgradeBar() float64
}

// FilmScorer is what the film upgrade pass needs of the movie engine (*engines.HealthMovies).
type FilmScorer interface {
	UpgradeBar() float64
	Films() map[string][2]string // IMDb id -> stub path, hash
}

// is1080 is release-selection.md's reading of Jellyfin's video size: a width of 1,800 or more,
// or a height of 1,000 or more, is 1080p (crops included). Anything smaller scores below
// 1080p; 720p is not told from SD this way, which only matters with a res_720p above 0.
func is1080(size [2]int) bool { return size[0] >= 1800 || size[1] >= 1000 }

// backfill scores the registry rows never scored (P13b section 4): from the first of the file's
// and release's names that states a resolution, else from Jellyfin's video size; a row whose
// release cannot be read is "none" (a Library API row keeps its protected score). It also
// stores the number each row's file carries, read as the sync's numbering guard reads it. Row
// by row and resumable: a row Jellyfin has no size for yet (a stub it has not probed, or
// Jellyfin not answering) stays unscored, protected, and is tried again next run. A dry run
// computes and logs, and keeps the scores in memory for its planned upgrades.
func (j *Job) backfill(ctx context.Context, w *work) map[string]int {
	sc, ok := j.d.TV.(Scorer)
	if !ok {
		return nil
	}
	rows, err := j.d.DB.AllEpisodes()
	if err != nil {
		j.logf("WARNING: backfill: %v", err)
		return nil
	}
	type done struct {
		entry    metadb.EpisodeEntry
		score    int
		src, sse string
	}
	var out []done
	var waiting []done
	unsized := 0
	for _, r := range rows {
		if r.ScoreSrc != "" || ctx.Err() != nil {
			continue
		}
		rs := sc.ScoreRow(r.FilePath)
		d := done{entry: r, score: rs.Score, sse: rs.SourceSE}
		switch {
		case !rs.Readable:
			d.src, d.score = "none", r.QualityScore
			out = append(out, d)
		case rs.Resolved:
			d.src = "name"
			out = append(out, d)
		default:
			waiting = append(waiting, d)
		}
	}
	if len(waiting) > 0 && j.d.VideoSizes != nil {
		paths := make([]string, len(waiting))
		for i, d := range waiting {
			paths[i] = d.entry.FilePath
		}
		sizes, err := j.d.VideoSizes(ctx, paths)
		if err != nil {
			unsized = len(waiting)
			j.logf("backfill: Jellyfin did not answer: %s", errString(err))
		} else {
			for _, d := range waiting {
				size, ok := sizes[d.entry.FilePath]
				switch {
				case !ok:
					unsized++
					continue
				case is1080(size):
					d.src, d.score = "height", sc.ScoreAt(d.entry.FilePath, "1080p")
				default:
					d.src, d.score = "height", sc.ScoreAt(d.entry.FilePath, "480p")
				}
				out = append(out, d)
			}
		}
	}
	if j.d.VideoSizes == nil {
		unsized = len(waiting)
	}
	if len(out) == 0 && unsized == 0 {
		return nil
	}
	bar := sc.UpgradeBar()
	bySrc := map[string]int{}
	below := 0
	scores := map[string]int{}
	for _, d := range out {
		bySrc[d.src]++
		if d.src != "none" {
			scores[d.entry.EpisodeKey] = d.score
			if float64(d.score) < bar {
				below++
			}
		}
		if w.cfg.DryRun {
			continue
		}
		if err := j.d.DB.SetEpisodeScore(d.entry.EpisodeKey, d.entry.Hash, d.score, d.src, d.sse); err != nil {
			j.logf("WARNING: backfill %s: %v", d.entry.EpisodeKey, err)
		}
	}
	verb := "scored"
	if w.cfg.DryRun {
		verb = "would score"
	}
	j.logf("backfill: %s %d row(s): %d from their names, %d from Jellyfin's video size, %d unreadable (kept protected); %d waiting for Jellyfin; %d below the upgrade bar (%.0f)",
		verb, len(out), bySrc["name"], bySrc["height"], bySrc["none"], unsized, below, bar)
	return scores
}

// upSeason is one season the upgrade pass may search.
type upSeason struct {
	folder string
	season int
	avg    float64
	rows   []metadb.EpisodeEntry // below the bar
	scores map[string]int        // their scores, to compare at
}

// upgradeEpisodes searches the seasons with the lowest average stored score first, at most
// health.upgrade_seasons_per_run and within the day's upgrade_episodes budget, for releases
// that beat each row's score by the margin (TV 1.2, quality only). Kept out: range stubs, rows
// the numbering rule locks, anything playing,
// unhealthy releases (the replacement pass's), bad hashes, and seasons searched without an
// upgrade in the last 7 days.
func (j *Job) upgradeEpisodes(ctx context.Context, w *work, dryScores map[string]int) {
	sc, ok := j.d.TV.(Scorer)
	if !ok || w.cfg.UpgradeSeasonsPerRun <= 0 {
		return
	}
	rows, err := j.d.DB.AllEpisodes()
	if err != nil {
		j.logf("WARNING: upgrades: %v", err)
		return
	}
	bar := sc.UpgradeBar()
	type sk struct {
		folder string
		season int
	}
	sum, n := map[sk]int{}, map[sk]int{}
	seasons := map[sk]*upSeason{}
	skipped := map[string]int{}
	for _, r := range rows {
		score, scored := r.QualityScore, r.ScoreSrc != "" && r.ScoreSrc != "none"
		if s, ok := dryScores[r.EpisodeKey]; ok && w.cfg.DryRun {
			score, scored = s, true
		}
		if !scored && r.Source == "api" {
			continue // protected until scored
		}
		k := sk{filepath.Base(filepath.Dir(filepath.Dir(r.FilePath))), seasonOfKey(r.EpisodeKey)}
		sum[k] += score
		n[k]++
		if float64(score) >= bar {
			continue
		}
		h := strings.ToLower(r.Hash)
		switch {
		case reRangeStub.MatchString(filepath.Base(r.FilePath)):
			skipped["range stub"]++
		case w.groups[k.folder]:
			skipped["episode group order"]++
		case w.bad[h]:
			skipped["bad hash"]++
		case w.m.findings[h].Verdict.unhealthy():
			skipped["unhealthy"]++
		case j.d.Playing != nil && j.d.Playing(h):
			skipped["playing"]++
		case j.d.TV.RowLocked(r.EpisodeKey) != "":
			skipped["numbering locked"]++
		case w.undub != nil && w.undub.searched[fmt.Sprintf("%s:S%02d", k.folder, k.season)]:
			skipped["searched for dubs this run"]++
		default:
			s := seasons[k]
			if s == nil {
				s = &upSeason{folder: k.folder, season: k.season, scores: map[string]int{}}
				seasons[k] = s
			}
			s.rows = append(s.rows, r)
			s.scores[r.EpisodeKey] = score
		}
	}
	var order []*upSeason
	for k, s := range seasons {
		if w.triedRecently(upgradeKey(s.folder, s.season)) {
			skipped["season tried this week"] += len(s.rows)
			continue
		}
		s.avg = float64(sum[k]) / float64(n[k])
		order = append(order, s)
	}
	sort.Slice(order, func(a, b int) bool {
		if order[a].avg != order[b].avg {
			return order[a].avg < order[b].avg
		}
		if len(order[a].rows) != len(order[b].rows) {
			return len(order[a].rows) > len(order[b].rows)
		}
		return order[a].folder+fmt.Sprint(order[a].season) < order[b].folder+fmt.Sprint(order[b].season)
	})
	left := j.Budget().left(metadb.BudgetUpgradeEpisodes)
	j.logf("upgrades: %d season(s) below the bar (%.0f); %d a run; upgrade budget left today %d; left out %v",
		len(order), bar, w.cfg.UpgradeSeasonsPerRun, left, skipped)
	exclude := make([]string, 0, len(w.unusable))
	for h := range w.unusable {
		exclude = append(exclude, h)
	}
	// The undub pass's seasons count against the same cap, ahead of these.
	undubbed := 0
	if w.undub != nil {
		undubbed = w.undub.seasons
	}
	searched, upgraded := undubbed, 0
	for _, s := range order {
		if ctx.Err() != nil || searched >= w.cfg.UpgradeSeasonsPerRun || upgraded >= left ||
			(!w.cfg.DryRun && j.Budget().left(metadb.BudgetUpgradeEpisodes) <= 0) {
			break
		}
		searched++
		// The scores just backfilled: the engine's registry was loaded before they were stored
		// (or, in a dry run, they are not stored at all).
		req := engines.SeasonRequest{Season: s.season, Entries: s.rows, DryRun: w.cfg.DryRun, Scores: s.scores,
			Exclude: append([]string{}, exclude...)}
		for _, r := range s.rows {
			req.Exclude = append(req.Exclude, w.replaced["ep:"+r.EpisodeKey]...)
		}
		res, err := j.d.TV.Season(ctx, req)
		key := upgradeKey(s.folder, s.season)
		switch {
		case err != nil:
			j.logf("  ! upgrade %s S%02d: %s", s.folder, s.season, errString(err))
		default:
			got := len(res.Replaced) + len(res.Planned)
			upgraded += got
			for _, r := range s.rows {
				if _, ok := res.Replaced[r.EpisodeKey]; ok {
					_ = j.d.DB.RecordReplaced("ep:"+r.EpisodeKey, r.Hash, w.now)
				}
				if p, ok := res.Planned[r.EpisodeKey]; ok {
					j.logf("  %s: would upgrade (score %d) to %s", r.EpisodeKey, req.Scores[r.EpisodeKey], p)
				}
			}
			j.logf("= upgrade %-26s S%02d avg %.0f: %d of %d below the bar %s", truncate(s.folder, 26), s.season, s.avg, got,
				len(s.rows), map[bool]string{true: "planned", false: "upgraded"}[w.cfg.DryRun])
			if got > 0 {
				continue
			}
		}
		if !w.cfg.DryRun {
			_ = j.d.DB.StampTry(key, w.now, false)
		}
	}
	w.stats.upSeasons, w.stats.upEpisodes = searched-undubbed, upgraded
}

func upgradeKey(folder string, season int) string {
	return fmt.Sprintf("upgrade:%s:S%02d", folder, season)
}

// upgradeFilms searches the films whose stored score, from their own release name, is below the
// bar, worst first, within the day's upgrade_films budget, for one that beats it by the margin
// (1.1, quality only).
func (j *Job) upgradeFilms(ctx context.Context, w *work) {
	fs, ok := j.d.Movies.(FilmScorer)
	if !ok {
		return
	}
	bar := fs.UpgradeBar()
	type film struct {
		imdb, path, hash string
		score            int
	}
	var films []film
	skipped := map[string]int{}
	for imdb, ph := range fs.Films() {
		score, ok := j.d.Movies.Score(imdb)
		if !ok || float64(score) >= bar {
			continue
		}
		h := strings.ToLower(ph[1])
		switch {
		case w.bad[h]:
			skipped["bad hash"]++
		case w.m.findings[h].Verdict.unhealthy():
			skipped["unhealthy"]++
		case j.d.Playing != nil && j.d.Playing(h):
			skipped["playing"]++
		case w.triedRecently("upgrade:film:" + imdb):
			skipped["tried this week"]++
		case w.undub != nil && w.undub.searched["film:"+imdb]:
			skipped["searched for a dub this run"]++
		default:
			films = append(films, film{imdb, ph[0], h, score})
		}
	}
	sort.Slice(films, func(a, b int) bool {
		if films[a].score != films[b].score {
			return films[a].score < films[b].score
		}
		return films[a].path < films[b].path
	})
	j.logf("film upgrades: %d below the bar (%.0f); upgrade budget left today %d; left out %v",
		len(films), bar, j.Budget().left(metadb.BudgetUpgradeFilms), skipped)
	exclude := make([]string, 0, len(w.unusable))
	for h := range w.unusable {
		exclude = append(exclude, h)
	}
	for _, f := range films {
		if ctx.Err() != nil || (!w.cfg.DryRun && j.Budget().left(metadb.BudgetUpgradeFilms) <= 0) {
			break
		}
		w.stats.upFilmsTried++
		key := "upgrade:film:" + f.imdb
		res, err := j.d.Movies.Film(ctx, engines.FilmRequest{IMDB: f.imdb, DryRun: w.cfg.DryRun,
			Exclude: append(append([]string{}, exclude...), w.replaced["film:"+f.imdb]...)})
		name := filepath.Base(f.path)
		switch {
		case err != nil:
			j.logf("  ! upgrade %s: %s", name, errString(err))
		case res.Replaced:
			w.stats.upFilms++
			_ = j.d.DB.RecordReplaced("film:"+f.imdb, f.hash, w.now)
			j.logf("  %s (score %d) upgraded", name, f.score)
			continue
		case res.Planned != "":
			w.stats.upFilms++
			j.logf("  %s (score %d): would upgrade to %s", name, f.score, res.Planned)
			continue
		}
		if !w.cfg.DryRun {
			_ = j.d.DB.StampTry(key, w.now, false)
		}
	}
}
