package usenetstore

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"tiramisu/internal/usenet"
)

// postRelease is a layout of n bytes, as FromNZB returns one for a video posted as is.
func postRelease(n int64) *usenet.Release {
	return &usenet.Release{Name: "random.mkv", Size: n,
		Volumes: []usenet.Volume{{Name: "random.mkv", Size: n, PartSize: n, IDs: []string{"a@b"}}},
		Extents: []usenet.Extent{{Volume: 0, Offset: 0, Length: n}}}
}

// legacyRaws reads easynews.json as its items' raw JSON.
func legacyRaws(t *testing.T, dir string) []json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "easynews.json"))
	if err != nil {
		t.Fatal(err)
	}
	var raws []json.RawMessage
	if err := json.Unmarshal(data, &raws); err != nil {
		t.Fatal(err)
	}
	return raws
}

func compact(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(v)
	return string(out)
}

// A converted post keeps its id, name and size in Refs, is no longer parked, and its layout
// serves it; easynews.json loses only that item, the others keeping their JSON and order.
func TestConvertKeepsTheIDNameAndSize(t *testing.T) {
	dir := copyState(t)
	before := legacyRaws(t, dir)
	s, err := Open(dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	posts := s.Posts()
	if len(posts) != 1 || posts[0].ID != postID || posts[0].Size != 4294967296 ||
		posts[0].Filename != "Film.2024.1080p.WEB-DL.DDP5.1.H.264-GRP" || posts[0].Ext != ".mkv" {
		t.Fatalf("Posts() = %+v", posts)
	}
	refsBefore := s.Refs()
	when := time.Date(2026, 12, 4, 1, 2, 3, 0, time.UTC)
	if err := s.Convert(postID, postRelease(4294967296), Source{GUID: "easynews:abc", Indexer: "easynews"}, when); err != nil {
		t.Fatal(err)
	}
	// Reopened, as the minimal build loads it.
	s2, err := Open(dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s2.Parked(postID) || !s2.Listed(postID) {
		t.Fatalf("after convert: parked %v listed %v", s2.Parked(postID), s2.Listed(postID))
	}
	refsAfter := s2.Refs()
	byID := func(refs []Ref) map[string]Ref {
		m := map[string]Ref{}
		for _, r := range refs {
			m[r.ID] = r
		}
		return m
	}
	if a, b := byID(refsBefore), byID(refsAfter); len(a) != len(b) {
		t.Fatalf("refs %v -> %v", refsBefore, refsAfter)
	} else {
		for id, r := range a {
			if b[id] != r {
				t.Errorf("ref %s: %+v -> %+v", id, r, b[id])
			}
		}
	}
	e, ok := s2.Filed(postID)
	if !ok || e.Name != "Film.2024.1080p.WEB-DL.DDP5.1.H.264-GRP" || e.Ext != ".mkv" || e.Size != 4294967296 ||
		e.GUID != "easynews:abc" || e.Indexer != "easynews" || !e.Filed.Equal(when) {
		t.Errorf("entry %+v %v", e, ok)
	}
	if r, err := s2.release(postID); err != nil || r.Size != 4294967296 || r.GUID != "easynews:abc" {
		t.Errorf("layout %+v %v", r, err)
	}
	if s2.Serve(postID) == nil {
		t.Error("no reader")
	}
	after := legacyRaws(t, dir)
	if len(after) != len(before)-1 {
		t.Fatalf("easynews.json: %d items, want %d", len(after), len(before)-1)
	}
	for i := range after {
		if compact(t, after[i]) != compact(t, before[i+1]) {
			t.Errorf("item %d changed: %s", i, after[i])
		}
	}
	// Converted already: left as it is.
	if err := s2.Convert(postID, postRelease(4294967296), Source{}, when); !errors.Is(err, ErrNotParked) {
		t.Errorf("second convert: %v; want ErrNotParked", err)
	}
	if len(s2.Posts()) != 0 {
		t.Errorf("posts left: %v", s2.Posts())
	}
}

// Convert refuses a layout of another size, a set and an unknown id, and writes nothing.
func TestConvertRefuses(t *testing.T) {
	dir := copyState(t)
	s, err := Open(dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := s.Convert(postID, postRelease(4294967295), Source{}, now); err == nil {
		t.Error("a layout one byte short was filed")
	}
	if err := s.Convert(setID, postRelease(7000), Source{}, now); !errors.Is(err, ErrNotParked) {
		t.Errorf("set: %v", err)
	}
	if err := s.Convert("0000000000000000000000000000000000000000", postRelease(1), Source{}, now); !errors.Is(err, ErrNotParked) {
		t.Errorf("unknown: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "usenet.json")); !os.IsNotExist(err) {
		t.Errorf("usenet.json written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "usenet", postID+".json")); !os.IsNotExist(err) {
		t.Errorf("layout written: %v", err)
	}
	if !s.Parked(postID) {
		t.Error("post unparked")
	}
}

// A conversion cut short after usenet.json was written, or a fresh easynews.json put back
// over a converted copy, leaves the post in both lists: it stays parked until Finish, which
// unparks it without a layout of its own.
func TestFinishUnparksAPostInBothLists(t *testing.T) {
	dir := copyState(t)
	freshLegacy, err := os.ReadFile(filepath.Join(dir, "easynews.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if done, err := s.Finish(postID); done || err != nil {
		t.Fatalf("Finish before any convert: %v %v", done, err)
	}
	if err := s.Convert(postID, postRelease(4294967296), Source{Indexer: "easynews"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	// The live easynews.json, which still lists the post, copied over the converted one.
	if err := os.WriteFile(filepath.Join(dir, "easynews.json"), freshLegacy, 0o600); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !s2.Parked(postID) {
		t.Fatal("a post in both lists is not parked: easynews.json must win")
	}
	if got := s2.Posts(); len(got) != 1 {
		t.Fatalf("posts %v", got)
	}
	done, err := s2.Finish(postID)
	if !done || err != nil {
		t.Fatalf("Finish: %v %v", done, err)
	}
	s3, err := Open(dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s3.Parked(postID) || !s3.Listed(postID) {
		t.Fatalf("after Finish: parked %v listed %v", s3.Parked(postID), s3.Listed(postID))
	}
	if r, ok := s3.Info(postID); !ok || r.Name != "Film.2024.1080p.WEB-DL.DDP5.1.H.264-GRP.mkv" || r.Size != 4294967296 {
		t.Errorf("Info %+v %v", r, ok)
	}
	want := []string{postID, setID, geekID}
	slices.Sort(want)
	if got := ids(s3.Refs()); !slices.Equal(got, want) {
		t.Errorf("refs %v", got)
	}
}

// Finish refuses an entry or a layout that does not match the post.
func TestFinishRefusesAMismatch(t *testing.T) {
	dir := copyState(t)
	fresh, _ := os.ReadFile(filepath.Join(dir, "easynews.json"))
	s, _ := Open(dir, nil, nil)
	if err := s.Convert(postID, postRelease(4294967296), Source{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "easynews.json"), fresh, 0o600)
	// A layout of another size.
	data, _ := json.Marshal(postRelease(10))
	os.WriteFile(filepath.Join(dir, "usenet", postID+".json"), data, 0o600)
	s2, _ := Open(dir, nil, nil)
	if done, err := s2.Finish(postID); done || err == nil {
		t.Errorf("Finish with a 10-byte layout: %v %v", done, err)
	}
	if !s2.Parked(postID) {
		t.Error("unparked")
	}
}
