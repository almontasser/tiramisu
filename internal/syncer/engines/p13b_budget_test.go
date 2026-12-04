package engines

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/metadb"
)

// dbBudget is change_budget over a real state DB, as the health job installs it: every caller
// reserves from the same per-day counter.
type dbBudget struct {
	db    *metadb.DB
	caps  metadb.BudgetCaps
	owned map[string]bool
}

const budgetDay = "2026-12-05"

func (b *dbBudget) Reserve(kind string) bool {
	ok, err := b.db.ReserveChange(budgetDay, kind, 1, b.caps.Cap(kind))
	return err == nil && ok
}
func (b *dbBudget) Refund(kind string)                 { _ = b.db.RefundChange(budgetDay, kind, 1) }
func (b *dbBudget) Owned(hash string) bool             { return b.owned[strings.ToLower(hash)] }
func (b *dbBudget) ReplacedFrom(key, hash string) bool { return b.db.WasReplaced(key, hash) }

func stateDB(t *testing.T) *metadb.DB {
	t.Helper()
	db, err := metadb.New(filepath.Join(t.TempDir(), "state.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// reaperEngine is a TV engine whose torrents go nowhere.
func reaperEngine() *TVGoEngine {
	e := p12TVEngine()
	e.gostorm = NewGoStormClient(p12NoTorrents{}, "http://stub")
	return e
}

func withBudget(t *testing.T, b ChangeBudget) {
	SetChangeBudget(b)
	t.Cleanup(func() { SetChangeBudget(nil) })
}

// stubOf writes an episode stub pointing at index ep of hash, whose file there is named file.
func stubOf(t *testing.T, e *TVGoEngine, files map[string][]FileStat, dir, show string, s, ep int, hash, file string) (string, string) {
	t.Helper()
	p := filepath.Join(dir, show+" (2020)", fmt.Sprintf("Season.%02d", s), fmt.Sprintf("%s_S%02dE%02d_%s.mkv", show, s, ep, hash[:8]))
	os.MkdirAll(filepath.Dir(p), 0o755)
	os.WriteFile(p, []byte(fmt.Sprintf(`{"url":"http://x/stream?link=%s&index=%d&play"}`, hash, ep)), 0o644)
	files[hash] = append(files[hash], FileStat{ID: ep, Path: file})
	key := e.episodeKey(show+" (2020)", "", s, ep)
	return key, p
}

// Design P13b section 6: the reaper's skip of every Library API row is replaced by the numbering
// rule. A dead API row whose file carries its key's number goes; one whose file is numbered
// otherwise is kept for a hand re-file; a season holding such a row keeps all of its rows.
func TestReaperDropsTMDBNumberedAPIRowsOnly(t *testing.T) {
	e := reaperEngine()
	dir := t.TempDir()
	files := map[string][]FileStat{}
	e.releaseFiles = func(h string) (string, []FileStat, bool) { f, ok := files[h]; return "", f, ok }
	hash := "dead000000000000000000000000000000000000"
	k1, p1 := stubOf(t, e, files, dir, "Show", 1, 1, hash, "Show.S01E01.1080p.mkv")
	e.registry[k1] = TVEpisodeEntry{Hash: hash, FilePath: p1, Source: "api"}
	searched := map[int]seasonSearch{1: {Complete: true, RawSeen: true, Strict: true}, 2: {Complete: true, RawSeen: true, Strict: true}}
	pack := deadPack{Hash: hash, Seasons: []int{1}, Episodes: []metadb.EpisodeEntry{{EpisodeKey: k1, FilePath: p1, Hash: hash}}}
	e.dropReplacedPack(context.Background(), pack, searched)
	if _, err := os.Stat(p1); !os.IsNotExist(err) {
		t.Fatalf("a dead TMDB-numbered API row was kept: %v", err)
	}

	// Season 2: one row numbered by its key, one numbered otherwise. Both stay.
	h2 := "dead200000000000000000000000000000000000"
	k2, p2 := stubOf(t, e, files, dir, "Show", 2, 1, h2, "Show.S02E01.1080p.mkv")
	h3 := "beef300000000000000000000000000000000000"
	k3, p3 := stubOf(t, e, files, dir, "Show", 2, 2, h3, "Show.S03E05.1080p.mkv")
	e.registry[k2] = TVEpisodeEntry{Hash: h2, FilePath: p2, Source: "api"}
	e.registry[k3] = TVEpisodeEntry{Hash: h3, FilePath: p3, Source: "api"}
	e.dropReplacedPack(context.Background(), deadPack{Hash: h2, Seasons: []int{2},
		Episodes: []metadb.EpisodeEntry{{EpisodeKey: k2, FilePath: p2, Hash: h2}}}, searched)
	if _, err := os.Stat(p2); err != nil {
		t.Errorf("a row of a season holding a differing row was dropped: %v", err)
	}
	if why := e.rowLocked(k3); !strings.Contains(why, "S03E05") {
		t.Errorf("rowLocked(%s) = %q", k3, why)
	}
	// An unreadable release is never dropped either.
	delete(files, h2)
	delete(e.registry, k3)
	e.resetNumbering()
	if why := e.rowLocked(k2); why == "" {
		t.Error("an unreadable row is not locked")
	}
}

// One daily counter for every caller: the reaper's drops, the sync's in-run upgrades and the
// replacements of dead episodes all reserve from change_budget, and the change past the cap is
// deferred and logged.
func TestBudgetIsSharedAndDefersPastTheCap(t *testing.T) {
	db := stateDB(t)
	withBudget(t, &dbBudget{db: db, caps: metadb.BudgetCaps{Episodes: 2, UpgradeEpisodes: 1}})
	var logs bytes.Buffer
	e := reaperEngine()
	e.logger = log.New(&logs, "", 0)
	dir := t.TempDir()
	files := map[string][]FileStat{}
	e.releaseFiles = func(h string) (string, []FileStat, bool) { f, ok := files[h]; return "", f, ok }

	// The health job spent one replacement already today.
	if ok, _ := db.ReserveChange(budgetDay, metadb.BudgetEpisodes, 1, 2); !ok {
		t.Fatal("the health job's reservation")
	}
	hash := "dead000000000000000000000000000000000000"
	var eps []metadb.EpisodeEntry
	var paths []string
	for ep := 1; ep <= 2; ep++ {
		k, p := stubOf(t, e, files, dir, "Show", 1, ep, hash, fmt.Sprintf("Show.S01E%02d.mkv", ep))
		e.registry[k] = TVEpisodeEntry{Hash: hash, FilePath: p, Source: "fullpack"}
		eps = append(eps, metadb.EpisodeEntry{EpisodeKey: k, FilePath: p, Hash: hash})
		paths = append(paths, p)
	}
	e.dropReplacedPack(context.Background(), deadPack{Hash: hash, Seasons: []int{1}, Episodes: eps},
		map[int]seasonSearch{1: {Complete: true, RawSeen: true, Strict: true}})
	gone := 0
	for _, p := range paths {
		if _, err := os.Stat(p); os.IsNotExist(err) {
			gone++
		}
	}
	if gone != 1 || !strings.Contains(logs.String(), "deferred") {
		t.Fatalf("want one drop and one deferred, got %d dropped:\n%s", gone, logs.String())
	}

	// In-run upgrades: the day's one, then deferred; a dead row's replacement has no budget left.
	k3, p3 := stubOf(t, e, files, dir, "Show", 1, 3, "abc3000000000000000000000000000000000000", "Show.S01E03.mkv")
	k4, p4 := stubOf(t, e, files, dir, "Show", 1, 4, "abc4000000000000000000000000000000000000", "Show.S01E04.mkv")
	e.registry[k3] = TVEpisodeEntry{Hash: "abc3000000000000000000000000000000000000", FilePath: p3, Source: "single"}
	e.registry[k4] = TVEpisodeEntry{Hash: "abc4000000000000000000000000000000000000", FilePath: p4, Source: "single"}
	if kind, ok := e.claimChange(k3); !ok || kind != metadb.BudgetUpgradeEpisodes {
		t.Fatalf("first upgrade refused: %q\n%s", kind, logs.String())
	}
	if _, ok := e.claimChange(k4); ok {
		t.Fatal("an upgrade past the day's cap was allowed")
	}
	e.deadEpisodeKeys = map[string]bool{k4: true}
	if _, ok := e.claimChange(k4); ok {
		t.Fatal("a replacement past the day's cap was allowed")
	}
	if _, ok := e.claimChange("show2020_s01e09"); !ok {
		t.Fatal("filling an absent episode costs nothing, and was refused")
	}
	used, _ := db.ChangesUsed(budgetDay)
	if used[metadb.BudgetEpisodes] != 2 || used[metadb.BudgetUpgradeEpisodes] != 1 {
		t.Errorf("used %v", used)
	}
	// A filing that did not happen gives its reservation back.
	e.releaseChange(metadb.BudgetUpgradeEpisodes)
	if kind, ok := e.claimChange(k4); ok || kind != "" {
		t.Errorf("dead row claim %q %v", kind, ok)
	}
	delete(e.deadEpisodeKeys, k4)
	if _, ok := e.claimChange(k4); !ok {
		t.Error("the refunded upgrade could not be used again")
	}
}

// The run's own cap on upgrades (tv.max_upgrades_per_run), apart from the day's budget.
func TestRunUpgradeCap(t *testing.T) {
	e := p12TVEngine()
	e.maxUpgrades = func() int { return 1 }
	for ep := 1; ep <= 2; ep++ {
		e.registry[fmt.Sprintf("show_s01e%02d", ep)] = TVEpisodeEntry{Source: "single"}
	}
	if _, ok := e.claimChange("show_s01e01"); !ok {
		t.Fatal("the first upgrade was refused")
	}
	if _, ok := e.claimChange("show_s01e02"); ok {
		t.Fatal("an upgrade past the run's cap was allowed")
	}
	e.stats = TVSyncStats{} // a new run
	if _, ok := e.claimChange("show_s01e02"); !ok {
		t.Fatal("the next run's first upgrade was refused")
	}
}

// One owner per release per day: a dead release the health job took this morning is left alone
// by that day's TV and movie reapers.
func TestReapersLeaveReleasesTheHealthJobTook(t *testing.T) {
	db := stateDB(t)
	dead := "dead000000000000000000000000000000000000"
	other := "dead100000000000000000000000000000000000"
	for _, h := range []string{dead, other} {
		db.UpsertEpisode("show_s01e01"+h[:5], metadb.EpisodeEntry{EpisodeKey: "show_s01e01" + h[:5], Hash: h, FilePath: "/x/" + h, Source: "single"})
		for range 3 {
			db.RecordMetadataFailure(h)
		}
	}
	// Spread over the span upstream needs.
	db.SQL().Exec(`UPDATE metadata_failures SET first_fail = first_fail - ?`, int64((25 * time.Hour).Seconds()))
	withBudget(t, &dbBudget{db: db, owned: map[string]bool{dead: true}})
	e := p12TVEngine()
	e.db = db
	packs := e.flagDeadPacks()
	if len(packs) != 1 || packs[0].Hash != other {
		t.Fatalf("flagged %+v, want only the release the health job did not take", packs)
	}

	m := p12MovieEngine()
	m.gostorm = NewGoStormClient(p12NoTorrents{}, "http://stub")
	m.db = db
	m.noMKVCache, m.recheckCache, m.noStreamsCache, m.addFailCache = map[string]CacheEntry{}, map[string]CacheEntry{}, map[string]CacheEntry{}, map[string]CacheEntry{}
	m.flagDeadTitles(map[string]movieFile{"tt1": {path: "/m/A_2020_1080p_x.mkv", hash: dead}, "tt2": {path: "/m/B_2020_1080p_y.mkv", hash: other}})
	if m.deadTitles["tt1"] || !m.deadTitles["tt2"] {
		t.Errorf("dead titles %v", m.deadTitles)
	}
}

// A film drop is a change too: with the day's films budget spent the dead stub stays.
func TestFilmDropDeferredPastTheCap(t *testing.T) {
	db := stateDB(t)
	withBudget(t, &dbBudget{db: db, caps: metadb.BudgetCaps{Films: 0}})
	e := p12MovieEngine()
	e.gostorm = NewGoStormClient(p12NoTorrents{}, "http://stub")
	dir := t.TempDir()
	stub := filepath.Join(dir, "Film_2020_1080p_abcdef12.mkv")
	os.WriteFile(stub, []byte(`{}`), 0o644)
	e.deadTitles = map[string]bool{"tt1": true}
	if e.dropDeadStub(context.Background(), "tt1", movieFile{path: stub, hash: "abcdef12"}, true, true) {
		t.Fatal("dropped past the cap")
	}
	if _, err := os.Stat(stub); err != nil {
		t.Errorf("the stub is gone: %v", err)
	}

}

// The numbering table (design Q3) as the replacer and the syncs apply it to a row: a row whose
// own file carries its key's number may be replaced; one whose file carries another number, or
// none, or cannot be read, never is; in an absolute season (ONE PIECE S23) a row numbered past
// every relative count may be, whatever its file says.
func TestNumberingTable(t *testing.T) {
	e := reaperEngine()
	dir := t.TempDir()
	files := map[string][]FileStat{}
	e.releaseFiles = func(h string) (string, []FileStat, bool) { f, ok := files[h]; return "", f, ok }
	agree, pa := stubOf(t, e, files, dir, "Show", 1, 1, "a000000000000000000000000000000000000001", "Show.S01E01.1080p.mkv")
	differ, pd := stubOf(t, e, files, dir, "Show", 1, 2, "a000000000000000000000000000000000000002", "Show.S01E07.1080p.mkv")
	none, pn := stubOf(t, e, files, dir, "Show", 1, 3, "a000000000000000000000000000000000000003", "Show Special.mkv")
	unread, pu := stubOf(t, e, files, dir, "Show", 1, 4, "a000000000000000000000000000000000000004", "Show.S01E04.mkv")
	delete(files, "a000000000000000000000000000000000000004")
	for k, p := range map[string]string{agree: pa, differ: pd, none: pn, unread: pu} {
		e.registry[k] = TVEpisodeEntry{Hash: "x", FilePath: p, Source: "api"}
	}
	e.deadEpisodeKeys = map[string]bool{agree: true, differ: true, none: true, unread: true}
	if _, ok := e.claimChange(agree); !ok {
		t.Error("an agreeing row was not replaced")
	}
	for _, k := range []string{differ, none, unread} {
		if _, ok := e.claimChange(k); ok {
			t.Errorf("%s was replaced", k)
		}
	}
	// ONE PIECE S23 numbers from 1157; seasons count at most 61 episodes.
	op, pp := stubOf(t, e, files, dir, "Op", 23, 1157, "b000000000000000000000000000000000000001", "One Piece S23E07.mkv")
	e.registry[op] = TVEpisodeEntry{Hash: "y", FilePath: pp, Source: "api"}
	e.deadEpisodeKeys[op] = true
	if _, ok := e.claimChange(op); ok {
		t.Fatal("a differing row of a season not known to be absolute was replaced")
	}
	e.absoluteOnly = map[int]int{23: maxRelativeCount(&tmdb.TVDetail{Seasons: []tmdb.Season{{SeasonNumber: 1, EpisodeCount: 61}, {SeasonNumber: 23, EpisodeCount: 40}}})}
	if _, ok := e.claimChange(op); !ok {
		t.Error("an absolute number past every relative count was refused")
	}
	low, pl := stubOf(t, e, files, dir, "Op", 23, 40, "b000000000000000000000000000000000000002", "One Piece S23E07.mkv")
	e.registry[low] = TVEpisodeEntry{Hash: "z", FilePath: pl, Source: "api"}
	e.deadEpisodeKeys[low] = true
	if _, ok := e.claimChange(low); ok {
		t.Error("a number within the relative counts was replaced in a season with a differing row")
	}
}
