// Package usenetstore keeps the Usenet releases the library files: their ids, names, sizes
// and layouts (STATE/usenet/<id>.json), read over NNTP by internal/usenet.
//
// It reads two lists. STATE/usenet.json holds the releases this build files from Prowlarr's
// results. STATE/easynews.json is the list the Easynews fork wrote: its RAR sets and NZBGeek
// releases (kind "set") are read over NNTP from their layouts, unchanged; its plain Easynews
// posts were read over HTTPS, which this build does not do. They stay listed, so no sync or
// orphan cleanup drops their stubs before they are converted, and their reads fail with EIO.
package usenetstore

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"tiramisu/internal/prowlarr"
	"tiramisu/internal/usenet"
)

// HealthRecorder learns the Usenet releases whose reads hit a missing article (every server
// answered 430 or 423). The health job (P13b) implements it.
type HealthRecorder interface {
	RecordUsenetFailure(id string)
}

type noHealth struct{}

func (noHealth) RecordUsenetFailure(string) {}

// ErrNotServed is a read of an Easynews post: this build does not read Easynews over HTTPS.
var ErrNotServed = fmt.Errorf("usenet: an Easynews post is not served until it is converted to NNTP: %w", syscall.EIO)

// legacyItem is an item of the fork's STATE/easynews.json, the fields this build reads. The
// file is rewritten from each item's raw JSON, so the fields it does not read (down_url, farm,
// port, the volumes and their sig) survive for the converter.
type legacyItem struct {
	Kind     string `json:"kind,omitempty"`
	Hash     string `json:"hash"`
	Filename string `json:"filename"`
	Ext      string `json:"ext"`
	Size     int64  `json:"size"`
	NZB      string `json:"nzb,omitempty"`
}

// id is the fork's release id, byte for byte: sha1("easynews-set:" + hash) for a set (an
// NZBGeek release is a set with hash "nzbgeek-<guid>"), sha1("easynews:" + hash) for a post.
func (it legacyItem) id() string {
	ns := "easynews:"
	if it.Kind == "set" {
		ns = "easynews-set:"
	}
	sum := sha1.Sum([]byte(ns + it.Hash))
	return hex.EncodeToString(sum[:])
}

type legacyRecord struct {
	item legacyItem
	raw  json.RawMessage
}

// Entry is a release this build filed, as STATE/usenet.json lists it.
type Entry struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"` // the indexer's release name; the file's own may be obfuscated
	Ext       string    `json:"ext"`  // the file's, with the dot
	Size      int64     `json:"size"`
	GUID      string    `json:"guid"`
	Indexer   string    `json:"indexer,omitempty"`
	IndexerID int       `json:"indexer_id,omitempty"`
	Filed     time.Time `json:"filed"`
}

// Ref is a listed release.
type Ref struct {
	ID    string
	Name  string // file name
	Size  int64
	Filed time.Time // when it was filed; zero for a converted Easynews post
}

// cacheBytes is how much decoded article data the releases share in RAM.
const cacheBytes = 256 << 20

// maxSeen bounds the search results remembered for an add.
const maxSeen = 20000

// Store is the Usenet releases of the library. Every method works on a nil *Store, which is
// Usenet never set up: nothing listed, nothing served.
type Store struct {
	ss       usenet.Servers
	cache    *usenet.Cache
	fetchNZB func(ctx context.Context, url string) ([]byte, error)
	health   HealthRecorder
	stats    *usenet.Stats // the dashboard's counters; nil: none
	// layout and read are usenet's in production; tests replace them to run without servers.
	layout func(ctx context.Context, files []usenet.NZBFile, name string) (*usenet.Release, error)
	read   func(ctx context.Context, r *usenet.Release, off, length int64, w io.Writer) error
	check  func(ctx context.Context, ids []string) error

	layoutNeedsServers bool

	dir, indexPath, legacyPath string

	mu        sync.Mutex
	legacy    map[string]legacyRecord
	legacyIDs []string // file order, kept on rewrite
	filed     map[string]Entry
	seen      map[string]prowlarr.UsenetRelease
	seenOrder []string
	rels      map[string]*usenet.Release
	filing    map[string]chan struct{}
}

