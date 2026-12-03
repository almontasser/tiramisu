package engines

import (
	"context"
	"fmt"
	"testing"

	"tiramisu/internal/library"
	"tiramisu/internal/usenetstore"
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
func (b *recordingBackend) Hydrated(context.Context) ([]string, error) { return nil, nil }

// fakeUsenet is a store with one filed release and one search result.
type fakeUsenet struct {
	listed  map[string]usenetstore.Ref
	seen    map[string]bool
	fileErr error
	filed   []string
}

func (f *fakeUsenet) Known(id string) bool  { _, ok := f.listed[id]; return ok || f.seen[id] }
func (f *fakeUsenet) Listed(id string) bool { _, ok := f.listed[id]; return ok }
func (f *fakeUsenet) File(_ context.Context, id string) error {
	if f.Listed(id) {
		return nil // filed already, as the store answers
	}
	f.filed = append(f.filed, id)
	if f.fileErr != nil {
		return f.fileErr
	}
	f.listed[id] = usenetstore.Ref{ID: id, Name: "New.mkv", Size: 7}
	return nil
}
func (f *fakeUsenet) Info(id string) (usenetstore.Ref, bool) { r, ok := f.listed[id]; return r, ok }
func (f *fakeUsenet) Drop(id string) error                   { delete(f.listed, id); return nil }
func (f *fakeUsenet) Refs() []usenetstore.Ref {
	var out []usenetstore.Ref
	for _, r := range f.listed {
		out = append(out, r)
	}
	return out
}

// A filed Usenet release must look like a torrent to the syncs, which drop stubs whose hash
// no backend lists, and must never reach the engine as a magnet.
func TestUsenetReleasesStayOutOfTheEngine(t *testing.T) {
	filed := "ba1fd49d4ed434c7f3b759caf3224783ec22cbce"
	found := "b1e354cb6423ea75791ba0e995a5c7846f0cd180"
	u := &fakeUsenet{listed: map[string]usenetstore.Ref{filed: {ID: filed, Name: "Film.2024.1080p.mkv", Size: 42}}, seen: map[string]bool{found: true}}
	inner := &recordingBackend{}
	b := WithUsenet(inner, u)
	ctx := context.Background()

	if h, ok, err := b.Add(ctx, library.BuildMagnet(filed, "Film", nil), "Film"); h != filed || !ok || err != nil || len(inner.added) != 0 {
		t.Fatalf("Add = %s %v %v, engine saw %v", h, ok, err, inner.added)
	}
	if info, err := b.Info(ctx, filed); err != nil || len(info.FileStats) != 1 || info.FileStats[0].ID != 1 || info.FileStats[0].Length != 42 {
		t.Fatalf("Info = %+v, %v", info, err)
	}
	refs, _ := b.Refs(ctx)
	hyd, _ := b.Hydrated(ctx)
	if len(refs) != 1 || refs[0].Hash != filed || len(hyd) != 1 || hyd[0] != filed {
		t.Fatalf("Refs = %+v, Hydrated = %v", refs, hyd)
	}

	// A search result is filed at add time; a failure is the add's error (a 502).
	u.fileErr = fmt.Errorf("usenet: first article of x refused")
	if _, _, err := b.Add(ctx, library.BuildMagnet(found, "New", nil), "New"); err == nil || len(inner.added) != 0 {
		t.Fatalf("a failed check: %v, engine saw %v", err, inner.added)
	}
	u.fileErr = nil
	if h, _, err := b.Add(ctx, library.BuildMagnet(found, "New", nil), "New"); h != found || err != nil || !u.Listed(found) {
		t.Fatalf("Add of a search result = %s %v", h, err)
	}

	torrent := "0123456789abcdef0123456789abcdef01234567"
	if _, _, err := b.Add(ctx, library.BuildMagnet(torrent, "T", nil), "T"); err != nil || len(inner.added) != 1 {
		t.Fatalf("a torrent must still reach the engine: %v %v", err, inner.added)
	}
	if err := b.Remove(ctx, filed); err != nil || u.Listed(filed) || len(inner.removed) != 0 {
		t.Fatalf("Remove: %v listed=%v engine=%v", err, u.Listed(filed), inner.removed)
	}
	if err := b.Remove(ctx, torrent); err != nil || len(inner.removed) != 1 {
		t.Fatalf("a torrent's Remove must reach the engine: %v", inner.removed)
	}
}
