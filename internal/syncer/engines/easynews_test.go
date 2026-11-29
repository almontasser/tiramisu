package engines

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"tiramisu/internal/easynews"
	"tiramisu/internal/library"
)

type recordingBackend struct {
	Backend
	added, removed []string
}

func (b *recordingBackend) Add(_ context.Context, link, _ string) (string, bool, error) {
	b.added = append(b.added, link)
	return library.HashFromMagnet(link), true, nil
}
func (b *recordingBackend) Remove(_ context.Context, hash string) error {
	b.removed = append(b.removed, hash)
	return nil
}
func (b *recordingBackend) Refs(context.Context) ([]TorrentRef, error) { return nil, nil }

// A filed Easynews item must look like a torrent to the syncs, which drop stubs whose hash
// no backend lists, and must never reach the engine as a magnet.
func TestEasynewsItemsStayOutOfTheEngine(t *testing.T) {
	dir := t.TempDir()
	it := easynews.Item{Hash: "aa", Filename: "Film.2024.1080p", Ext: ".mkv", Size: 42}
	if err := os.WriteFile(filepath.Join(dir, "easynews.json"), []byte(`[{"hash":"aa","filename":"Film.2024.1080p","ext":".mkv","size":42}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	sv, err := easynews.Start(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	old := easynews.Active
	easynews.Active = sv
	defer func() { easynews.Active = old }()

	inner := &recordingBackend{}
	b := WithEasynews(inner)
	id := it.ID()
	if h, ok, err := b.Add(context.Background(), library.BuildMagnet(id, "Film", nil), "Film"); h != id || !ok || err != nil || len(inner.added) != 0 {
		t.Fatalf("Add = %s %v %v, engine saw %v", h, ok, err, inner.added)
	}
	if info, err := b.Info(context.Background(), id); err != nil || len(info.FileStats) != 1 || info.FileStats[0].ID != 1 || info.FileStats[0].Length != 42 {
		t.Fatalf("Info = %+v, %v", info, err)
	}
	refs, _ := b.Refs(context.Background())
	if len(refs) != 1 || refs[0].Hash != id {
		t.Fatalf("Refs = %+v", refs)
	}
	torrent := "0123456789abcdef0123456789abcdef01234567"
	if _, _, err := b.Add(context.Background(), library.BuildMagnet(torrent, "T", nil), "T"); err != nil || len(inner.added) != 1 {
		t.Fatalf("a torrent must still reach the engine: %v %v", err, inner.added)
	}
	if err := b.Remove(context.Background(), id); err != nil || sv.Kept(id) || len(inner.removed) != 0 {
		t.Fatalf("Remove: %v kept=%v engine=%v", err, sv.Kept(id), inner.removed)
	}
}
