package metadb

import (
	"database/sql"
	"strings"
	"time"
)

// execHealthSchema creates the health job's tables (P13b). They are fork-only, so each is
// registered by description at 1001 and up, clear of upstream's numbering (26 in v1.14.5),
// as rekeyEpisodes registers 1000.
func (d *DB) execHealthSchema() error {
	if _, err := d.db.Exec(releasePlaybackSchema); err != nil {
		return err
	}
	_, _ = d.db.Exec(`INSERT OR IGNORE INTO schema_version (version, description) VALUES (1001, 'add release_playback')`)
	if _, err := d.db.Exec(releaseHealthSchema); err != nil {
		return err
	}
	_, _ = d.db.Exec(`INSERT OR IGNORE INTO schema_version (version, description) VALUES (1002, 'add release_health')`)
	if _, err := d.db.Exec(changeBudgetSchema); err != nil {
		return err
	}
	_, _ = d.db.Exec(`INSERT OR IGNORE INTO schema_version (version, description) VALUES (1003, 'add change_budget, health_owned')`)
	if _, err := d.db.Exec(healthTriesSchema); err != nil {
		return err
	}
	_, _ = d.db.Exec(`INSERT OR IGNORE INTO schema_version (version, description) VALUES (1004, 'add health_tries, replaced_releases')`)
	// Additive: where a row's score comes from, and the number its own file carries.
	if err := d.addColumn("tv_episodes", "score_src", `ALTER TABLE tv_episodes ADD COLUMN score_src TEXT DEFAULT ''`); err != nil {
		return err
	}
	if err := d.addColumn("tv_episodes", "source_se", `ALTER TABLE tv_episodes ADD COLUMN source_se TEXT`); err != nil {
		return err
	}
	_, _ = d.db.Exec(`INSERT OR IGNORE INTO schema_version (version, description) VALUES (1005, 'add tv_episodes.score_src, source_se')`)
	if _, err := d.db.Exec(audioTracksSchema); err != nil {
		return err
	}
	_, _ = d.db.Exec(`INSERT OR IGNORE INTO schema_version (version, description) VALUES (1006, 'add audio_tracks')`)
	if _, err := d.db.Exec(releaseChecksSchema); err != nil {
		return err
	}
	_, _ = d.db.Exec(`INSERT OR IGNORE INTO schema_version (version, description) VALUES (1007, 'add release_checks')`)
	if _, err := d.db.Exec(releaseProbesSchema); err != nil {
		return err
	}
	_, _ = d.db.Exec(`INSERT OR IGNORE INTO schema_version (version, description) VALUES (1008, 'add release_probes')`)
	// Additive: how many probes ran at once, and who probed. The rows from before ran 4 at a
	// time (workers 0 here) and are never counted toward a verdict.
	if err := d.addColumn("release_probes", "workers", `ALTER TABLE release_probes ADD COLUMN workers INTEGER NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	if err := d.addColumn("release_probes", "source", `ALTER TABLE release_probes ADD COLUMN source TEXT NOT NULL DEFAULT 'run'`); err != nil {
		return err
	}
	_, _ = d.db.Exec(`INSERT OR IGNORE INTO schema_version (version, description) VALUES (1009, 'add release_probes.workers, source')`)
	return nil
}

// release_probes keeps the speed probes of torrents: slow is why the probe would have been a
// slow playback (” when not), with the film's bitrate (bytes/s), the waiting past the grace
// and its longest wait (ms). A probe that found no bitrate in the file's head has neither slow
// nor bitrate: it judged nothing. workers is how many probes ran at once (0: a row from before
// the column, when 4 did); source is ProbeRun or ProbeFiling. The last KeepReads of a release
// are kept.
const releaseProbesSchema = `
CREATE TABLE IF NOT EXISTS release_probes (
    hash       TEXT    NOT NULL,
    at         INTEGER NOT NULL,
    slow       TEXT    NOT NULL DEFAULT '',
    bitrate    INTEGER NOT NULL DEFAULT 0,
    waited_ms  INTEGER NOT NULL DEFAULT 0,
    longest_ms INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_release_probes ON release_probes(hash, at);`

// The sources of a speed probe.
const (
	// ProbeRun is the health job's probe of a filed torrent.
	ProbeRun = "run"
	// ProbeFiling is a candidate's probe before it was filed, or a hand-filed torrent's.
	ProbeFiling = "filing"
)

// ProbeRow is one speed probe of a torrent.
type ProbeRow struct {
	Hash    string
	At      int64  // Unix seconds
	Slow    string // why it would have been a slow playback; "" when it would not
	Bitrate int64  // the film's bytes per second; 0 with Slow "" when the probe judged nothing
	Waited  time.Duration
	Longest time.Duration
	// Workers is how many probes ran at once: 0 for a row from before the column.
	Workers int
	Source  string // ProbeRun or ProbeFiling
}

// Unknown: the probe found no bitrate in the file's head, so it judged nothing.
func (p ProbeRow) Unknown() bool { return p.Slow == "" && p.Bitrate <= 0 }

// AddProbe stores one speed probe of a torrent and keeps its last KeepReads.
func (d *DB) AddProbe(p ProbeRow) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	hash := strings.ToLower(p.Hash)
	if p.Source == "" {
		p.Source = ProbeRun
	}
	if _, err := tx.Exec(`INSERT INTO release_probes (hash, at, slow, bitrate, waited_ms, longest_ms, workers, source) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		hash, p.At, p.Slow, p.Bitrate, p.Waited.Milliseconds(), p.Longest.Milliseconds(), p.Workers, p.Source); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM release_probes WHERE hash = ? AND rowid NOT IN
		(SELECT rowid FROM release_probes WHERE hash = ? ORDER BY at DESC, rowid DESC LIMIT ?)`,
		hash, hash, KeepReads); err != nil {
		return err
	}
	return tx.Commit()
}

// ProbeHistories returns the stored speed probes of every torrent, oldest first.
func (d *DB) ProbeHistories() (map[string][]ProbeRow, error) {
	rows, err := d.reader().Query(`SELECT hash, at, slow, bitrate, waited_ms, longest_ms, workers, source
		FROM release_probes ORDER BY hash, at, rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]ProbeRow{}
	for rows.Next() {
		p, err := scanProbe(rows)
		if err != nil {
			return nil, err
		}
		out[p.Hash] = append(out[p.Hash], p)
	}
	return out, rows.Err()
}

