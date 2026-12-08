package engines

import (
	"context"
	"errors"
	"net"
	"regexp"
	"strings"
	"sync"
	"time"

	"tiramisu/internal/prowlarr"
	"tiramisu/internal/usenet"
)

var (
	reRes2160p = regexp.MustCompile(`(?i)2160p`)
	// "4K" and "UHD" count only as words: "4Kids" is an English dub, not a resolution.
	reRes4KWord = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:4k|uhd)(?:$|[^a-z0-9])`)
	reRes1080   = regexp.MustCompile(`(?i)1080[pi]`)
	reRes720    = regexp.MustCompile(`(?i)720[pi]`)
)

// is4KName reports a 2160p release. "2160p" always is one; "4K" and "UHD" only as words and
// only when the name states no 1080p or 720p: "Film.2020.4K.Remaster.1080p.BluRay" and
// "Show.S01E01.4Kids.Dub.1080p" are 1080p, "Film.2020.2160p.UHD" is 4K.
func is4KName(text string) bool {
	if reRes2160p.MatchString(text) {
		return true
	}
	return reRes4KWord.MatchString(text) && !reRes1080.MatchString(text) && !reRes720.MatchString(text)
}

// is720Name reports a release that states 720p and no higher resolution.
func is720Name(text string) bool {
	return reRes720.MatchString(text) && !reRes1080.MatchString(text) && !is4KName(text)
}

// HealthSource is what the health job (P13b) knows about the library's episodes. Nil methods
// are never called: SetHealthSource installs one, and until it does no episode is unhealthy.
type HealthSource interface {
	// UnhealthyEpisodes lists the episode keys (library.EpisodeKey) of a show's season whose
	// release is dead, thin or slow. showKey is library.ShowKey of the show.
	UnhealthyEpisodes(showKey string, season int) []string
}

var healthSource struct {
	sync.RWMutex
	h HealthSource
}

// SetHealthSource installs the health job's view of the episodes; nil removes it.
func SetHealthSource(h HealthSource) {
	healthSource.Lock()
	healthSource.h = h
	healthSource.Unlock()
}

// unhealthyEpisodes is the installed source's answer, nothing without one.
func unhealthyEpisodes(showKey string, season int) []string {
	healthSource.RLock()
	h := healthSource.h
	healthSource.RUnlock()
	if h == nil {
		return nil
	}
	return h.UnhealthyEpisodes(showKey, season)
}

// ReleaseFilesFunc reads a filed release without hydrating it: its own name (the torrent's
// info name, the Usenet release's) and its files with their stream ids. ok is false when
// nothing is stored for the hash.
type ReleaseFilesFunc func(hash string) (name string, files []FileStat, ok bool)

// usenetRefusedTTL is how long a Usenet release the add refused stays out: Sonarr's grab loop
// passes such a release for the next one, and the fork kept it out 12 h (3e13757).
const usenetRefusedTTL = 12 * time.Hour

// usenetUnavailable reports an add of a Usenet release that failed for the moment, not for the
// release: a cancelled run, the network, Prowlarr or the indexer resting (ErrNZBUnavailable),
// no NNTP server set, or a server that did not answer an article check. Every other Usenet
// release would fail the same way, so the title's Usenet tries stop for the run (Sonarr's grab
// loop stops a protocol once its download client is unavailable). Any other failure is the
// release's: gone, a pack, compressed, encrypted, or an article on no server.
func usenetUnavailable(err error) bool {
	if err == nil {
		return false
	}
	var ne net.Error
	switch {
	case errors.Is(err, usenet.ErrNoArticle), errors.Is(err, usenet.ErrNotStreamable), errors.Is(err, usenet.ErrStrayArticle):
		return false
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, prowlarr.ErrNZBUnavailable), errors.As(err, &ne):
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "no NNTP server") || strings.Contains(msg, "no NZB source") ||
		strings.Contains(msg, "could not check article")
}
