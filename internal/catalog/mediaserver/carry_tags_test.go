package mediaserver

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeTaggedJellyfin is a server with an unrestricted administrator, a restricted one and the
// private account. The old item carries tags; the new one appears when appeared is set, with no
// tags, and every POST /Items/{id} is recorded.
type fakeTaggedJellyfin struct {
	srv      *httptest.Server
	appeared atomic.Bool
	mu       sync.Mutex
	updates  []map[string]any
}

func newFakeTaggedJellyfin(t *testing.T, oldID, newID string, oldTags []string) *fakeTaggedJellyfin {
	t.Helper()
	f := &fakeTaggedJellyfin{}
	tags, _ := json.Marshal(oldTags)
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Library/VirtualFolders":
			w.Write([]byte(`[{"Locations":["/media/library/movies","/media/library/tv"]}]`))
		case r.URL.Path == "/Users":
			w.Write([]byte(`[{"Id":"family","Policy":{"BlockedTags":["jf-private"]}},
				{"Id":"limited","Policy":{"IsAdministrator":true,"BlockedTags":["jf-private"]}},
				{"Id":"private","Policy":{"AllowedTags":["jf-private"]}},
				{"Id":"root","Policy":{"IsAdministrator":true}}]`))
		case r.URL.Path == "/Items" && r.URL.Query().Get("ids") == oldID:
			if r.URL.Query().Get("userId") == "private" {
				w.Write([]byte(`{"Items":[{"UserData":{"Played":true,"PlayCount":1}}]}`))
				return
			}
			w.Write([]byte(`{"Items":[]}`)) // hidden from the others
		case r.URL.Path == "/Items" && r.URL.Query().Get("ids") == newID && f.appeared.Load():
			w.Write([]byte(`{"Items":[{"UserData":{}}]}`))
		case r.URL.Path == "/Items":
			w.Write([]byte(`{"Items":[]}`))
		case r.URL.Path == "/Items/"+oldID && r.Method == http.MethodGet:
			if r.URL.Query().Get("userId") != "root" {
				t.Errorf("the old item's tags read as %q", r.URL.Query().Get("userId"))
			}
			fmt.Fprintf(w, `{"Id":%q,"Name":"Film","Tags":%s}`, oldID, tags)
		case r.URL.Path == "/Items/"+newID && r.Method == http.MethodGet && f.appeared.Load():
			fmt.Fprintf(w, `{"Id":%q,"Name":"Film","ProviderIds":{"Imdb":"tt1"},"Tags":["jf-remove"]}`, newID)
		case r.URL.Path == "/Items/"+newID && r.Method == http.MethodPost:
			var dto map[string]any
			json.NewDecoder(r.Body).Decode(&dto)
			f.mu.Lock()
			f.updates = append(f.updates, dto)
			f.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case strings.HasPrefix(r.URL.Path, "/UserItems/") && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeTaggedJellyfin) waitUpdate(t *testing.T) map[string]any {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		f.mu.Lock()
		n := len(f.updates)
		f.mu.Unlock()
		if n > 0 {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.updates[0]
		}
	}
	t.Fatal("the replacement was never tagged")
	return nil
}

func movieFixture(t *testing.T) (root, oldPath, newPath, oldID, newID string) {
	root = t.TempDir()
	os.MkdirAll(filepath.Join(root, "movies"), 0o755)
	oldPath = filepath.Join(root, "movies", "Film_2020_1080p_aaaaaaaa.mkv")
	newPath = filepath.Join(root, "movies", "Film_2020_1080p_bbbbbbbb.mkv")
	oldID = itemID(movieClass, "/media/library/movies/Film_2020_1080p_aaaaaaaa.mkv")
	newID = itemID(movieClass, "/media/library/movies/Film_2020_1080p_bbbbbbbb.mkv")
	return
}

func quickCarry(t *testing.T) {
	old := carryPoll
	carryPoll = 5 * time.Millisecond
	t.Cleanup(func() { carryPoll = old })
}