// LatestProbe returns a torrent's last stored speed probe, false when it has none.
func (d *DB) LatestProbe(hash string) (ProbeRow, bool, error) {
	rows, err := d.reader().Query(`SELECT hash, at, slow, bitrate, waited_ms, longest_ms, workers, source
		FROM release_probes WHERE hash = ? ORDER BY at DESC, rowid DESC LIMIT 1`, strings.ToLower(hash))
	if err != nil {
		return ProbeRow{}, false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return ProbeRow{}, false, rows.Err()
	}
	p, err := scanProbe(rows)
	return p, err == nil, err
}

func scanProbe(rows *sql.Rows) (ProbeRow, error) {
	var p ProbeRow
	var waited, longest int64
	err := rows.Scan(&p.Hash, &p.At, &p.Slow, &p.Bitrate, &waited, &longest, &p.Workers, &p.Source)
	p.Waited, p.Longest = time.Duration(waited)*time.Millisecond, time.Duration(longest)*time.Millisecond
	return p, err
}

// release_checks keeps the health job's article checks of each filed Usenet release (a STAT
// sample, AltMount's health check): ok when every sampled article was on a server. Apart from
// release_health's reads, so a tail read that arrives never hides a check that found a hole.
// The last KeepReads of a release are kept.
const releaseChecksSchema = `
CREATE TABLE IF NOT EXISTS release_checks (
    hash TEXT    NOT NULL,
    at   INTEGER NOT NULL,
    ok   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_release_checks ON release_checks(hash, at);`

