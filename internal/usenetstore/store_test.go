package usenetstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"

	"tiramisu/internal/prowlarr"
	"tiramisu/internal/usenet"
)

// The fork's ids of the fixture's three items, from shasum and from the fork's own loader
// (internal/easynews Start + Filed on nzbgeek-indexer 2e21489):
//
//	sha1("easynews:fedcba9876543210fedcba9876543210fedcba98")  an Easynews post
//	sha1("easynews-set:0123456789abcdef0123456789abcdef01234567")  a RAR set
//	sha1("easynews-set:nzbgeek-g1")  an NZBGeek release
const (
	postID  = "a86ef66f4037b2aac8c42ac55adf5ed5e4456931"
	setID   = "b268c04ec5f0b4ddefde33e5e5bfca88e2a45e74"
	geekID  = "ba1fd49d4ed434c7f3b759caf3224783ec22cbce"
	otherID = "b1e354cb6423ea75791ba0e995a5c7846f0cd180" // sha1("usenet:abc-123")
)

// copyState copies the fixture, an anonymised STATE in the fork's format (easynews.json and
// usenet/<id>.json), to a temp dir.
func copyState(t *testing.T) string {
	t.Helper()
	dst := t.TempDir()
	src := "testdata/fork-state"
	err := filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if info.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o700)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), data, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

func ids(refs []Ref) []string {
	var out []string
	for _, r := range refs {
		out = append(out, r.ID)
	}
	sort.Strings(out)
	return out
}

