package easynews

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"tiramisu/internal/newznab"
	"tiramisu/internal/usenet"
)

// Service is Easynews for the rest of Tiramisu: the filed items, the hits of recent searches
// and the client, and the releases an indexer (NZBGeek) names, filed as sets. Every method
// works on a nil *Service, which is Easynews never set up.
type Service struct {
	c     *Client         // nil without credentials: filed items stay listed, reads fail
	idx   *newznab.Client // nil without an indexer key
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
func Start(stateDir string, c *Client, idx *newznab.Client, ss usenet.Servers) (*Service, error) {
	s := &Service{c: c, idx: idx, ss: ss, cache: usenet.NewCache(cacheBytes), path: filepath.Join(stateDir, "easynews.json"),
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

// CanSearchIndexer reports whether the indexer can be searched and its releases read: it
// names them, the NNTP servers serve their articles.
func (s *Service) CanSearchIndexer() bool { return s != nil && s.idx != nil && len(s.ss) > 0 }

// SearchIndexer runs one indexer query, every page of it, and remembers its releases like
// Search's hits. It returns them with the indexer's count. A release flagged passworded is
// kept: in a 127-title test 114 of 204 NZBs carried a password tag and only 7 were encrypted,
// and NZBGeek flags a Dragon Ball Z release that is a stored, unencrypted RAR. Filing reads
// the files' own headers and refuses what cannot be read.
func (s *Service) SearchIndexer(ctx context.Context, q newznab.Query) ([]Item, int, error) {
	if !s.CanSearchIndexer() {
		return nil, 0, fmt.Errorf("easynews: no indexer key (NZBGEEK_API_KEY) or NNTP server")
	}
	results, total, err := s.idx.SearchAll(ctx, q)
	if err != nil {
		return nil, total, err
	}
	items := make([]Item, 0, len(results))
	for _, r := range results {
		items = append(items, IndexerItem(r))
	}
	items, err = s.remember(items, nil)
	return items, total, err
}

// IndexerItem is an indexer's release as a set to file by its NZB. Its extension is a guess
// until the NZB is laid out.
func IndexerItem(r newznab.Result) Item {
	name := strings.NewReplacer("/", "-", "\\", "-").Replace(r.Title)
	return Item{Kind: KindSet, Hash: "nzbgeek-" + r.GUID, NZB: r.GUID, Filename: name, Ext: ".mkv", Size: r.Size}
}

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
	if it.NZB == "" && !s.CanSearch() {
		return ErrNoCredentials
	}
	switch {
	case it.NZB != "":
		var err error
		if it, err = s.fileNZB(ctx, id, it); err != nil {
			return err
		}
	case it.Kind == KindSet:
		var err error
		if it, err = s.fileSet(ctx, id, it); err != nil {
			return err
		}
	default:
		if err := s.c.Check(ctx, it); err != nil {
			return err
		}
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

// nzbCheckPercent is the share of each volume's articles filing an indexer's release asks for
// when it is more than setChecksPerVolume: AltMount's import sample is 1 % of a release's
// segments (javi11/altmount at 810318f: internal/config/manager.go#L2334 and
// selectSegmentsForValidation in internal/usenet/validation.go). A 20 GB file posted as one
// volume has ~26,000 articles, and 8 of them say little about a post taken down in part.
const nzbCheckPercent = 1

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
	if err := rel.Check(ctx, s.ss, setChecksPerVolume, 0); err != nil {
		return Item{}, err
	}
	if err := s.saveRelease(id, rel); err != nil {
		return Item{}, err
	}
	ext := filepath.Ext(rel.Name)
	it.Filename, it.Ext, it.Size = strings.TrimSuffix(rel.Name, ext), ext, rel.Size
	return it, nil
}

// fileNZB lays out an indexer's release before it is filed: its NZB from the indexer, the
// first article of each of its files and a sample of the rest from the NNTP servers. The item
// keeps the indexer's name, which an obfuscated post's files lack, with the file's extension
// and size.
func (s *Service) fileNZB(ctx context.Context, id string, it Item) (Item, error) {
	if !s.CanSearchIndexer() {
		return Item{}, fmt.Errorf("easynews: no indexer key (NZBGEEK_API_KEY) or NNTP server")
	}
	data, err := s.idx.NZB(ctx, it.NZB)
	if err != nil {
		return Item{}, err
	}
	files, err := usenet.ParseNZBFiles(bytes.NewReader(data))
	if err != nil {
		return Item{}, err
	}
	rel, err := usenet.FromNZB(ctx, s.ss, files, it.Filename)
	if err != nil {
		return Item{}, err
	}
	if err := rel.Check(ctx, s.ss, setChecksPerVolume, nzbCheckPercent); err != nil {
		return Item{}, err
	}
	if err := s.saveRelease(id, rel); err != nil {
		return Item{}, err
	}
	it.Ext, it.Size = filepath.Ext(rel.Name), rel.Size
	return it, nil
}

// saveRelease writes a set's layout where its reads find it, through a temp file.
func (s *Service) saveRelease(id string, rel *usenet.Release) error {
	data, err := json.Marshal(rel)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(s.dir, id+".json")
	if err := os.WriteFile(path+".tmp", data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return err
	}
	s.mu.Lock()
	s.rels[id] = rel
	s.mu.Unlock()
	return nil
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