// AddCheck stores one article check of a Usenet release and keeps its last KeepReads.
func (d *DB) AddCheck(hash string, at time.Time, ok bool) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	hash = strings.ToLower(hash)
	if _, err := tx.Exec(`INSERT INTO release_checks (hash, at, ok) VALUES (?, ?, ?)`, hash, at.Unix(), ok); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM release_checks WHERE hash = ? AND rowid NOT IN
		(SELECT rowid FROM release_checks WHERE hash = ? ORDER BY at DESC, rowid DESC LIMIT ?)`,
		hash, hash, KeepReads); err != nil {
		return err
	}
	return tx.Commit()
}

// release_health keeps what the health job measured of each filed release: a tracker scrape
// (seeders, leechers) or a Usenet read (ok). Only the last KeepScrapes scrapes and KeepReads
// reads of a release are kept, as swarm-health.py kept them.
const releaseHealthSchema = `
CREATE TABLE IF NOT EXISTS release_health (
    hash     TEXT    NOT NULL,
    at       INTEGER NOT NULL,
    kind     TEXT    NOT NULL CHECK(kind IN ('scrape','read')),
    seeders  INTEGER NOT NULL DEFAULT 0,
    leechers INTEGER NOT NULL DEFAULT 0,
    ok       INTEGER NOT NULL DEFAULT 1
);
CREATE INDEX IF NOT EXISTS idx_release_health ON release_health(hash, kind, at);`

// KeepScrapes and KeepReads are swarm-health.py's KEEP_SCRAPES and KEEP_READS.
const (
	KeepScrapes = 8
	KeepReads   = 4
)

// HealthPoint is one measurement of a release (Unix seconds).
type HealthPoint struct {
	At       int64
	Seeders  int
	Leechers int
	OK       bool
}

// HealthHistory is what release_health holds of one release, oldest first.
type HealthHistory struct {
	Scrapes []HealthPoint
	Reads   []HealthPoint
	Checks  []HealthPoint // release_checks: a Usenet release's article checks
}

// ScrapeCount is one hash's answer from the trackers.
type ScrapeCount struct {
	Seeders  int
	Leechers int
}

// AddScrapes stores one scrape per hash at at and keeps each hash's last KeepScrapes.
func (d *DB) AddScrapes(at time.Time, counts map[string]ScrapeCount) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for h, c := range counts {
		h = strings.ToLower(h)
		if _, err := tx.Exec(`INSERT INTO release_health (hash, at, kind, seeders, leechers, ok) VALUES (?, ?, 'scrape', ?, ?, 1)`,
			h, at.Unix(), c.Seeders, c.Leechers); err != nil {
			return err
		}
		if err := pruneHealthTx(tx, h, "scrape", KeepScrapes); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// AddRead stores one read of a release and keeps its last KeepReads: a Usenet read, or the
// health job's middle read of a low torrent (which only orders those reads: a torrent's
// verdict rests on its scrapes and its failure counter).
func (d *DB) AddRead(hash string, at time.Time, ok bool) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	hash = strings.ToLower(hash)
	if _, err := tx.Exec(`INSERT INTO release_health (hash, at, kind, ok) VALUES (?, ?, 'read', ?)`,
		hash, at.Unix(), ok); err != nil {
		return err
	}
	if err := pruneHealthTx(tx, hash, "read", KeepReads); err != nil {
		return err
	}
	return tx.Commit()
}

func pruneHealthTx(tx *sql.Tx, hash, kind string, keep int) error {
	_, err := tx.Exec(`DELETE FROM release_health WHERE hash = ? AND kind = ? AND rowid NOT IN
		(SELECT rowid FROM release_health WHERE hash = ? AND kind = ? ORDER BY at DESC, rowid DESC LIMIT ?)`,
		hash, kind, hash, kind, keep)
	return err
}

// PruneHealth drops the measurements of releases no longer filed (keep lists the filed ones).
func (d *DB) PruneHealth(keep map[string]bool) (int, error) {
	rows, err := d.reader().Query(`SELECT DISTINCT hash FROM release_health`)
	if err != nil {
		return 0, err
	}
	var gone []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			rows.Close()
			return 0, err
		}
		if !keep[h] {
			gone = append(gone, h)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for _, h := range gone {
		if _, err := tx.Exec(`DELETE FROM release_health WHERE hash = ?`, h); err != nil {
			return 0, err
		}
	}
	// The article checks and speed probes of releases no longer filed go too.
	crow, err := tx.Query(`SELECT DISTINCT hash FROM release_checks UNION SELECT DISTINCT hash FROM release_probes`)
	if err != nil {
		return 0, err
	}
	var goneChecks []string
	for crow.Next() {
		var h string
		if err := crow.Scan(&h); err != nil {
			crow.Close()
			return 0, err
		}
		if !keep[h] {
			goneChecks = append(goneChecks, h)
		}
	}
	crow.Close()
	if err := crow.Err(); err != nil {
		return 0, err
	}
	for _, h := range goneChecks {
		if _, err := tx.Exec(`DELETE FROM release_checks WHERE hash = ?`, h); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(`DELETE FROM release_probes WHERE hash = ?`, h); err != nil {
			return 0, err
		}
	}
	return len(gone), tx.Commit()
}

// HealthHistories returns every release's measurements, oldest first.
func (d *DB) HealthHistories() (map[string]*HealthHistory, error) {
	rows, err := d.reader().Query(`SELECT hash, kind, at, seeders, leechers, ok FROM release_health ORDER BY hash, kind, at, rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*HealthHistory{}
	for rows.Next() {
		var h, kind string
		var p HealthPoint
		if err := rows.Scan(&h, &kind, &p.At, &p.Seeders, &p.Leechers, &p.OK); err != nil {
			return nil, err
		}
		hh := out[h]
		if hh == nil {
			hh = &HealthHistory{}
			out[h] = hh
		}
		if kind == "read" {
			hh.Reads = append(hh.Reads, p)
		} else {
			hh.Scrapes = append(hh.Scrapes, p)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	crows, err := d.reader().Query(`SELECT hash, at, ok FROM release_checks ORDER BY hash, at, rowid`)
	if err != nil {
		return nil, err
	}
	defer crows.Close()
	for crows.Next() {
		var h string
		var p HealthPoint
		if err := crows.Scan(&h, &p.At, &p.OK); err != nil {
			return nil, err
		}
		hh := out[h]
		if hh == nil {
			hh = &HealthHistory{}
			out[h] = hh
		}
		hh.Checks = append(hh.Checks, p)
	}
	return out, crows.Err()
}

// change_budget holds per-day counters of what the health job and the syncs changed in the
// library (P13b section 6): replacements and drops of episodes and films, and upgrades of
// each. health_owned lists the releases the health job took on a day: that day's sync reaper
// leaves them alone. Days are local dates (2006-01-02).
const changeBudgetSchema = `
CREATE TABLE IF NOT EXISTS change_budget (
    day  TEXT    NOT NULL,
    kind TEXT    NOT NULL,
    used INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (day, kind)
);
CREATE TABLE IF NOT EXISTS health_owned (
    hash TEXT NOT NULL,
    day  TEXT NOT NULL,
    PRIMARY KEY (hash, day)
);`

// The change_budget kinds.
const (
	BudgetEpisodes        = "episodes"
	BudgetFilms           = "films"
	BudgetUpgradeEpisodes = "upgrade_episodes"
	BudgetUpgradeFilms    = "upgrade_films"
)

// BudgetCaps are the daily caps of change_budget.
type BudgetCaps struct {
	Episodes        int `json:"episodes"`
	Films           int `json:"films"`
	UpgradeEpisodes int `json:"upgrade_episodes"`
	UpgradeFilms    int `json:"upgrade_films"`
}

// Cap is the cap of a kind; 0 for an unknown kind.
func (c BudgetCaps) Cap(kind string) int {
	switch kind {
	case BudgetEpisodes:
		return c.Episodes
	case BudgetFilms:
		return c.Films
	case BudgetUpgradeEpisodes:
		return c.UpgradeEpisodes
	case BudgetUpgradeFilms:
		return c.UpgradeFilms
	}
	return 0
}

// ReserveChange takes n of a kind's daily budget when that keeps it within limit; false, and
// nothing taken, when it does not. One statement, so two callers never both take the last one.
func (d *DB) ReserveChange(day, kind string, n, limit int) (bool, error) {
	if n <= 0 {
		return true, nil
	}
	if _, err := d.db.Exec(`INSERT OR IGNORE INTO change_budget (day, kind, used) VALUES (?, ?, 0)`, day, kind); err != nil {
		return false, err
	}
	res, err := d.db.Exec(`UPDATE change_budget SET used = used + ? WHERE day = ? AND kind = ? AND used + ? <= ?`,
		n, day, kind, n, limit)
	if err != nil {
		return false, err
	}
	got, err := res.RowsAffected()
	return got == 1, err
}

// RefundChange gives back n of a kind's budget a change that did not happen had taken.
func (d *DB) RefundChange(day, kind string, n int) error {
	_, err := d.db.Exec(`UPDATE change_budget SET used = max(used - ?, 0) WHERE day = ? AND kind = ?`, n, day, kind)
	return err
}

// ChangesUsed returns the budget a day used, by kind.
func (d *DB) ChangesUsed(day string) (map[string]int, error) {
	rows, err := d.reader().Query(`SELECT kind, used FROM change_budget WHERE day = ?`, day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}

// OwnReleases records that the health job took these releases on day, and forgets the days
// before it (with their budget counters, kept a week).
func (d *DB) OwnReleases(day string, hashes []string) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM health_owned WHERE day < ?`, day); err != nil {
		return err
	}
	for _, h := range hashes {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO health_owned (hash, day) VALUES (?, ?)`, strings.ToLower(h), day); err != nil {
			return err
		}
	}
	if t, err := time.Parse("2006-01-02", day); err == nil {
		_, _ = tx.Exec(`DELETE FROM change_budget WHERE day < ?`, t.AddDate(0, 0, -7).Format("2006-01-02"))
	}
	return tx.Commit()
}