// A private film replaced keeps its tags: the new item gets jf-private and jf-remove merged into
// the tags it has, through the item update, the rest of its DTO sent back as it was; and the
// private account's watch state, hidden from every other user, is carried too.
func TestCarryTagsOntoTheReplacement(t *testing.T) {
	quickCarry(t)
	root, oldPath, newPath, oldID, newID := movieFixture(t)
	f := newFakeTaggedJellyfin(t, oldID, newID, []string{"jf-private", "jf-remove"})
	f.appeared.Store(true)
	os.WriteFile(newPath, []byte("{}"), 0o644) // the new film is filed first, then the old one goes
	r := NewReporter("jellyfin", f.srv.URL, "tok", root, log.New(io.Discard, "", 0))
	r.UsePendingStore(filepath.Join(t.TempDir(), "carry-pending.json"))
	r.Track(oldPath)
	dto := f.waitUpdate(t)
	if got := fmt.Sprint(dto["Tags"]); got != "[jf-remove jf-private]" {
		t.Errorf("tags %s, want jf-remove and jf-private", got)
	}
	if dto["Name"] != "Film" || dto["ProviderIds"] == nil {
		t.Errorf("the rest of the DTO was not sent back: %v", dto)
	}
}

// Removed now, replaced after a restart: the tags wait in the pending store with the watch state.
func TestCarryTagsAcrossARestart(t *testing.T) {
	quickCarry(t)
	root, oldPath, newPath, oldID, newID := movieFixture(t)
	f := newFakeTaggedJellyfin(t, oldID, newID, []string{"jf-private", "jf-remove"})
	store := filepath.Join(t.TempDir(), "carry-pending.json")
	before := NewReporter("jellyfin", f.srv.URL, "tok", root, log.New(io.Discard, "", 0))
	before.UsePendingStore(store)
	before.Track(oldPath)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if data, _ := os.ReadFile(store); strings.Contains(string(data), "jf-private") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the tags were never held")
		}
	}
	after := NewReporter("jellyfin", f.srv.URL, "tok", root, log.New(io.Discard, "", 0))
	after.UsePendingStore(store)
	f.appeared.Store(true)
	os.WriteFile(newPath, []byte("{}"), 0o644)
	after.Track(newPath)
	if got := fmt.Sprint(f.waitUpdate(t)["Tags"]); got != "[jf-remove jf-private]" {
		t.Errorf("tags %s", got)
	}
}

// An item with no tags makes no update call.
func TestCarryWithoutTagsUpdatesNothing(t *testing.T) {
	quickCarry(t)
	root, oldPath, newPath, oldID, newID := movieFixture(t)
	f := newFakeTaggedJellyfin(t, oldID, newID, nil)
	f.appeared.Store(true)
	os.WriteFile(newPath, []byte("{}"), 0o644)
	r := NewReporter("jellyfin", f.srv.URL, "tok", root, log.New(io.Discard, "", 0))
	r.UsePendingStore(filepath.Join(t.TempDir(), "carry-pending.json"))
	r.Track(oldPath)
	time.Sleep(300 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.updates) != 0 {
		t.Errorf("updated an item with no tags to carry: %v", f.updates)
	}
}

// Episodes carry their tags the same way.
func TestCarryTagsOntoAnEpisode(t *testing.T) {
	quickCarry(t)
	root := t.TempDir()
	season := filepath.Join(root, "tv", "Show (2020)", "Season.01")
	os.MkdirAll(season, 0o755)
	oldPath := filepath.Join(season, "Show_S01E01_aaaaaaaa.mkv")
	newPath := filepath.Join(season, "Show_S01E01_bbbbbbbb.mkv")
	oldID := itemID(episodeClass, "/media/library/tv/Show (2020)/Season.01/Show_S01E01_aaaaaaaa.mkv")
	newID := itemID(episodeClass, "/media/library/tv/Show (2020)/Season.01/Show_S01E01_bbbbbbbb.mkv")
	f := newFakeTaggedJellyfin(t, oldID, newID, []string{"jf-private"})
	f.appeared.Store(true)
	os.WriteFile(newPath, []byte("{}"), 0o644)
	r := NewReporter("jellyfin", f.srv.URL, "tok", root, log.New(io.Discard, "", 0))
	r.UsePendingStore(filepath.Join(t.TempDir(), "carry-pending.json"))
	r.Track(oldPath)
	if got := fmt.Sprint(f.waitUpdate(t)["Tags"]); got != "[jf-remove jf-private]" {
		t.Errorf("tags %s", got)
	}
}
