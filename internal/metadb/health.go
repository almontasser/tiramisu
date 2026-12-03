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
	return nil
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

// AddRead stores one Usenet read of a release and keeps its last KeepReads.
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
	return out, rows.Err()
}
