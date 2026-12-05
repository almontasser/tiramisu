package metadb

import (
	"path/filepath"
	"testing"
	"time"
)

// An answer is kept per release and file, replaced when stored again, and pruned with the
// releases no stub cites.
func TestAudioTracksStoreAndPrune(t *testing.T) {
	d, err := New(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	now := time.Now()
	for _, r := range []struct {
		hash string
		idx  int
		v    string
	}{{"AA", 1, "one"}, {"aa", 2, "two"}, {"bb", 1, "three"}, {"aa", 1, "four"}} {
		if err := d.PutAudioTracks(r.hash, r.idx, r.v, now); err != nil {
			t.Fatal(err)
		}
	}
	got, err := d.AudioTracks()
	if err != nil || len(got) != 3 || got[AudioKey{"aa", 1}] != "four" || got[AudioKey{"aa", 2}] != "two" {
		t.Fatalf("%v %v", got, err)
	}
	if n, err := d.PruneAudioTracks(map[string]bool{"aa": true}); err != nil || n != 1 {
		t.Fatalf("pruned %d %v", n, err)
	}
	if got, _ = d.AudioTracks(); len(got) != 2 {
		t.Errorf("after the prune %v", got)
	}
}
