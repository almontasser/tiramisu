package metadb

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// A release_probes table from before the columns gets them, its rows reading as 4-at-a-time
// health-run probes (workers 0); new rows keep their workers and source, the last KeepReads of
// a release are kept, and a probe with no verdict reads as Unknown.
func TestProbeRowsMigrateAndRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	// The table as 1008 created it, with one row.
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE release_probes (hash TEXT NOT NULL, at INTEGER NOT NULL,
		slow TEXT NOT NULL DEFAULT '', bitrate INTEGER NOT NULL DEFAULT 0,
		waited_ms INTEGER NOT NULL DEFAULT 0, longest_ms INTEGER NOT NULL DEFAULT 0);
		INSERT INTO release_probes (hash, at, slow, bitrate) VALUES ('aaaa', 100, 'a read gave up', 1000)`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	d, err := New(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	hist, err := d.ProbeHistories()
	if err != nil {
		t.Fatal(err)
	}
	if rows := hist["aaaa"]; len(rows) != 1 || rows[0].Workers != 0 || rows[0].Source != ProbeRun || rows[0].Slow == "" {
		t.Fatalf("the old row: %+v", rows)
	}
	for i := range KeepReads + 1 {
		p := ProbeRow{Hash: "AAAA", At: int64(200 + i), Bitrate: 1000, Workers: 1, Source: ProbeFiling, Waited: 1500 * time.Millisecond}
		if err := d.AddProbe(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.AddProbe(ProbeRow{Hash: "bbbb", At: 300, Workers: 1}); err != nil {
		t.Fatal(err)
	}
	hist, err = d.ProbeHistories()
	if err != nil {
		t.Fatal(err)
	}
	if rows := hist["aaaa"]; len(rows) != KeepReads || rows[0].At != 201 || rows[len(rows)-1].Source != ProbeFiling ||
		rows[len(rows)-1].Waited != 1500*time.Millisecond {
		t.Errorf("kept %+v; want the last %d, oldest first", rows, KeepReads)
	}
	if rows := hist["bbbb"]; len(rows) != 1 || !rows[0].Unknown() || rows[0].Source != ProbeRun {
		t.Errorf("a probe with no verdict: %+v", rows)
	}
	last, ok, err := d.LatestProbe("AAAA")
	if err != nil || !ok || last.At != int64(200+KeepReads) {
		t.Errorf("latest %+v %v %v", last, ok, err)
	}
	if _, ok, err := d.LatestProbe("cccc"); ok || err != nil {
		t.Errorf("a torrent never probed: %v %v", ok, err)
	}
}
