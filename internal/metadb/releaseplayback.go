package metadb

import "time"

// slowDayGap is how far apart two slow sessions must be to count twice: one bad evening on the
// network path (VPN, ISP) must not condemn a release on its own.
const slowDayGap = 24 * time.Hour

const releasePlaybackSchema = `
CREATE TABLE IF NOT EXISTS release_playback (
    hash           TEXT PRIMARY KEY,
    sessions       INTEGER NOT NULL DEFAULT 0,
    slow_sessions  INTEGER NOT NULL DEFAULT 0,
    last_slow      INTEGER NOT NULL DEFAULT 0,
    prev_slow      INTEGER NOT NULL DEFAULT 0,
    worst_stall_ms INTEGER NOT NULL DEFAULT 0,
    last_session   INTEGER NOT NULL DEFAULT 0
);`

// RecordPlayback counts one real playback session of a release, ended at at. A slow one counts
// toward slow_sessions only a day after the last one that counted; prev_slow keeps the one before
// it, so "slow on two days of a window" is one comparison. stallMS is the session's longest wait.
func (d *DB) RecordPlayback(hash string, slow bool, stallMS int64, at time.Time) error {
	slowN, slowAt := 0, int64(0)
	if slow {
		slowN, slowAt = 1, at.Unix()
	}
	// SET expressions read the row as it was, so their order does not matter.
	_, err := d.db.Exec(`
		INSERT INTO release_playback (hash, sessions, slow_sessions, last_slow, prev_slow, worst_stall_ms, last_session)
		VALUES (?1, 1, ?2, ?3, 0, ?4, ?5)
		ON CONFLICT(hash) DO UPDATE SET
			sessions       = sessions + 1,
			slow_sessions  = slow_sessions + (excluded.slow_sessions = 1 AND excluded.last_slow - last_slow >= ?6),
			prev_slow      = CASE WHEN excluded.slow_sessions = 1 AND excluded.last_slow - last_slow >= ?6 THEN last_slow ELSE prev_slow END,
			last_slow      = CASE WHEN excluded.slow_sessions = 1 AND excluded.last_slow - last_slow >= ?6 THEN excluded.last_slow ELSE last_slow END,
			worst_stall_ms = max(worst_stall_ms, excluded.worst_stall_ms),
			last_session   = excluded.last_session`,
		hash, slowN, slowAt, stallMS, at.Unix(), int64(slowDayGap.Seconds()))
	return err
}

// ReleasePlayback is one row of release_playback (Unix seconds).
type ReleasePlayback struct {
	Hash         string `json:"hash"`
	Sessions     int64  `json:"sessions"`
	SlowSessions int64  `json:"slow_sessions"`
	LastSlow     int64  `json:"last_slow"`
	PrevSlow     int64  `json:"prev_slow"`
	WorstStallMS int64  `json:"worst_stall_ms"`
}

// SlowReleases lists the releases slow in two counted sessions since since, worst stall first.
func (d *DB) SlowReleases(since time.Time) ([]ReleasePlayback, error) {
	rows, err := d.reader().Query(`SELECT lower(hash), sessions, slow_sessions, last_slow, prev_slow, worst_stall_ms
		FROM release_playback WHERE prev_slow >= ? ORDER BY worst_stall_ms DESC`, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReleasePlayback{} // [] not null when empty
	for rows.Next() {
		var p ReleasePlayback
		if err := rows.Scan(&p.Hash, &p.Sessions, &p.SlowSessions, &p.LastSlow, &p.PrevSlow, &p.WorstStallMS); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// PlayedSince lists the releases with a real playback that ended at or after since.
func (d *DB) PlayedSince(since time.Time) (map[string]bool, error) {
	return d.hashesSince(`SELECT lower(hash) FROM release_playback WHERE last_session >= ?`, since)
}

// SlowOnceSince lists the releases with a slow playback session at or after since: one is
// enough, where a verdict needs two days (SlowReleases).
func (d *DB) SlowOnceSince(since time.Time) (map[string]bool, error) {
	return d.hashesSince(`SELECT lower(hash) FROM release_playback WHERE last_slow >= ?`, since)
}

func (d *DB) hashesSince(query string, since time.Time) (map[string]bool, error) {
	rows, err := d.reader().Query(query, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out[h] = true
	}
	return out, rows.Err()
}
