package mediaserver

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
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
// A file holding several episodes is Show_S01E01-E02_hash.mkv, the first episode's item.
var (
	reEpisodeStub = regexp.MustCompile(`(?i)_(s\d{1,2}e\d{1,4})(?:-e\d{1,4})?_[0-9a-f]{8}\.mkv$`)
	reMovieStub   = regexp.MustCompile(`^(.+_(?:19|20)\d{2})_.*\.mkv$`)
	reEpisodeID   = regexp.MustCompile(`(?i)^s\d{1,2}e\d{1,4}$`)
)

// itemUserData is the part of Jellyfin's user data worth moving with a stub.
type itemUserData struct {
	Played                bool   `json:"Played"`
	PlayCount             int    `json:"PlayCount"`
	PlaybackPositionTicks int64  `json:"PlaybackPositionTicks"`
	IsFavorite            bool   `json:"IsFavorite"`
	LastPlayedDate        string `json:"LastPlayedDate,omitempty"`
}

// worthCarrying reports whether this user has anything to lose.
func (d itemUserData) worthCarrying() bool {
	return d.Played || d.PlayCount > 0 || d.PlaybackPositionTicks > 0 || d.IsFavorite
}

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

func classFor(id string) string {
	_, key, _ := strings.Cut(id, "|")
	if reEpisodeID.MatchString(key) {
		return episodeClass
	}
	return movieClass
}

// UsePendingStore keeps the watch state of removed stubs in a file, so a restart between
// a removal and the release that replaces it does not lose them.
//
// Held state is re-examined here rather than only when the next stub is written: the
// replacement may have been filed while Tiramisu was down, and a wait that ran past
// carryLimit - Jellyfin's refresh queue can sit on a folder for hours - leaves an entry
// nothing else would ever look at again.
func (r *Reporter) UsePendingStore(path string) {
	if r == nil {
		return
	}
	r.store = newPendingStore(path)
	for id, held := range r.store.all() {
		if replacement := r.sibling(held.Path, id); replacement != "" {
			go r.apply(id, held.Users, held.Tags, replacement)
		}
	}
}

// Track follows one stub through a change of release.
//
// Jellyfin keeps user data per item, and an item is its path: the id is a hash of the
// path, and the UserData rows hang off that id. A replacement release carries a
// different info hash, which is part of the file name, so the new stub is a new item
// that starts unplayed while played, the play count, the resume position and the
// favourite flag stay on the item that just disappeared. Measured on 2026-09-16:
// re-filing 12 Angry Men lost all of it, and restoring the old path brought it back.
// The provider ids in UserData.CustomDataKey label a row; they pair nothing.
//
// Every removal reaches this, from the Library API, both sync engines and the reaper, so
// one rule covers each order in which a replacement happens. A removed stub's state is
// read while Jellyfin still has the item, then either carried onto the replacement
// already on disk, or held for the one that arrives later - the reaper drops a dead
// release and the re-search that refills it can be a run or a day later, which is why
// the list is on disk and survives a restart.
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
		if id := identity(r.root, p); id != "" {
			if statErr == nil {
				err = r.written(ctx, id, p)
			} else {
				err = r.removed(ctx, id, p)
				replaced = r.sibling(p, id) != ""
			}
		}
		// Only after the watch state is read: dropping the item first would lose it. A
		// stub another release replaced is left to Jellyfin, whose refresh that lists the
		// new stub drops the old one in the same pass. Dropping it here left 240 episodes
		// of Bleach missing for as long as a pack swap took.
		if err == nil && os.IsNotExist(statErr) && !replaced {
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
// is empty, so that report queues here behind every stub in it, and each episode's
// watch state is read before the folder's item, which takes its episodes along, is
// dropped. Counting the episodes left instead doesn't work: Jellyfin groups shows by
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
	// same release writes a new stub there while the watch state is being read. On
	// 2026-10-20 that deleted three re-filed American Horror Story stubs, and the
	// mount's unlink handler blacklisted their packs and the show's title.
	// ponytail: a stub written between this stat and the DELETE still goes; a lock
	// shared with the Library API's add would close that last window.
	if _, err := os.Stat(p); err == nil {
		return nil
	}
	return r.client.deleteItem(ctx, ids[0])
}