// Open loads the filed releases of stateDir. An unreadable list or layout directory is an
// error, never an empty store: the syncs drop every stub whose release no backend lists.
// A missing layout fails that release's reads and never delists it. fetchNZB downloads an
// NZB by its Prowlarr link (prowlarr.FetchNZB).
func Open(stateDir string, ss usenet.Servers, fetchNZB func(ctx context.Context, url string) ([]byte, error)) (*Store, error) {
	s := &Store{ss: ss, cache: usenet.NewCache(cacheBytes), fetchNZB: fetchNZB, health: noHealth{},
		dir: filepath.Join(stateDir, "usenet"), indexPath: filepath.Join(stateDir, "usenet.json"),
		legacyPath: filepath.Join(stateDir, "easynews.json"),
		legacy:     map[string]legacyRecord{}, filed: map[string]Entry{}, seen: map[string]prowlarr.UsenetRelease{},
		rels: map[string]*usenet.Release{}, filing: map[string]chan struct{}{}}
	s.layoutNeedsServers = true
	s.layout = func(ctx context.Context, files []usenet.NZBFile, name string) (*usenet.Release, error) {
		if len(s.ss) == 0 {
			return nil, fmt.Errorf("usenet: no NNTP server is set (USENET_SERVER_1)")
		}
		rel, err := usenet.FromNZB(ctx, s.ss, files, name)
		if err != nil {
			return nil, err
		}
		if err := rel.Check(ctx, s.ss, nzbChecksPerVolume, nzbCheckPercent); err != nil {
			return nil, err
		}
		return rel, nil
	}
	s.check = func(ctx context.Context, ids []string) error {
		if len(s.ss) == 0 {
			return fmt.Errorf("usenet: no NNTP server is set (USENET_SERVER_1)")
		}
		return usenet.CheckArticles(ctx, s.ss, ids)
	}
	s.read = func(ctx context.Context, r *usenet.Release, off, length int64, w io.Writer) error {
		if len(s.ss) == 0 {
			return fmt.Errorf("usenet: no NNTP server is set (USENET_SERVER_1): %w", syscall.EIO)
		}
		return r.Copy(ctx, s.ss, s.cache, off, length, w)
	}
	if _, err := os.ReadDir(s.dir); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("usenet: layouts: %w", err)
	}
	if data, err := os.ReadFile(s.legacyPath); err != nil && !os.IsNotExist(err) {
		return nil, err
	} else if len(bytes.TrimSpace(data)) > 0 {
		var raws []json.RawMessage
		if err := json.Unmarshal(data, &raws); err != nil {
			return nil, fmt.Errorf("%s: %w", s.legacyPath, err)
		}
		for _, raw := range raws {
			var it legacyItem
			if err := json.Unmarshal(raw, &it); err != nil {
				return nil, fmt.Errorf("%s: %w", s.legacyPath, err)
			}
			id := it.id()
			if _, dup := s.legacy[id]; !dup {
				s.legacyIDs = append(s.legacyIDs, id)
			}
			s.legacy[id] = legacyRecord{item: it, raw: raw}
		}
	}
	if data, err := os.ReadFile(s.indexPath); err != nil && !os.IsNotExist(err) {
		return nil, err
	} else if len(bytes.TrimSpace(data)) > 0 {
		var entries []Entry
		if err := json.Unmarshal(data, &entries); err != nil {
			return nil, fmt.Errorf("%s: %w", s.indexPath, err)
		}
		for _, e := range entries {
			s.filed[e.ID] = e
		}
	}
	return s, nil
}

// SetHealth installs the health job's recorder; nil restores the no-op.
func (s *Store) SetHealth(h HealthRecorder) {
	if s == nil {
		return
	}
	if h == nil {
		h = noHealth{}
	}
	s.mu.Lock()
	s.health = h
	s.mu.Unlock()
}

// SetStats has the reads report to st (the dashboard's Usenet panel); nil: none.
func (s *Store) SetStats(st *usenet.Stats) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.stats = st
	s.mu.Unlock()
}

