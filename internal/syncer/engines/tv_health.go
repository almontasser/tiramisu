package engines

import (
	"fmt"
	"strconv"
	"strings"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/metadb"
)

// episodeFromKey reads the episode out of "<show>_sXXeYY", 0 when the key carries none.
func episodeFromKey(key string) int {
	i := strings.LastIndex(key, "_s")
	if i < 0 {
		return 0
	}
	j := strings.Index(key[i+2:], "e")
	if j < 0 {
		return 0
	}
	n, _ := strconv.Atoi(key[i+2+j+1:])
	return n
}

// rowLocked says why a registry row may not be replaced, upgraded or dropped automatically, ""
// when it may (design Q3): its release cannot be read, or its own file carries another number
// than its key, or none. A season holding such a row is locked whole by processShow
// (seasonNumberingDiffers); this is the row's own test, which also keeps an unreadable row. A
// file named by air date agrees, as the guard reads it. Without releaseFiles nothing is known
// and nothing locked, as upstream.
func (e *TVGoEngine) rowLocked(key string) string {
	if e.releaseFiles == nil {
		return ""
	}
	en, ok := e.registry[key]
	if !ok {
		return ""
	}
	season, ep := seasonFromEpisodeKey(key), episodeFromKey(key)
	s, n, day, known := e.sourceNumber(en.FilePath)
	switch {
	case !known:
		return "its release cannot be read"
	case day != "":
		return ""
	case n == 0:
		return "its file carries no episode number"
	case s != season || n != ep:
		return fmt.Sprintf("its file is numbered S%02dE%02d", s, n)
	}
	return ""
}

// claimChange decides what filing over key costs and reserves it: nothing for an absent
// episode; one replacement of the day's budget for a dead one; one upgrade of the run's cap
// and of the day's budget for a live one. A search a person started reserves no budget. A row the numbering rule locks is never replaced.
// false: leave the episode as it is (logged).
func (e *TVGoEngine) claimChange(key string) (kind string, ok bool) {
	if _, has := e.registry[key]; !has {
		return "", true
	}
	if why := e.rowLocked(key); why != "" && !e.pastRelative(key) {
		e.logger.Printf("    %s kept: %s (re-file by hand)", key, why)
		return "", false
	}
	kind = metadb.BudgetEpisodes
	if !e.isDeadEpisode(key) {
		kind = metadb.BudgetUpgradeEpisodes
		if e.maxUpgrades != nil && e.stats.claimed >= e.maxUpgrades() {
			if !e.stats.capLogged {
				e.stats.capLogged = true
				e.logger.Printf("  upgrade cap of the run reached (%d): further upgrades deferred", e.stats.claimed)
			}
			return "", false
		}
	}
	if kind == metadb.BudgetUpgradeEpisodes {
		e.stats.claimed++
	}
	if e.hp != nil && e.hp.dryRun {
		return "", true // a dry run reserves nothing: it changes nothing
	}
	if e.personStarted {
		return "", true // a person's search: no budget (P13b section 6)
	}
	if !reserveChange(kind) {
		if kind == metadb.BudgetUpgradeEpisodes {
			e.stats.claimed--
		}
		e.logger.Printf("    %s deferred: the day's %s budget is spent", key, kind)
		return "", false
	}
	return kind, true
}

// releaseChange gives back what claimChange reserved for a filing that did not happen.
func (e *TVGoEngine) releaseChange(kind string) {
	if kind == "" {
		return
	}
	refundChange(kind)
	if kind == metadb.BudgetUpgradeEpisodes {
		e.stats.claimed--
	}
}

// showKeyOfEpisodeKey is the show part of "<show>_sXXeYY".
func showKeyOfEpisodeKey(key string) string {
	if i := strings.LastIndex(key, "_s"); i > 0 {
		return key[:i]
	}
	return key
}

// claimFilmChange reserves what replacing a film on disk costs: one replacement of the day's
// budget for a dead one, one upgrade of the run's cap and of the day's budget for a live one.
// false: leave the film as it is (logged).
func (e *MovieGoEngine) claimFilmChange(imdbID, title string) (string, bool) {
	if e.personStarted {
		return "", true // a person's replace: no budget (P13b section 6)
	}
	kind := metadb.BudgetFilms
	if !e.deadTitles[imdbID] {
		kind = metadb.BudgetUpgradeFilms
		if e.maxUpgrades != nil && e.upgrades >= e.maxUpgrades() {
			e.logger.Printf("[MovieSync] %s: upgrade deferred, the run's cap (%d) is reached", title, e.upgrades)
			return "", false
		}
	}
	if !reserveChange(kind) {
		e.logger.Printf("[MovieSync] %s: deferred, the day's %s budget is spent", title, kind)
		return "", false
	}
	if kind == metadb.BudgetUpgradeFilms {
		e.upgrades++
	}
	return kind, true
}

// releaseFilmChange gives back a reservation no stub used.
func (e *MovieGoEngine) releaseFilmChange(kind string) {
	if kind == "" {
		return
	}
	refundChange(kind)
	if kind == metadb.BudgetUpgradeFilms {
		e.upgrades--
	}
}

// pastRelative reports a key of an absolute season numbered past every relative count: a
// release numbered so names that episode whatever the row's own file says (design Q3).
func (e *TVGoEngine) pastRelative(key string) bool {
	lim, ok := e.absoluteOnly[seasonFromEpisodeKey(key)]
	return ok && episodeFromKey(key) > lim
}

// maxRelativeCount is the largest episode count of the show's seasons: a number past it can
// only be an absolute one.
func maxRelativeCount(details *tmdb.TVDetail) int {
	n := 0
	for _, s := range details.Seasons {
		n = max(n, s.EpisodeCount)
	}
	return n
}