// removed reads what the users had on a stub that has just gone, and the item's tags, and
// either carries them onto the replacement already written or holds them for the one still
// to come.
func (r *Reporter) removed(ctx context.Context, id, p string) error {
	state, tags, err := r.capture(ctx, classFor(id), p)
	if err != nil || len(state) == 0 && len(tags) == 0 {
		return err
	}
	if sibling := r.sibling(p, id); sibling != "" {
		go r.apply(id, state, tags, sibling)
		return nil
	}
	r.store.put(id, pending{Path: p, Users: state, Tags: tags, Saved: time.Now()})
	r.logger.Printf("[Jellyfin] holding the watch state of %d user(s) for %s until a release replaces it",
		len(state), filepath.Base(p))
	return nil
}

// written carries the state a removed stub left behind onto the stub replacing it.
func (r *Reporter) written(ctx context.Context, id, p string) error {
	held, ok := r.store.take(id)
	if !ok {
		return nil
	}
	if held.Path == p {
		r.store.drop(id) // same path again: the item id never changed
		return nil
	}
	go r.apply(id, held.Users, held.Tags, p)
	return nil
}

// capture reads every user's state for the stub at p, keeping what is worth moving, and the
// item's tags. A private item (jf-private) is visible only to some users: one who cannot see
// it has nothing on it. The tags are read as an unrestricted administrator sees the item.
func (r *Reporter) capture(ctx context.Context, class, p string) (map[string]itemUserData, []string, error) {
	locations, err := r.client.locations(ctx)
	if err != nil {
		return nil, nil, err
	}
	on := serverPaths(locations, r.root, p)
	if len(on) == 0 {
		return nil, nil, nil // outside every library this server holds
	}
	users, err := r.client.allUsers(ctx)
	if err != nil {
		return nil, nil, err
	}
	id := itemID(class, on[0])
	state := map[string]itemUserData{}
	for _, u := range users {
		d, ok, err := r.client.userData(ctx, id, u.Id)
		if err != nil {
			return nil, nil, err
		}
		if ok && d.worthCarrying() {
			state[u.Id] = d
		}
	}
	var tags []string
	if admin := pickAdmin(users); admin != "" {
		dto, ok, err := r.client.item(ctx, id, admin)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			tags = dtoTags(dto)
		}
	}
	return state, tags, nil
}

