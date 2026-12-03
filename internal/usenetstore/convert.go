package usenetstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tiramisu/internal/usenet"
)

// This file is what the one-shot Easynews converter (cmd/easynews-convert) needs of the store:
// the parked posts, and a way to file each one's NNTP layout under the post's own id, so its
// stub, registry rows and watch state stay with it.

// Post is an Easynews post of the fork's easynews.json: listed under its old id, not served
// until it is converted.
type Post struct {
	ID       string
	Hash     string
	Filename string // without the extension
	Ext      string // with the dot
	Size     int64
}

// Posts lists the parked posts, in easynews.json's order.
func (s *Store) Posts() []Post {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Post
	for _, id := range s.legacyIDs {
		rec, ok := s.legacy[id]
		if !ok || rec.item.Kind == "set" {
			continue
		}
		it := rec.item
		out = append(out, Post{ID: id, Hash: it.Hash, Filename: it.Filename, Ext: it.Ext, Size: it.Size})
	}
	return out
}

// Filed returns the entry usenet.json holds for id.
func (s *Store) Filed(id string) (Entry, bool) {
	if s == nil {
		return Entry{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.filed[strings.ToLower(id)]
	return e, ok
}

// CheckRelease asks the servers for the article sample filing asks for (nzbChecksPerVolume,
// nzbCheckPercent). It fails with usenet.ErrNoArticle only when every server answered that an
// article is not there.
func CheckRelease(ctx context.Context, ss usenet.Servers, rel *usenet.Release) error {
	return rel.Check(ctx, ss, nzbChecksPerVolume, nzbCheckPercent)
}

// Source is where a converted post's NZB came from, as usenet.json records it.
type Source struct {
	GUID      string
	Indexer   string
	IndexerID int
}

// ErrNotParked is a conversion of an id that is not a parked Easynews post.
var ErrNotParked = errors.New("usenet: not a parked Easynews post")

// Convert files rel under the parked post id: its layout in usenet/<id>.json, an entry in
// usenet.json with the post's own name, extension and size (so the file the library shows
// does not change), and then, last, the post leaves easynews.json, the other items keeping
// their JSON and order. Until that last write the post stays parked, so a failure at any step
// leaves it listed. rel must hold exactly the post's size. A post converted already is left
// as it is.
func (s *Store) Convert(id string, rel *usenet.Release, src Source, now time.Time) error {
	if s == nil {
		return fmt.Errorf("usenet: not set up")
	}
	id = strings.ToLower(id)
	post, err := s.parked(id)
	if err != nil {
		return err
	}
	if rel == nil || rel.Size != post.Size {
		var got int64 = -1
		if rel != nil {
			got = rel.Size
		}
		return fmt.Errorf("usenet: %s holds %d bytes, the post %d", id, got, post.Size)
	}
	if src.GUID != "" && rel.GUID == "" {
		rel.GUID = src.GUID
	}
	if err := s.saveRelease(id, rel); err != nil {
		return err
	}
	e := Entry{ID: id, Name: post.Filename, Ext: post.Ext, Size: post.Size, GUID: src.GUID,
		Indexer: src.Indexer, IndexerID: src.IndexerID, Filed: now.UTC()}
	s.mu.Lock()
	defer s.mu.Unlock()
	old, had := s.filed[id]
	s.filed[id] = e
	if err := s.saveIndexLocked(); err != nil {
		if had {
			s.filed[id] = old
		} else {
			delete(s.filed, id)
		}
		return err
	}
	return s.unparkLocked(id)
}

// Finish completes a conversion that was cut short, or that a fresh easynews.json put back:
// the post is still parked, but usenet.json lists it with the post's name and size and its
// layout holds that size. It reports whether it unparked the post; false, with no error, is a
// post with no such entry, which needs converting.
func (s *Store) Finish(id string) (bool, error) {
	if s == nil {
		return false, fmt.Errorf("usenet: not set up")
	}
	id = strings.ToLower(id)
	post, err := s.parked(id)
	if err != nil {
		return false, err
	}
	e, ok := s.Filed(id)
	if !ok {
		return false, nil
	}
	if e.Name != post.Filename || e.Ext != post.Ext || e.Size != post.Size {
		return false, fmt.Errorf("usenet: usenet.json lists %s as %s%s (%d bytes), the post is %s%s (%d bytes)",
			id, e.Name, e.Ext, e.Size, post.Filename, post.Ext, post.Size)
	}
	data, err := os.ReadFile(filepath.Join(s.dir, id+".json"))
	if err != nil {
		return false, fmt.Errorf("usenet: the layout of %s: %w", id, err)
	}
	rel := &usenet.Release{}
	if err := json.Unmarshal(data, rel); err != nil {
		return false, fmt.Errorf("usenet: the layout of %s: %w", id, err)
	}
	if rel.Size != post.Size || len(rel.Volumes) == 0 {
		return false, fmt.Errorf("usenet: the layout of %s holds %d bytes, the post %d", id, rel.Size, post.Size)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.unparkLocked(id); err != nil {
		return false, err
	}
	return true, nil
}

// parked returns the parked post id.
func (s *Store) parked(id string) (Post, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.legacy[id]
	if !ok || rec.item.Kind == "set" {
		return Post{}, fmt.Errorf("%w: %s", ErrNotParked, id)
	}
	it := rec.item
	return Post{ID: id, Hash: it.Hash, Filename: it.Filename, Ext: it.Ext, Size: it.Size}, nil
}

// unparkLocked removes a post from easynews.json; on a failed write the post stays listed, in
// its place (saveLegacyLocked drops it from legacyIDs before it writes).
func (s *Store) unparkLocked(id string) error {
	rec := s.legacy[id]
	order := append([]string(nil), s.legacyIDs...)
	delete(s.legacy, id)
	if err := s.saveLegacyLocked(); err != nil {
		s.legacy[id] = rec
		s.legacyIDs = order
		return err
	}
	return nil
}
