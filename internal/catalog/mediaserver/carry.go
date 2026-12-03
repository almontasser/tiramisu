package mediaserver

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"
)

// The .NET types Jellyfin hashes with a path to make an item id, for the two kinds of
// stub Tiramisu writes and the folders that hold episodes.
const (
	movieClass   = "MediaBrowser.Controller.Entities.Movies.Movie"
	episodeClass = "MediaBrowser.Controller.Entities.TV.Episode"
	seasonClass  = "MediaBrowser.Controller.Entities.TV.Season"
	seriesClass  = "MediaBrowser.Controller.Entities.TV.Series"
)

// carryPoll is how often a carry looks for the replacement item, carryLimit how long it
// keeps looking, and trackQueue how many stub changes may wait to be examined. The item
// exists only once Jellyfin has refreshed the folder, which is LibraryMonitorDelay after
// the report at best and longer when its refresh queue is busy. Vars so tests need not
// wait them out.
var (
	carryPoll  = 30 * time.Second
	carryLimit = 30 * time.Minute
	// A show removed whole is one change per episode, and ONE PIECE has over 1,100.
	trackQueue = 1 << 14
)

// An episode stub is Show_S01E02_1a2b3c4d.mkv, a movie stub Title_1994_1080p_5.1_hash.mkv.
var (
	reEpisodeStub = regexp.MustCompile(`(?i)_(s\d{1,2}e\d{1,4})_[0-9a-f]{8}\.mkv$`)
	reMovieStub   = regexp.MustCompile(`^(.+_(?:19|20)\d{2})_.*\.mkv$`)
)

// itemID is Jellyfin's id for a path: the MD5 of the .NET type name and the path in
// UTF-16, read back as a Guid, whose first three fields are little-endian. Checked
// against every movie and episode sampled on 2026-09-16. Computing it saves listing a
// 14,000-item library to find one path, and works for an item already dropped.
func itemID(class, serverPath string) string {
	sum := md5.Sum(utf16LE(class + serverPath))
	b := []byte{sum[3], sum[2], sum[1], sum[0], sum[5], sum[4], sum[7], sum[6]}
	return hex.EncodeToString(append(b, sum[8:]...))
}

func utf16LE(s string) []byte {
	out := make([]byte, 0, len(s)*2)
	for _, u := range utf16.Encode([]rune(s)) {
		out = append(out, byte(u), byte(u>>8))
	}
	return out
}

// identity names what a stub stands for, whatever release is behind it: an episode by
// its show folder and numbers, a film by its title and year. Everything else in a stub's
// name comes from the release - the info hash always, the resolution and audio tags for
// a film - so none of it can be part of the identity. Empty when the path is not a stub.
func identity(root, p string) string {
	rel, err := filepath.Rel(root, p)
	if err != nil || strings.HasPrefix(rel, "..") {
		return ""
	}
	rel = filepath.ToSlash(rel)
	tree, rest, ok := strings.Cut(rel, "/")
	if !ok {
		return ""
	}
	base := filepath.Base(rest)
	if m := reEpisodeStub.FindStringSubmatch(base); m != nil {
		show, _, ok := strings.Cut(rest, "/")
		if !ok {
			return ""
		}
		return tree + "/" + show + "|" + strings.ToUpper(m[1])
	}
	if m := reMovieStub.FindStringSubmatch(base); m != nil {
		return tree + "|" + m[1]
	}
	return ""
}

// Track follows one stub or stub folder through a change. A removed one's item is
// dropped from Jellyfin (see forget), unless another release's stub already stands for
// the same episode or film. Every removal reaches this, from the Library API, both sync
// engines and the reaper.
func (r *Reporter) Track(path string) {
	if r == nil || path == "" {
		return
	}
	r.trackOnce.Do(func() {
		r.track = make(chan string, trackQueue)
		go r.trackLoop()
	})
	select {
	case r.track <- path:
	default:
		r.logger.Printf("[Jellyfin] WARNING: too many stub changes at once, not tracking %s",
			filepath.Base(path))
	}
}

func (r *Reporter) trackLoop() {
	for p := range r.track {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		_, statErr := os.Stat(p)
		var err error
		replaced := false
		if id := identity(r.root, p); id != "" && statErr != nil {
			replaced = r.sibling(p, id) != ""
		}
		// A stub another release replaced is left to Jellyfin, whose refresh that lists
		// the new stub drops the old one in the same pass. Dropping it here left 240
		// episodes of Bleach missing for as long as a pack swap took.
		if os.IsNotExist(statErr) && !replaced {
			err = r.forget(ctx, p)
		}
		cancel()
		if err != nil {
			r.logger.Printf("[Jellyfin] WARNING: cannot track %s: %v", filepath.Base(p), err)
		}
	}
}

// forget drops a removed stub or folder from Jellyfin: its own item only. Reporting
// the path made Jellyfin refresh the nearest item still on disk, which for a movie, or
// a show removed whole, is the whole library.
//
// A season or show goes on its folder's own report. A folder is removed only once it
// is empty, so that report queues here behind every stub in it. Counting the episodes left instead doesn't work: Jellyfin groups shows by
// TMDB id, so a show in two folders counts the other folder's episodes as its own.
func (r *Reporter) forget(ctx context.Context, p string) error {
	libs, err := r.client.libraries(ctx)
	if err != nil {
		return err
	}
	ids, _ := jellyfinIDs(libs, r.root, p)
	if len(ids) == 0 {
		return nil
	}
	listed, err := r.client.listed(ctx, ids[0])
	if err != nil || !listed {
		return err
	}
	// Jellyfin deletes the item's path too, and a remove followed by an add of the
	// same release writes a new stub there while the removal is being tracked. On
	// 2026-10-20 that deleted three re-filed American Horror Story stubs, and the
	// mount's unlink handler blacklisted their packs and the show's title.
	// ponytail: a stub written between this stat and the DELETE still goes; a lock
	// shared with the Library API's add would close that last window.
	if _, err := os.Stat(p); err == nil {
		return nil
	}
	return r.client.deleteItem(ctx, ids[0])
}

// sibling returns the stub that already stands for the same episode or film, when a
// replacement was written before the old one was removed. Empty when there is none.
func (r *Reporter) sibling(p, id string) string {
	entries, err := os.ReadDir(filepath.Dir(p))
	if err != nil {
		return ""
	}
	for _, e := range entries {
		other := filepath.Join(filepath.Dir(p), e.Name())
		if other != p && !e.IsDir() && identity(r.root, other) == id {
			return other
		}
	}
	return ""
}
