package easynews

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"tiramisu/internal/usenet"
)

// Service is Easynews for the rest of Tiramisu: the filed items, the hits of recent searches
// and the client. Every method works on a nil *Service, which is Easynews never set up.
type Service struct {
	c     *Client // nil without credentials: filed items stay listed, reads fail
	ss    usenet.Servers
	cache *usenet.Cache
	path  string
	dir   string // a filed set's layout: dir/<id>.json

	mu   sync.Mutex
	kept map[string]Item // id -> item, persisted: what stubs point at
	seen map[string]Item // id -> item, hits of recent searches an add may name
	rels map[string]*usenet.Release

	meter meter
}

// cacheBytes is how much decoded article data the sets share in RAM.
const cacheBytes = 256 << 20

// Active is the service of this process; nil until Start.
var Active *Service

// Start loads the filed items from stateDir/easynews.json. It opens them even without a
// client: the syncs drop every stub whose release no backend lists, so a lost password must
// not cost the stubs.
// A set's layout lives apart, in stateDir/usenet: a missing one fails the set's reads and
// never delists it.
func Start(stateDir string, c *Client, ss usenet.Servers) (*Service, error) {
	s := &Service{c: c, ss: ss, cache: usenet.NewCache(cacheBytes), path: filepath.Join(stateDir, "easynews.json"),
		dir: filepath.Join(stateDir, "usenet"), kept: map[string]Item{}, seen: map[string]Item{}, rels: map[string]*usenet.Release{}}
	data, err := os.ReadFile(s.path)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if len(data) > 0 {
		var items []Item
		if err := json.Unmarshal(data, &items); err != nil {
			return nil, fmt.Errorf("%s: %w", s.path, err)
		}
		for _, it := range items {
			s.kept[it.ID()] = it
		}
	}
	return s, nil
}

// CanSearch reports whether searches and reads can run.
func (s *Service) CanSearch() bool { return s != nil && s.c != nil }

// CanSearchSets reports whether RAR sets can be found and read: Easynews lists them and
// gives their NZBs, the NNTP servers serve their articles.
func (s *Service) CanSearchSets() bool { return s.CanSearch() && len(s.ss) > 0 }

// Search runs a search and remembers its hits for the add that may follow.
// ponytail: seen grows until restart; searches are by hand, a few dozen hits each.
func (s *Service) Search(ctx context.Context, query string) ([]Item, error) {
	if !s.CanSearch() {
		return nil, ErrNoCredentials
	}
	return s.remember(s.c.Search(ctx, query))
}

// SearchSets returns the RAR sets matching query, remembered like Search's hits.
func (s *Service) SearchSets(ctx context.Context, query string) ([]Item, error) {
	if !s.CanSearchSets() {
		return nil, ErrNoCredentials
	}
	return s.remember(s.c.SearchSets(ctx, query))
}

func (s *Service) remember(items []Item, err error) ([]Item, error) {
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	for _, it := range items {
		s.seen[it.ID()] = it
	}
	s.mu.Unlock()
	return items, nil
}

