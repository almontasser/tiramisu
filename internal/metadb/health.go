package metadb

// execHealthSchema creates the health job's tables (P13b). They are fork-only, so each is
// registered by description at 1001 and up, clear of upstream's numbering (26 in v1.14.5),
// as rekeyEpisodes registers 1000.
func (d *DB) execHealthSchema() error {
	if _, err := d.db.Exec(releasePlaybackSchema); err != nil {
		return err
	}
	_, _ = d.db.Exec(`INSERT OR IGNORE INTO schema_version (version, description) VALUES (1001, 'add release_playback')`)
	return nil
}