// OwnedOn reports whether the health job took a release on day.
func (d *DB) OwnedOn(day, hash string) bool {
	var n int
	err := d.reader().QueryRow(`SELECT COUNT(*) FROM health_owned WHERE hash = ? AND day = ?`, strings.ToLower(hash), day).Scan(&n)
	return err == nil && n > 0
}

// health_tries is what the health job remembers of each thing it searched (an episode key, a
// film, a season to upgrade, a show with holes): when it last searched it without a result, and
// the first and last of its Strict searches that found nothing, for the drop rule.
// replaced_releases keeps the release an episode or film was replaced from, never filed again
// for it, as episode_gaps.dead_hash does for the reaper.
const healthTriesSchema = `
CREATE TABLE IF NOT EXISTS health_tries (
    key         TEXT PRIMARY KEY,
    last_try    INTEGER NOT NULL DEFAULT 0,
    first_empty INTEGER NOT NULL DEFAULT 0,
    last_empty  INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS replaced_releases (
    key  TEXT NOT NULL,
    hash TEXT NOT NULL,
    at   INTEGER NOT NULL,
    PRIMARY KEY (key, hash)
);`

// HealthTry is one row of health_tries (Unix seconds).
type HealthTry struct {
	LastTry, FirstEmpty, LastEmpty int64
}