// Counts returns the releases served over NNTP and the Easynews posts parked, as Refs and
// Parked would count them, under one lock.
func (s *Store) Counts() (filed, parked int) {
	if s == nil {
		return 0, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.legacy {
		if rec.item.Kind != "set" {
			parked++
		}
	}
	all := len(s.legacy)
	for id := range s.filed {
		if _, dup := s.legacy[id]; !dup {
			all++
		}
	}
	return all - parked, parked
}

// SeenUsenet remembers a search result, so an add can file it by its id (prowlarr.UsenetSink).
func (s *Store) SeenUsenet(r prowlarr.UsenetRelease) {
	if s == nil || r.ID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.seen[r.ID]; !ok {
		s.seenOrder = append(s.seenOrder, r.ID)
	}
	s.seen[r.ID] = r
	for len(s.seenOrder) > maxSeen {
		delete(s.seen, s.seenOrder[0])
		s.seenOrder = s.seenOrder[1:]
	}
}

// Known reports whether id is a Usenet release: filed, or a recent search result.
func (s *Store) Known(id string) bool {
	if s == nil {
		return false
	}
	id = strings.ToLower(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, seen := s.seen[id]
	return seen || s.listedLocked(id)
}

// Listed reports whether id is filed.
func (s *Store) Listed(id string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listedLocked(strings.ToLower(id))
}

func (s *Store) listedLocked(id string) bool {
	_, filed := s.filed[id]
	_, old := s.legacy[id]
	return filed || old
}

// Parked reports whether id is an Easynews post: listed, never served by this build.
func (s *Store) Parked(id string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.legacy[strings.ToLower(id)]
	return ok && rec.item.Kind != "set"
}

// Refs lists every filed release, the Easynews posts included, by id.
func (s *Store) Refs() []Ref {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Ref, 0, len(s.filed)+len(s.legacy))
	for _, id := range s.legacyIDs {
		it := s.legacy[id].item
		out = append(out, Ref{ID: id, Name: it.Filename + it.Ext, Size: it.Size})
	}
	for id, e := range s.filed {
		if _, dup := s.legacy[id]; dup {
			continue
		}
		out = append(out, Ref{ID: id, Name: e.Name + e.Ext, Size: e.Size})
	}
	return out
}

// Info returns a filed release's file name and size.
func (s *Store) Info(id string) (Ref, bool) {
	if s == nil {
		return Ref{}, false
	}
	id = strings.ToLower(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec, ok := s.legacy[id]; ok {
		return Ref{ID: id, Name: rec.item.Filename + rec.item.Ext, Size: rec.item.Size}, true
	}
	if e, ok := s.filed[id]; ok {
		return Ref{ID: id, Name: e.Name + e.Ext, Size: e.Size, Filed: e.Filed}, true
	}
	return Ref{}, false
}

// CheckSample asks the servers whether a sample of a filed release's articles still exists
// (usenet.Release.Sample at percent; STAT, no download): nil when every one does. The error
// wraps usenet.ErrNoArticle only when an article is on no server; any other error says
// nothing about the release (a server that did not answer, a layout not readable).
func (s *Store) CheckSample(ctx context.Context, id string, percent int, rnd *rand.Rand) error {
	if s == nil {
		return ErrNotServed
	}
	id = strings.ToLower(id)
	if !s.Listed(id) || s.Parked(id) {
		return ErrNotServed
	}
	r, err := s.release(id)
	if err != nil {
		return err
	}
	// Hours of checks a run: half the connections, the rest stay for playback.
	return s.check(usenet.WithParallel(ctx, s.ss.Background()), r.Sample(percent, rnd))
}

// nzbChecksPerVolume and nzbCheckPercent are the article sample filing asks the servers for,
// as the fork filed NZBGeek releases: the first and last article of every volume (so of the
// file, whichever volume holds it), 8 more per volume, or 1 % of its articles when that is
// more (AltMount's import sample: javi11/altmount at 810318f,
// selectSegmentsForValidation in internal/usenet/validation.go).
const (
	nzbChecksPerVolume = 8
	nzbCheckPercent    = 1
)

// File files a release a recent search returned: it fetches the NZB through Prowlarr (which
// counts a grab), lays the release out from its articles' heads, checks a sample of its
// articles on the servers and only then lists it. A filed one is left as it is. Any failure
// files nothing.
func (s *Store) File(ctx context.Context, id string) error {
	if s == nil {
		return fmt.Errorf("usenet: not set up")
	}
	id = strings.ToLower(id)
	for {
		s.mu.Lock()
		if s.listedLocked(id) {
			s.mu.Unlock()
			return nil
		}
		if wait, ok := s.filing[id]; ok {
			s.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		r, ok := s.seen[id]
		if !ok {
			s.mu.Unlock()
			return fmt.Errorf("usenet: %s is no recent search result: search again", id)
		}
		done := make(chan struct{})
		s.filing[id] = done
		s.mu.Unlock()
		err := s.file(ctx, r)
		s.mu.Lock()
		delete(s.filing, id)
		s.mu.Unlock()
		close(done)
		return err
	}
}

func (s *Store) file(ctx context.Context, r prowlarr.UsenetRelease) error {
	if s.layoutNeedsServers && len(s.ss) == 0 {
		// Checked before the NZB is fetched: each fetch counts a grab.
		return fmt.Errorf("usenet: no NNTP server is set (USENET_SERVER_1)")
	}
	if s.fetchNZB == nil {
		return fmt.Errorf("usenet: no NZB source")
	}
	data, err := s.fetchNZB(ctx, r.DownloadURL)
	if err != nil {
		return err
	}
	files, err := usenet.ParseNZBFiles(bytes.NewReader(data))
	if err != nil {
		return err
	}
	name := strings.NewReplacer("/", "-", "\\", "-").Replace(r.Title)
	rel, err := s.layout(ctx, files, name)
	if err != nil {
		return err
	}
	rel.GUID = r.GUID
	if err := s.saveRelease(r.ID, rel); err != nil {
		return err
	}
	e := Entry{ID: r.ID, Name: name, Ext: filepath.Ext(rel.Name), Size: rel.Size, GUID: r.GUID,
		Indexer: r.Indexer, IndexerID: r.IndexerID, Filed: time.Now().UTC()}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.filed[r.ID] = e
	if err := s.saveIndexLocked(); err != nil {
		delete(s.filed, r.ID)
		return err
	}
	return nil
}

// Drop unfiles id; one not filed is not an error.
func (s *Store) Drop(id string) error {
	if s == nil {
		return nil
	}
	id = strings.ToLower(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.filed[id]; ok {
		delete(s.filed, id)
		if err := s.saveIndexLocked(); err != nil {
			s.filed[id] = e
			return err
		}
	}
	if rec, ok := s.legacy[id]; ok {
		delete(s.legacy, id)
		if err := s.saveLegacyLocked(); err != nil {
			s.legacy[id] = rec
			return err
		}
	}
	delete(s.rels, id)
	os.Remove(filepath.Join(s.dir, id+".json"))
	return nil
}

// saveRelease writes a layout where its reads find it, through a temp file.
func (s *Store) saveRelease(id string, rel *usenet.Release) error {
	data, err := json.Marshal(rel)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(s.dir, id+".json"), data); err != nil {
		return err
	}
	s.mu.Lock()
	s.rels[id] = rel
	s.mu.Unlock()
	return nil
}

func writeAtomic(path string, data []byte) error {
	if err := os.WriteFile(path+".tmp", data, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func (s *Store) saveIndexLocked() error {
	entries := make([]Entry, 0, len(s.filed))
	for _, e := range s.filed {
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(s.indexPath, data)
}

// saveLegacyLocked rewrites easynews.json from the items' own JSON, in their order.
func (s *Store) saveLegacyLocked() error {
	raws := make([]json.RawMessage, 0, len(s.legacy))
	kept := s.legacyIDs[:0]
	for _, id := range s.legacyIDs {
		if rec, ok := s.legacy[id]; ok {
			raws = append(raws, rec.raw)
			kept = append(kept, id)
		}
	}
	s.legacyIDs = kept
	data, err := json.MarshalIndent(raws, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(s.legacyPath, data)
}

// release returns a filed release's layout, read from disk once.
func (s *Store) release(id string) (*usenet.Release, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.rels[id]; ok {
		return r, nil
	}
	data, err := os.ReadFile(filepath.Join(s.dir, id+".json"))
	if err != nil {
		return nil, fmt.Errorf("usenet: the layout of %s: %w", id, err)
	}
	r := &usenet.Release{}
	if err := json.Unmarshal(data, r); err != nil {
		return nil, fmt.Errorf("usenet: the layout of %s: %w", id, err)
	}
	s.rels[id] = r
	return r, nil
}

// Reader writes [off, off+length) of a release's file into w (length -1: to the end).
type Reader = func(ctx context.Context, off, length int64, w io.Writer) error

// Serve returns the reader of a filed release, nil for an id that is not one: the bridge then
// reads it from the torrent engine. An Easynews post gets a reader that fails with EIO.
func (s *Store) Serve(id string) Reader {
	if s == nil {
		return nil
	}
	id = strings.ToLower(id)
	if !s.Listed(id) {
		return nil
	}
	if s.Parked(id) {
		return func(context.Context, int64, int64, io.Writer) error { return ErrNotServed }
	}
	name := id
	if ref, ok := s.Info(id); ok && ref.Name != "" {
		name = ref.Name
	}
	s.mu.Lock()
	st := s.stats
	s.mu.Unlock()
	return func(ctx context.Context, off, length int64, w io.Writer) (err error) {
		ctx, w, done := st.Track(ctx, id, name, w)
		defer func() { done(err) }()
		r, err := s.release(id)
		if err != nil {
			return err
		}
		err = s.read(ctx, r, off, length, w)
		if (errors.Is(err, usenet.ErrNoArticle) || errors.Is(err, usenet.ErrStrayArticle)) && ctx.Err() == nil {
			s.mu.Lock()
			h := s.health
			s.mu.Unlock()
			log.Printf("[Usenet] %s: an article is on no server, or only another file's is: %v", id, err)
			h.RecordUsenetFailure(id)
		}
		return err
	}
}