// apply waits for the replacement to reach the library and writes the state onto it, then
// adds the removed item's tags it lacks (jf-private above all: without it the replacement is
// visible to every user, and the bridge forgets the title is private).
func (r *Reporter) apply(id string, state map[string]itemUserData, tags []string, newPath string) {
	ctx, cancel := context.WithTimeout(context.Background(), carryLimit+time.Minute)
	defer cancel()

	locations, err := r.client.locations(ctx)
	if err != nil {
		r.logger.Printf("[Jellyfin] WARNING: cannot carry the watch state onto %s: %v", filepath.Base(newPath), err)
		return
	}
	on := serverPaths(locations, r.root, newPath)
	all, err := r.client.allUsers(ctx)
	if err != nil || len(on) == 0 || len(all) == 0 {
		return
	}
	admin := pickAdmin(all)
	newID := itemID(classFor(id), on[0])
	listed := func() bool {
		if admin != "" {
			_, ok, err := r.client.item(ctx, newID, admin)
			return err == nil && ok
		}
		_, ok, err := r.client.userData(ctx, newID, all[0].Id)
		return err == nil && ok
	}

	for deadline := time.Now().Add(carryLimit); ; {
		if listed() {
			break
		}
		if time.Now().After(deadline) {
			r.logger.Printf("[Jellyfin] WARNING: %s never reached the library, its watch state is still held",
				filepath.Base(newPath))
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(carryPoll):
		}
	}

	for user, d := range state {
		if err := r.client.setUserData(ctx, newID, user, d); err != nil {
			r.logger.Printf("[Jellyfin] WARNING: cannot carry the watch state onto %s: %v", filepath.Base(newPath), err)
			return
		}
	}
	if len(tags) > 0 {
		if admin == "" {
			r.logger.Printf("[Jellyfin] WARNING: no administrator to tag %s %v as its predecessor was; held", filepath.Base(newPath), tags)
			return
		}
		added, err := r.client.addTags(ctx, newID, admin, tags)
		if err != nil {
			r.logger.Printf("[Jellyfin] WARNING: cannot carry the tags %v onto %s: %v", tags, filepath.Base(newPath), err)
			return
		}
		if len(added) > 0 {
			r.logger.Printf("[Jellyfin] carried the tags %v onto %s", added, filepath.Base(newPath))
		}
	}
	r.store.drop(id)
	r.logger.Printf("[Jellyfin] carried the watch state of %d user(s) onto %s", len(state), filepath.Base(newPath))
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

// jfUser is a Jellyfin user with the part of its policy a carry needs.
type jfUser struct {
	Id     string
	Policy struct {
		IsAdministrator bool
		AllowedTags     []string
		BlockedTags     []string
	}
}

// allUsers lists every user on the server.
func (c *JellyfinClient) allUsers(ctx context.Context) ([]jfUser, error) {
	resp, err := c.send(ctx, http.MethodGet, "/Users", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var users []jfUser
	if err := json.NewDecoder(resp.Body).Decode(&users); err != nil {
		return nil, err
	}
	return users, nil
}

// pickAdmin is an administrator who sees every item: no allowed or blocked tags (the private
// account's rules hide items from others). Any administrator when none is unrestricted; ""
// when the server lists none.
func pickAdmin(users []jfUser) string {
	any := ""
	for _, u := range users {
		if !u.Policy.IsAdministrator {
			continue
		}
		if len(u.Policy.AllowedTags) == 0 && len(u.Policy.BlockedTags) == 0 {
			return u.Id
		}
		if any == "" {
			any = u.Id
		}
	}
	return any
}

// item returns an item's full DTO as user sees it, and whether the item exists.
func (c *JellyfinClient) item(ctx context.Context, id, user string) (map[string]any, bool, error) {
	resp, err := c.send(ctx, http.MethodGet, "/Items/"+url.PathEscape(id)+"?userId="+url.QueryEscape(user), nil)
	if err != nil {
		if strings.Contains(err.Error(), "status 404") {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer resp.Body.Close()
	var dto map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&dto); err != nil {
		return nil, false, err
	}
	return dto, true, nil
}

// dtoTags reads an item DTO's Tags.
func dtoTags(dto map[string]any) []string {
	raw, _ := dto["Tags"].([]any)
	out := make([]string, 0, len(raw))
	for _, t := range raw {
		if s, ok := t.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// addTags adds to an item the tags it lacks through Jellyfin's own item update: the item's
// DTO, read as admin, written back whole with the tags merged (POST /Items/{id}). Nothing is
// sent when it has them all. It returns the tags added.
func (c *JellyfinClient) addTags(ctx context.Context, id, admin string, tags []string) ([]string, error) {
	dto, ok, err := c.item(ctx, id, admin)
	if err != nil || !ok {
		if err == nil {
			err = fmt.Errorf("item %s not found", id)
		}
		return nil, err
	}
	have := dtoTags(dto)
	seen := map[string]bool{}
	for _, t := range have {
		seen[strings.ToLower(t)] = true
	}
	var added []string
	for _, t := range tags {
		if !seen[strings.ToLower(t)] {
			seen[strings.ToLower(t)] = true
			added = append(added, t)
		}
	}
	if len(added) == 0 {
		return nil, nil
	}
	merged := make([]any, 0, len(have)+len(added))
	for _, t := range append(have, added...) {
		merged = append(merged, t)
	}
	dto["Tags"] = merged
	body, err := json.Marshal(dto)
	if err != nil {
		return nil, err
	}
	resp, err := c.send(ctx, http.MethodPost, "/Items/"+url.PathEscape(id), body)
	if err != nil {
		return nil, err
	}
	resp.Body.Close()
	return added, nil
}

// userData returns one user's state for an item, and whether the item exists at all.
func (c *JellyfinClient) userData(ctx context.Context, id, user string) (itemUserData, bool, error) {
	endpoint := fmt.Sprintf("/Items?ids=%s&userId=%s&fields=UserData&limit=1",
		url.QueryEscape(id), url.QueryEscape(user))
	resp, err := c.send(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return itemUserData{}, false, err
	}
	defer resp.Body.Close()
	var body struct {
		Items []struct {
			UserData itemUserData `json:"UserData"`
		} `json:"Items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return itemUserData{}, false, err
	}
	if len(body.Items) == 0 {
		return itemUserData{}, false, nil
	}
	return body.Items[0].UserData, true, nil
}

// setUserData writes one user's state onto an item.
func (c *JellyfinClient) setUserData(ctx context.Context, id, user string, d itemUserData) error {
	body, err := json.Marshal(d)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("/UserItems/%s/UserData?userId=%s", url.QueryEscape(id), url.QueryEscape(user))
	resp, err := c.send(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}