// HealthTries returns every row of health_tries.
func (d *DB) HealthTries() (map[string]HealthTry, error) {
	rows, err := d.reader().Query(`SELECT key, last_try, first_empty, last_empty FROM health_tries`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]HealthTry{}
	for rows.Next() {
		var k string
		var t HealthTry
		if err := rows.Scan(&k, &t.LastTry, &t.FirstEmpty, &t.LastEmpty); err != nil {
			return nil, err
		}
		out[k] = t
	}
	return out, rows.Err()
}

// StampTry records a search of key that changed nothing; found, that it found something, which
// ends a run of searches that found nothing.
func (d *DB) StampTry(key string, at time.Time, found bool) error {
	_, err := d.db.Exec(`INSERT INTO health_tries (key, last_try) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET last_try = excluded.last_try,
			first_empty = CASE WHEN ? THEN 0 ELSE first_empty END,
			last_empty  = CASE WHEN ? THEN 0 ELSE last_empty END`, key, at.Unix(), found, found)
	return err
}

// RecordEmpty records a Strict search of key that found nothing, and returns the first such
// search not since cleared.
func (d *DB) RecordEmpty(key string, at time.Time) (first time.Time, err error) {
	if _, err = d.db.Exec(`INSERT INTO health_tries (key, last_try, first_empty, last_empty) VALUES (?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET last_try = excluded.last_try, last_empty = excluded.last_empty,
			first_empty = CASE WHEN first_empty = 0 THEN excluded.first_empty ELSE first_empty END`,
		key, at.Unix(), at.Unix(), at.Unix()); err != nil {
		return
	}
	var f int64
	err = d.db.QueryRow(`SELECT first_empty FROM health_tries WHERE key = ?`, key).Scan(&f)
	return time.Unix(f, 0), err
}