// Item returns a filed item, or the hit of a recent search.
func (s *Service) Item(id string) (Item, bool) {
	if s == nil {
		return Item{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if it, ok := s.kept[id]; ok {
		return it, true
	}
	it, ok := s.seen[id]
	return it, ok
}

// Kept reports whether id is filed.
func (s *Service) Kept(id string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.kept[id]
	return ok
}

// Keep files the hit id names once its server answers a range with the size the search
// reported; a filed one is left as it is.
func (s *Service) Keep(ctx context.Context, id string) error {
	if s == nil {
		return fmt.Errorf("easynews: not started")
	}
	if s.Kept(id) {
		return nil
	}
	it, ok := s.Item(id)
	if !ok {
		return fmt.Errorf("easynews: %s is not a recent search hit", id)
	}
	if !s.CanSearch() {
		return ErrNoCredentials
	}
	if it.Kind == KindSet {
		var err error
		if it, err = s.fileSet(ctx, id, it); err != nil {
			return err
		}
	} else if err := s.c.Check(ctx, it); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kept[id] = it
	if err := s.saveLocked(); err != nil {
		delete(s.kept, id)
		return err
	}
	return nil
}

// Drop unfiles id; one not filed is not an error.
func (s *Service) Drop(id string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.kept[id]
	if !ok {
		return nil
	}
	delete(s.kept, id)
	if err := s.saveLocked(); err != nil {
		s.kept[id] = it
		return err
	}
	if it.Kind == KindSet {
		delete(s.rels, id)
		os.Remove(filepath.Join(s.dir, id+".json"))
	}
	return nil
}

// setChecksPerVolume is how many articles of each volume, besides its first and last, filing
// a set asks the servers for: one connection answers ~10 a second, so a whole-file check would
// take minutes.
const setChecksPerVolume = 8

// fileSet lays a set out before it is filed: its full volume list and their NZB from Easynews,
// each volume's first article (sizes and the RAR headers) and a sample of the rest from the
// NNTP servers. The item comes back named and sized after the file inside.
func (s *Service) fileSet(ctx context.Context, id string, it Item) (Item, error) {
	if !s.CanSearchSets() {
		return Item{}, fmt.Errorf("easynews: no NNTP server is set (USENET_SERVER_1)")
	}
	it, err := s.c.refreshSet(ctx, it)
	if err != nil {
		return Item{}, err
	}
	files, err := s.c.nzb(ctx, it)
	if err != nil {
		return Item{}, err
	}
	names := make([]string, len(it.Vols))
	for i, v := range it.Vols {
		names[i] = v.Filename + v.Ext
	}
	rel, err := usenet.Build(ctx, s.ss, files, names)
	if err != nil {
		return Item{}, err
	}
	if err := rel.Check(ctx, s.ss, setChecksPerVolume); err != nil {
		return Item{}, err
	}
	data, err := json.Marshal(rel)
	if err != nil {
		return Item{}, err
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return Item{}, err
	}
	path := filepath.Join(s.dir, id+".json")
	if err := os.WriteFile(path+".tmp", data, 0o600); err != nil {
		return Item{}, err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return Item{}, err
	}
	ext := filepath.Ext(rel.Name)
	it.Filename, it.Ext, it.Size = strings.TrimSuffix(rel.Name, ext), ext, rel.Size
	s.mu.Lock()
	s.rels[id] = rel
	s.mu.Unlock()
	return it, nil
}

// release returns a filed set's layout, read from disk once.
func (s *Service) release(id string) (*usenet.Release, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.rels[id]; ok {
		return r, nil
	}
	data, err := os.ReadFile(filepath.Join(s.dir, id+".json"))
	if err != nil {
		return nil, fmt.Errorf("easynews: the layout of set %s: %w", id, err)
	}
	r := &usenet.Release{}
	if err := json.Unmarshal(data, r); err != nil {
		return nil, fmt.Errorf("easynews: the layout of set %s: %w", id, err)
	}
	s.rels[id] = r
	return r, nil
}

// Filed lists the filed items, by id.
func (s *Service) Filed() map[string]Item {
	out := map[string]Item{}
	if s == nil {
		return out
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, it := range s.kept {
		out[id] = it
	}
	return out
}

// saveLocked writes kept through a temp file, so a crash leaves the old list whole.
func (s *Service) saveLocked() error {
	items := make([]Item, 0, len(s.kept))
	for _, it := range s.kept {
		items = append(items, it)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Hash < items[j].Hash })
	data, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// Serve returns the reader of a filed item, nil for an id that is not one: the bridge then
// reads it from the torrent engine.
func (s *Service) Serve(id string) func(ctx context.Context, off, length int64, w io.Writer) error {
	if s == nil {
		return nil
	}
	it, ok := s.Item(id)
	if !ok {
		return nil
	}
	// Each read gets its own writers: the pump and a read-ahead fill often read one release at once.
	served := func(w io.Writer) io.Writer { return countingWriter{w: w, count: func(n int) { s.meter.served(id, n) }} }
	if it.Kind == KindSet {
		return func(ctx context.Context, off, length int64, w io.Writer) error {
			if len(s.ss) == 0 {
				return fmt.Errorf("easynews: no NNTP server is set (USENET_SERVER_1)")
			}
			r, err := s.release(id)
			if err != nil {
				return err
			}
			ctx = usenet.WithMeter(ctx, func(server string, n int) { s.meter.fetched(id, server, n) })
			return r.Copy(ctx, s.ss, s.cache, off, length, served(w))
		}
	}
	return func(ctx context.Context, off, length int64, w io.Writer) error {
		if s.c == nil {
			return ErrNoCredentials
		}
		fetched := countingWriter{w: served(w), count: func(n int) { s.meter.fetched(id, easynewsSource, n) }}
		return s.c.Copy(ctx, it, off, length, fetched)
	}
}
