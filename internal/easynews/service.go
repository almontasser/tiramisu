package easynews

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// Service is Easynews for the rest of Tiramisu: the filed items, the hits of recent searches
// and the client. Every method works on a nil *Service, which is Easynews never set up.
type Service struct {
	c    *Client // nil without credentials: filed items stay listed, reads fail
	path string

	mu   sync.Mutex
	kept map[string]Item // id -> item, persisted: what stubs point at
	seen map[string]Item // id -> item, hits of recent searches an add may name
}

// Active is the service of this process; nil until Start.
var Active *Service

// Start loads the filed items from stateDir/easynews.json. It opens them even without a
// client: the syncs drop every stub whose release no backend lists, so a lost password must
// not cost the stubs.
func Start(stateDir string, c *Client) (*Service, error) {
	s := &Service{c: c, path: filepath.Join(stateDir, "easynews.json"), kept: map[string]Item{}, seen: map[string]Item{}}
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

// Search runs a search and remembers its hits for the add that may follow.
// ponytail: seen grows until restart; searches are by hand, a few dozen hits each.
func (s *Service) Search(ctx context.Context, query string) ([]Item, error) {
	if !s.CanSearch() {
		return nil, ErrNoCredentials
	}
	items, err := s.c.Search(ctx, query)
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
	if err := s.c.Check(ctx, it); err != nil {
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
	return nil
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
	return func(ctx context.Context, off, length int64, w io.Writer) error {
		if s.c == nil {
			return ErrNoCredentials
		}
		return s.c.Copy(ctx, it, off, length, w)
	}
}