// ClearTry forgets key: it was replaced, or a search found something.
func (d *DB) ClearTry(key string) error {
	_, err := d.db.Exec(`DELETE FROM health_tries WHERE key = ?`, key)
	return err
}

// RecordReplaced remembers that key was replaced from hash.
func (d *DB) RecordReplaced(key, hash string, at time.Time) error {
	_, err := d.db.Exec(`INSERT OR IGNORE INTO replaced_releases (key, hash, at) VALUES (?, ?, ?)`, key, strings.ToLower(hash), at.Unix())
	return err
}

// ReplacedFrom returns the releases each key was replaced from.
func (d *DB) ReplacedFrom() (map[string][]string, error) {
	rows, err := d.reader().Query(`SELECT key, hash FROM replaced_releases`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var k, h string
		if err := rows.Scan(&k, &h); err != nil {
			return nil, err
		}
		out[k] = append(out[k], h)
	}
	return out, rows.Err()
}

// WasReplaced reports whether key was replaced from hash.
func (d *DB) WasReplaced(key, hash string) bool {
	var n int
	err := d.reader().QueryRow(`SELECT COUNT(*) FROM replaced_releases WHERE key = ? AND hash = ?`, key, strings.ToLower(hash)).Scan(&n)
	return err == nil && n > 0
}

// audio_tracks keeps what Jellyfin said of a filed file's audio (the health job's undub pass),
// keyed by release and file: a file's tracks never change, so an answer never expires. tracks
// is the answer as the job stores it (JSON).
const audioTracksSchema = `
CREATE TABLE IF NOT EXISTS audio_tracks (
    hash       TEXT    NOT NULL,
    file_index INTEGER NOT NULL,
    tracks     TEXT    NOT NULL,
    read_at    INTEGER NOT NULL,
    PRIMARY KEY (hash, file_index)
);`

// AudioKey is a filed file: its release and its index in it.
type AudioKey struct {
	Hash      string
	FileIndex int
}

// AudioTracks returns every stored answer.
func (d *DB) AudioTracks() (map[AudioKey]string, error) {
	rows, err := d.reader().Query(`SELECT hash, file_index, tracks FROM audio_tracks`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[AudioKey]string{}
	for rows.Next() {
		var k AudioKey
		var t string
		if err := rows.Scan(&k.Hash, &k.FileIndex, &t); err != nil {
			return nil, err
		}
		out[k] = t
	}
	return out, rows.Err()
}

// PutAudioTracks stores the answer for one file.
func (d *DB) PutAudioTracks(hash string, fileIndex int, tracks string, at time.Time) error {
	_, err := d.db.Exec(`INSERT INTO audio_tracks (hash, file_index, tracks, read_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(hash, file_index) DO UPDATE SET tracks = excluded.tracks, read_at = excluded.read_at`,
		strings.ToLower(hash), fileIndex, tracks, at.Unix())
	return err
}

// PruneAudioTracks drops the answers of releases not in keep, as PruneHealth does.
func (d *DB) PruneAudioTracks(keep map[string]bool) (int, error) {
	rows, err := d.reader().Query(`SELECT DISTINCT hash FROM audio_tracks`)
	if err != nil {
		return 0, err
	}
	var gone []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			rows.Close()
			return 0, err
		}
		if !keep[h] {
			gone = append(gone, h)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for _, h := range gone {
		if _, err := tx.Exec(`DELETE FROM audio_tracks WHERE hash = ?`, h); err != nil {
			return 0, err
		}
	}
	return len(gone), tx.Commit()
}