// A store built from the fork's state lists exactly the ids the fork listed.
func TestForkStateListsTheSameIDs(t *testing.T) {
	dir := copyState(t)
	s, err := Open(dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{postID, setID, geekID}
	sort.Strings(want)
	if got := ids(s.Refs()); !slices.Equal(got, want) {
		t.Fatalf("listed %v; want the fork's %v", got, want)
	}
	for _, id := range want {
		if !s.Listed(id) || !s.Known(id) {
			t.Errorf("%s not listed", id)
		}
	}
	// The NZBGeek release keeps the indexer's name, the file's extension and size.
	if r, ok := s.Info(geekID); !ok || r.Name != "Film.2023.1080p.WEB-DL.DDP5.1.H.264-GRP.mkv" || r.Size != 7000 {
		t.Errorf("Info(geek) = %+v %v", r, ok)
	}
	// The sets' layouts load unchanged.
	for _, id := range []string{setID, geekID} {
		r, err := s.release(id)
		if err != nil || r.Size != 7000 || len(r.Extents) == 0 {
			t.Errorf("layout of %s: %+v %v", id, r, err)
		}
	}
	// A Prowlarr NZBGeek result for that release gets the same id.
	if id, _ := prowlarr.UsenetID("https://nzbgeek.info/geekseek.php?guid=g1", "NZBgeek"); id != geekID {
		t.Errorf("Prowlarr's id for the filed NZBGeek release: %s; want %s", id, geekID)
	}
}

// An Easynews post stays listed but its reads fail with EIO; a set without servers fails
// cleanly too. Nothing panics.
func TestPostsAreListedButNotServed(t *testing.T) {
	s, err := Open(copyState(t), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Parked(postID) || s.Parked(setID) {
		t.Fatalf("parked: post %v, set %v", s.Parked(postID), s.Parked(setID))
	}
	read := s.Serve(postID)
	if read == nil {
		t.Fatal("a post has no reader: the bridge would hand it to the engine")
	}
	if err := read(context.Background(), 0, 10, io.Discard); !errors.Is(err, syscall.EIO) {
		t.Errorf("post read: %v; want EIO", err)
	}
	if err := s.Serve(setID)(context.Background(), 0, 10, io.Discard); !errors.Is(err, syscall.EIO) {
		t.Errorf("set read without servers: %v; want EIO", err)
	}
	if s.Serve("0000000000000000000000000000000000000000") != nil {
		t.Errorf("a torrent got a Usenet reader")
	}
}

// Dropping a fork item rewrites easynews.json without it and keeps every other item's
// fields, which the converter needs.
func TestDropKeepsTheOtherItemsWhole(t *testing.T) {
	dir := copyState(t)
	s, err := Open(dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Drop(geekID); err != nil {
		t.Fatal(err)
	}
	if s.Listed(geekID) {
		t.Fatal("still listed")
	}
	if _, err := os.Stat(filepath.Join(dir, "usenet", geekID+".json")); !os.IsNotExist(err) {
		t.Errorf("layout left behind: %v", err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "easynews.json"))
	for _, want := range []string{`"down_url": "https://members.example.invalid/dl"`, `"farm": "auto"`, `"sig": "sig-anon-2"`, `"port": "443"`} {
		if !bytes.Contains(data, []byte(want)) {
			t.Errorf("easynews.json lost %s", want)
		}
	}
	again, err := Open(dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(again.Refs()); len(got) != 2 || slices.Contains(got, geekID) {
		t.Errorf("after a restart: %v", got)
	}
}

func TestOpenRefusesAnUnreadableList(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "easynews.json"), []byte("{broken"), 0o600)
	if _, err := Open(dir, nil, nil); err == nil {
		t.Fatal("a broken easynews.json opened as an empty store")
	}
	dir = t.TempDir()
	os.WriteFile(filepath.Join(dir, "usenet.json"), []byte("[{"), 0o600)
	if _, err := Open(dir, nil, nil); err == nil {
		t.Fatal("a broken usenet.json opened as an empty store")
	}
	if s, err := Open(t.TempDir(), nil, nil); err != nil || len(s.Refs()) != 0 {
		t.Fatalf("a fresh state: %v %v", s, err)
	}
}

// testStore is a store whose NZB fetches are counted and whose layout runs without servers.
func testStore(t *testing.T, dir string, layoutErr error) (*Store, *int) {
	t.Helper()
	fetches := 0
	s, err := Open(dir, nil, func(_ context.Context, url string) ([]byte, error) {
		fetches++
		if url != "http://prowlarr/1/download?apikey=k" {
			return nil, fmt.Errorf("wrong link")
		}
		return []byte(`<nzb><file subject="&quot;a.mkv&quot; yEnc"><segments><segment number="1">a@x</segment></segments></file></nzb>`), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s.layoutNeedsServers = false
	s.layout = func(_ context.Context, files []usenet.NZBFile, name string) (*usenet.Release, error) {
		if layoutErr != nil {
			return nil, layoutErr
		}
		if len(files) != 1 || files[0].IDs[0] != "a@x" {
			return nil, fmt.Errorf("files %+v", files)
		}
		return &usenet.Release{Name: "a.mkv", Size: 5000, Volumes: []usenet.Volume{{Name: "a.mkv", Size: 5000, PartSize: 5000, IDs: []string{"a@x"}}},
			Extents: []usenet.Extent{{Volume: 0, Offset: 0, Length: 5000}}}, nil
	}
	return s, &fetches
}

var otherRelease = prowlarr.UsenetRelease{ID: otherID, GUID: "abc-123", Title: "Film.2026.1080p.WEB-DL/x", Size: 5000,
	IndexerID: 1, Indexer: "Other", DownloadURL: "http://prowlarr/1/download?apikey=k"}

// The NZB is fetched when the release is filed, once; a failed check files nothing.
func TestFileFetchesTheNZBOnceAndChecksFirst(t *testing.T) {
	dir := copyState(t)
	s, fetches := testStore(t, dir, fmt.Errorf("usenet: article <a@x> is on no server"))
	if err := s.File(context.Background(), otherID); err == nil {
		t.Fatal("filed a release never seen in a search")
	}
	s.SeenUsenet(otherRelease)
	if !s.Known(otherID) || s.Listed(otherID) {
		t.Fatal("a search result must be known, not listed")
	}
	if err := s.File(context.Background(), otherID); err == nil || s.Listed(otherID) {
		t.Fatalf("a failed check filed it: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "usenet", otherID+".json")); !os.IsNotExist(err) {
		t.Fatalf("a layout was written for a refused release")
	}

	s, fetches = testStore(t, dir, nil)
	s.SeenUsenet(otherRelease)
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.File(context.Background(), otherID); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if *fetches != 1 {
		t.Errorf("%d NZB fetches for one release", *fetches)
	}
	if r, ok := s.Info(otherID); !ok || r.Name != "Film.2026.1080p.WEB-DL-x.mkv" || r.Size != 5000 {
		t.Errorf("Info = %+v %v", r, ok)
	}
	var layout usenet.Release
	data, _ := os.ReadFile(filepath.Join(dir, "usenet", otherID+".json"))
	if json.Unmarshal(data, &layout) != nil || layout.GUID != "abc-123" {
		t.Errorf("layout without its guid: %s", data)
	}
	index, _ := os.ReadFile(filepath.Join(dir, "usenet.json"))
	if bytes.Contains(index, []byte("apikey")) {
		t.Errorf("the download link was stored: %s", index)
	}
	// A restart lists it beside the fork's items.
	again, err := Open(dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{postID, setID, geekID, otherID}
	sort.Strings(want)
	if got := ids(again.Refs()); !slices.Equal(got, want) {
		t.Errorf("after a restart %v; want %v", got, want)
	}
}

type healthRecorder struct{ ids []string }

func (h *healthRecorder) RecordUsenetFailure(id string) { h.ids = append(h.ids, id) }

// A read that hits a missing article calls the health hook; a timeout or a seek does not.
func TestReadOfAMissingArticleCallsTheHealthHook(t *testing.T) {
	s, err := Open(copyState(t), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := &healthRecorder{}
	s.SetHealth(h)
	for _, tc := range []struct {
		err   error
		count bool
	}{
		{fmt.Errorf("article <x>: %w", usenet.ErrNoArticle), true},
		{fmt.Errorf("usenet a: i/o timeout"), false},
		{context.Canceled, false},
	} {
		s.read = func(context.Context, *usenet.Release, int64, int64, io.Writer) error { return tc.err }
		h.ids = nil
		s.Serve(setID)(context.Background(), 0, 10, io.Discard)
		if got := len(h.ids) == 1 && h.ids[0] == setID; got != tc.count {
			t.Errorf("%v: hook calls %v; want counted %v", tc.err, h.ids, tc.count)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.read = func(context.Context, *usenet.Release, int64, int64, io.Writer) error {
		return fmt.Errorf("article <x>: %w", usenet.ErrNoArticle)
	}
	h.ids = nil
	s.Serve(setID)(ctx, 0, 10, io.Discard)
	if len(h.ids) != 0 {
		t.Errorf("a cancelled read (a seek) counted: %v", h.ids)
	}
	if !strings.Contains(ErrNotServed.Error(), "converted") {
		t.Errorf("ErrNotServed text: %v", ErrNotServed)
	}
}

// A served read reports to the stats under the release's name; a failed one is recorded.
// A parked post's read is not: it is no NNTP read.
func TestServeReportsToStats(t *testing.T) {
	s, err := Open(copyState(t), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	st := usenet.NewStats(nil)
	s.SetStats(st)
	ref, _ := s.Info(setID)
	s.read = func(_ context.Context, _ *usenet.Release, _, _ int64, w io.Writer) error {
		_, err := w.Write([]byte("data"))
		return err
	}
	var buf bytes.Buffer
	if err := s.Serve(setID)(context.Background(), 0, 4, &buf); err != nil || buf.String() != "data" {
		t.Fatalf("read: %v %q", err, buf.String())
	}
	snap := st.Snapshot()
	if len(snap.Reads) != 1 || snap.Reads[0].ID != setID || snap.Reads[0].Name != ref.Name || ref.Name == "" {
		t.Fatalf("reads %+v; want %s named %q", snap.Reads, setID, ref.Name)
	}
	s.read = func(context.Context, *usenet.Release, int64, int64, io.Writer) error {
		return fmt.Errorf("article <x>: %w", usenet.ErrNoArticle)
	}
	s.Serve(setID)(context.Background(), 0, 4, io.Discard)
	s.Serve(postID)(context.Background(), 0, 4, io.Discard)
	f := st.Snapshot().Failures
	if len(f) != 1 || f[0].Name != ref.Name || f[0].Reason != "article missing" {
		t.Fatalf("failures %+v; want one, article missing", f)
	}
}

// Counts agrees with Refs and Parked.
func TestCounts(t *testing.T) {
	s, err := Open(copyState(t), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	refs, parked := s.Refs(), 0
	for _, r := range refs {
		if s.Parked(r.ID) {
			parked++
		}
	}
	if f, p := s.Counts(); f != len(refs)-parked || p != parked || p == 0 || f == 0 {
		t.Errorf("Counts %d, %d; want %d, %d", f, p, len(refs)-parked, parked)
	}
	var nilStore *Store
	if f, p := nilStore.Counts(); f != 0 || p != 0 {
		t.Errorf("nil store: %d, %d", f, p)
	}
}
