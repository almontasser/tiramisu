package mediaserver

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeLibrary is a Jellyfin holding the items in listed. It records every report,
// refresh and delete as one line, in order.
type fakeLibrary struct {
	mu     sync.Mutex
	listed map[string]bool
	tmdb   map[string]string // TMDB ids of the identified shows
	calls  []string
}

func (f *fakeLibrary) has(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listed[id]
}

func (f *fakeLibrary) record(s string) {
	f.mu.Lock()
	f.calls = append(f.calls, s)
	f.mu.Unlock()
}

func (f *fakeLibrary) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeLibrary) serve(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != `MediaBrowser Token="tok"` {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		q := r.URL.Query()
		switch {
		case r.URL.Path == "/Library/VirtualFolders":
			w.Write([]byte(`[{"ItemId":"movieslib","Locations":["/media/library/movies"]},{"ItemId":"tvlib","Locations":["/media/library/tv/"]}]`))
		case r.URL.Path == "/Users":
			w.Write([]byte(`[{"Id":"u1"}]`))
		case r.URL.Path == "/Items":
			items := []map[string]any{}
			for _, id := range strings.Split(q.Get("ids"), ",") {
				if f.has(id) {
					f.mu.Lock()
					ids := map[string]string{}
					if v := f.tmdb[id]; v != "" {
						ids["Tmdb"] = v
					}
					f.mu.Unlock()
					items = append(items, map[string]any{"Id": id, "ProviderIds": ids})
				}
			}
			// Jellyfin 12.1 answers a limit=0 query by ids with the number asked for.
			json.NewEncoder(w).Encode(map[string]any{"Items": items, "TotalRecordCount": len(strings.Split(q.Get("ids"), ","))})
		case r.Method == http.MethodPost && r.URL.Path == "/Library/Media/Updated":
			var body struct{ Updates []struct{ Path string } }
			json.NewDecoder(r.Body).Decode(&body)
			for _, u := range body.Updates {
				f.record("report " + u.Path)
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/Refresh"):
			f.record("refresh " + strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/Items/"), "/Refresh") + " " + q.Get("metadataRefreshMode"))
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/Items/"):
			id := strings.TrimPrefix(r.URL.Path, "/Items/")
			f.mu.Lock()
			delete(f.listed, id)
			f.mu.Unlock()
			f.record("delete " + id)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func touch(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func waitCalls(t *testing.T, f *fakeLibrary, n int) []string {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; {
		if got := f.seen(); len(got) >= n {
			time.Sleep(50 * time.Millisecond) // anything beyond n is a failure too
			return f.seen()
		}
		if time.Now().After(deadline) {
			t.Fatalf("got %q, want %d calls", f.seen(), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Adding a stub must never make Jellyfin refresh a whole library. An episode of a
// show it lists is reported, which refreshes that season or show. A movie it does not
// list is walked in with mode None, which fetches nothing, and then refreshed alone.
func TestReporterNeverRefreshesALibraryForAnAdd(t *testing.T) {
	root := t.TempDir()
	episode := filepath.Join(root, "tv", "Show (2020)", "Season.01", "Show_S01E02_aaaaaaaa.mkv")
	movie := filepath.Join(root, "movies", "Film_2020_1080p_bbbbbbbb.mkv")
	touch(t, episode)
	touch(t, movie)
	season := itemID(seasonClass, "/media/library/tv/Show (2020)/Season.01")
	movieID := itemID(movieClass, "/media/library/movies/Film_2020_1080p_bbbbbbbb.mkv")

	f := &fakeLibrary{listed: map[string]bool{season: true}}
	srv := f.serve(t)
	oldPoll := carryPoll
	carryPoll = 5 * time.Millisecond
	defer func() { carryPoll = oldPoll }()

	r := NewReporter("jellyfin", srv.URL, "tok", root, log.New(io.Discard, "", 0))
	r.delay = 10 * time.Millisecond
	r.Changed(episode)
	r.Changed(movie)
	r.Changed(filepath.Join(root, "movies", "Gone_2020_1080p_cccccccc.mkv")) // removed: Track's
	r.Changed(filepath.Join(root, "tv", "Show (2020)", "Season.01"))         // a folder
	r.Changed("/elsewhere/x.mkv")

	want := []string{
		"report /media/library/tv/Show (2020)/Season.01/Show_S01E02_aaaaaaaa.mkv",
		"refresh movieslib None",
	}
	if got := waitCalls(t, f, 2); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}

	// The walk lists the movie; only then is it refreshed, and with everything.
	f.mu.Lock()
	f.listed[movieID] = true
	f.mu.Unlock()
	want = append(want, "refresh "+movieID+" Default")
	if got := waitCalls(t, f, 3); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}

	var none *Reporter
	none.Changed(movie) // must not panic
}

// A walk can answer 204 and list nothing, so a new title not yet listed has its
// library walked again until it is, and is then refreshed once.
func TestReporterWalksAgainUntilANewTitleIsListed(t *testing.T) {
	root := t.TempDir()
	movie := filepath.Join(root, "movies", "Film_2020_1080p_bbbbbbbb.mkv")
	touch(t, movie)
	movieID := itemID(movieClass, "/media/library/movies/Film_2020_1080p_bbbbbbbb.mkv")

	f := &fakeLibrary{listed: map[string]bool{}}
	oldPoll, oldRewalk := carryPoll, carryRewalk
	carryPoll, carryRewalk = 5*time.Millisecond, 20*time.Millisecond
	defer func() { carryPoll, carryRewalk = oldPoll, oldRewalk }()

	r := NewReporter("jellyfin", f.serve(t).URL, "tok", root, log.New(io.Discard, "", 0))
	r.delay = 10 * time.Millisecond
	r.Changed(movie)

	waitCalls(t, f, 3) // the first walk and at least two more
	f.mu.Lock()
	f.listed[movieID] = true
	f.mu.Unlock()
	for deadline := time.Now().Add(5 * time.Second); ; {
		got := f.seen()
		if last := got[len(got)-1]; last == "refresh "+movieID+" Default" {
			for _, c := range got[:len(got)-1] {
				if c != "refresh movieslib None" {
					t.Fatalf("unexpected call %q in %q", c, got)
				}
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never refreshed the title: %q", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// An episode refreshed before its show has a TMDB id never gets a title, so its report
// waits for the id, and goes out without one only after holdLimit.
func TestReporterHoldsEpisodesOfAnUnidentifiedShow(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "tv", "Show (2020)", "Season.01")
	e1, e2 := filepath.Join(dir, "Show_S01E01_aaaaaaaa.mkv"), filepath.Join(dir, "Show_S01E02_aaaaaaaa.mkv")
	touch(t, e1)
	touch(t, e2)
	show := itemID(seriesClass, "/media/library/tv/Show (2020)")
	want := []string{
		"report /media/library/tv/Show (2020)/Season.01/Show_S01E01_aaaaaaaa.mkv",
		"report /media/library/tv/Show (2020)/Season.01/Show_S01E02_aaaaaaaa.mkv",
	}
	// The two can go out in separate reports, in either order.
	sorted := func(calls []string) []string { sort.Strings(calls); return calls }
	oldPoll, oldLimit := carryPoll, holdLimit
	carryPoll = 5 * time.Millisecond
	defer func() { carryPoll, holdLimit = oldPoll, oldLimit }()
	start := func() *fakeLibrary {
		f := &fakeLibrary{listed: map[string]bool{show: true}, tmdb: map[string]string{}}
		r := NewReporter("jellyfin", f.serve(t).URL, "tok", root, log.New(io.Discard, "", 0))
		r.delay = 10 * time.Millisecond
		r.Changed(e1)
		time.Sleep(40 * time.Millisecond)
		r.Changed(e2) // joins the stub already held
		return f
	}

	f := start()
	time.Sleep(100 * time.Millisecond)
	if got := f.seen(); len(got) != 0 {
		t.Fatalf("reported before the show was identified: %q", got)
	}
	f.mu.Lock()
	f.tmdb[show] = "4629"
	f.mu.Unlock()
	if got := sorted(waitCalls(t, f, 2)); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}

	holdLimit = 200 * time.Millisecond
	if got := sorted(waitCalls(t, start(), 2)); !reflect.DeepEqual(got, want) {
		t.Fatalf("after holdLimit: got %q, want %q", got, want)
	}
}

// A show removed whole leaves Jellyfin report by report, with nothing refreshed. Each
// stub drops its episode once its watch state is read, and each emptied folder, whose
// report comes after its stubs', drops its season or show. The show here shares its TMDB
// id with another folder, so counting its episodes would never reach zero.
func TestForgetDropsEachItemOnItsOwnReport(t *testing.T) {
	root := t.TempDir()
	on := "/media/library/tv/Show (2020)"
	e1 := itemID(episodeClass, on+"/Season.01/Show_S01E01_aaaaaaaa.mkv")
	e2 := itemID(episodeClass, on+"/Season.01/Show_S01E02_aaaaaaaa.mkv")
	season := itemID(seasonClass, on+"/Season.01")
	show := itemID(seriesClass, on)

	f := &fakeLibrary{listed: map[string]bool{e1: true, e2: true, season: true, show: true}}
	r := NewReporter("jellyfin", f.serve(t).URL, "tok", root, log.New(io.Discard, "", 0))

	// All of it is gone from disk, and Tiramisu reports it in this order.
	dir := filepath.Join(root, "tv", "Show (2020)")
	r.Track(filepath.Join(dir, "Season.01", "Show_S01E01_aaaaaaaa.mkv"))
	r.Track(filepath.Join(dir, "Season.01", "Show_S01E02_aaaaaaaa.mkv"))
	r.Track(filepath.Join(dir, "Season.01"))
	r.Track(dir)
	want := []string{"delete " + e1, "delete " + e2, "delete " + season, "delete " + show}
	if got := waitCalls(t, f, 4); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}

	// A stub whose season stays drops its episode alone, and a folder still on disk
	// is never dropped: Jellyfin would try to delete it through the mount.
	kept := filepath.Join(root, "tv", "Kept (2020)", "Season.01")
	if err := os.MkdirAll(kept, 0o755); err != nil {
		t.Fatal(err)
	}
	keptEpisode := itemID(episodeClass, "/media/library/tv/Kept (2020)/Season.01/Kept_S01E01_aaaaaaaa.mkv")
	f.mu.Lock()
	f.listed[keptEpisode] = true
	f.listed[itemID(seasonClass, "/media/library/tv/Kept (2020)/Season.01")] = true
	f.mu.Unlock()
	r.Track(filepath.Join(kept, "Kept_S01E01_aaaaaaaa.mkv"))
	r.Track(kept)
	want = append(want, "delete "+keptEpisode)
	if got := waitCalls(t, f, 5); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}

	// A stub another release replaced keeps its item: the refresh that lists the new
	// stub drops it, so the episode is never missing in between.
	touch(t, filepath.Join(kept, "Kept_S01E02_bbbbbbbb.mkv"))
	old := itemID(episodeClass, "/media/library/tv/Kept (2020)/Season.01/Kept_S01E02_aaaaaaaa.mkv")
	marker := itemID(episodeClass, "/media/library/tv/Kept (2020)/Season.01/Kept_S01E03_aaaaaaaa.mkv")
	f.mu.Lock()
	f.listed[old] = true
	f.listed[marker] = true
	f.mu.Unlock()
	r.Track(filepath.Join(kept, "Kept_S01E02_aaaaaaaa.mkv"))
	// Removed with nothing replacing it; the queue is in order, so once this one is
	// dropped the replaced stub has been examined.
	r.Track(filepath.Join(kept, "Kept_S01E03_aaaaaaaa.mkv"))
	want = append(want, "delete "+marker)
	if got := waitCalls(t, f, 6); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q: dropped the item of a replaced stub", got, want)
	}
}

// The YouTube libraries reuse the names tv and movies; Tiramisu's paths must land
// under Tiramisu's own locations, which hold more of its trees.
func TestServerPathsSkipsSameNamedLibraries(t *testing.T) {
	locations := []string{"/media/youtube/movies", "/media/tiramisu/library/anime", "/media/youtube/tv",
		"/media/tiramisu/library/movies", "/media/youtube/mahmoud", "/media/tiramisu/library/tv"}
	got := serverPaths(locations, "/src", "/src/tv/Loudermilk (2017)")
	if len(got) != 1 || got[0] != "/media/tiramisu/library/tv/Loudermilk (2017)" {
		t.Fatalf("got %v", got)
	}
	if got := itemID(seriesClass, got[0]); got != "6b01ce53c5772f1cd23dcf659e754f9c" {
		t.Fatalf("series id %s", got)
	}
	// jellyfinIDs must weigh every library's locations together, not one library at a time.
	libs := []jfLibrary{{"arabic-movies", locations[:1]}, {"anime", locations[1:2]}, {"arabic-series", locations[2:3]},
		{"movies", locations[3:4]}, {"workouts", locations[4:5]}, {"tv", locations[5:6]}}
	ids, lib := jellyfinIDs(libs, "/src", "/src/tv/Loudermilk (2017)/Season.01/Loudermilk_S01E01_bf7e5d1b.mkv")
	if lib != "tv" || len(ids) != 3 || ids[2] != "6b01ce53c5772f1cd23dcf659e754f9c" {
		t.Fatalf("got %v in %s", ids, lib)
	}
	if _, lib := jellyfinIDs(libs, "/src", "/src/movies/Godzilla_Minus_One_2023_1080p_5.1_3d1c08c6.mkv"); lib != "movies" {
		t.Fatalf("movie went to %s", lib)
	}
}
