package library

import (
	"context"
	"testing"

	"tiramisu/internal/metadb"
)

type diagDB struct{}

func (diagDB) ListGoStormTorrentRefs() ([]metadb.TorrentRef, error) { return nil, nil }
func (diagDB) AudioRefs() ([]metadb.AudioRef, error)                { return nil, nil }
func (diagDB) InodeFiles() ([]metadb.InodeFile, error)              { return nil, nil }
func (diagDB) MetadataFailureHashes() ([]string, error)             { return nil, nil }
func (diagDB) EpisodeRefs() ([]metadb.EpisodeEntry, error)          { return nil, nil }

type refsGoStorm struct {
	fakeGoStorm
	refs []TorrentRef
}

func (f *refsGoStorm) ListTorrentRefs(context.Context) ([]TorrentRef, error) { return f.refs, nil }

// The consistency check counts a release the backend lists outside the engine's DB (Usenet)
// as present, never as a missing torrent nor an orphan candidate.
func TestConsistencyCountsUsenetReleasesPresent(t *testing.T) {
	const id = "ba1fd49d4ed434c7f3b759caf3224783ec22cbce"
	m := New(Config{MoviesDir: t.TempDir(), TVDir: t.TempDir(), GoStorm: &refsGoStorm{refs: []TorrentRef{{Hash: id, Title: "Film.mkv"}}}})
	snap, err := m.snapshotRefs(context.Background(), diagDB{})
	if err != nil {
		t.Fatal(err)
	}
	if !snap.engine[diagHash(id)] {
		t.Errorf("a Usenet release is not counted present")
	}
	if len(snap.torrents) != 0 {
		t.Errorf("a Usenet release became an orphan candidate: %+v", snap.torrents)
	}
}
