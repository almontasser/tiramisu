package engines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// FilmReplaced is what replacing a film's release did. Replaced false: no other release was
// filed and the film is as it was; Reason says why.
type FilmReplaced struct {
	Title    string `json:"title"`
	Replaced bool   `json:"replaced"`
	File     string `json:"file,omitempty"` // the new stub's name
	Reason   string `json:"reason,omitempty"`
	Warning  string `json:"warning,omitempty"`
}

// FilmReplacer replaces the release of one film a person names (the Library page, MCP). The
// movie sync cannot do it: it searches what TMDB lists as new or popular, so an older film
// removed first never came back (Me Before You, 2027-01-01).
type FilmReplacer struct {
	movies    *HealthMovies
	blacklist func(hash string) error
}

// NewFilmReplacer builds it on a movie engine of its own; blacklist keeps one release out
// without its title, so the film stays wanted.
func NewFilmReplacer(cfg MoviesSyncerConfig, blacklist func(hash string) error) *FilmReplacer {
	return &FilmReplacer{movies: NewHealthMovies(cfg), blacklist: blacklist}
}

// Check refuses a path that names no film it can replace. waiting: the movie sync or the health
// job is at work on the films, and Replace starts when it ends.
func (r *FilmReplacer) Check(path string) (waiting bool, err error) {
	if _, err := r.film(path); err != nil {
		return false, err
	}
	if !movieTreeMu.TryLock() {
		return true, nil
	}
	movieTreeMu.Unlock()
	return false, nil
}

// Replace searches the film by the movie sync's rules and files the best other release. The
// current one goes, and is blacklisted, only once the new one is filed. A person's request, as
// the TV focus is: it spends none of the day's change budget.
func (r *FilmReplacer) Replace(ctx context.Context, path string) (*FilmReplaced, error) {
	h := r.movies
	end, err := h.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer end()
	// Read again: the film may have been replaced while this waited.
	cur, err := r.film(path)
	if err != nil {
		return nil, err
	}
	h.index[cur.imdb] = cur // the copy named, when the library holds two
	h.e.personStarted = true
	defer func() { h.e.personStarted = false }()

	// Begin's wait is as long as the sync it waits for; the search has its own limit.
	ctx, cancel := context.WithTimeout(ctx, focusTimeout)
	defer cancel()
	title, _ := titleFromStubName(filepath.Base(cur.path))
	h.e.logger.Printf("[MovieSync] Replace release: searching %s (%s)", title, cur.imdb)
	res, err := h.Film(ctx, FilmRequest{IMDB: cur.imdb, Replace: true})
	if err != nil {
		return nil, err
	}
	out := &FilmReplaced{Title: title, Replaced: res.Replaced}
	if !res.Replaced {
		switch {
		case ctx.Err() != nil:
			out.Reason = "The search ran out of time; try again later."
		case res.Offered:
			out.Reason = "Other releases were found, but none could be filed: each was dead, damaged or too slow."
		case res.Strict:
			out.Reason = "No other release passes the movie sync's rules."
		default:
			out.Reason = "No other release was found. The search may be incomplete, so try again later."
		}
		h.e.logger.Printf("[MovieSync] Replace release: %s kept: %s", filepath.Base(cur.path), out.Reason)
		return out, nil
	}
	out.File = filepath.Base(h.index[cur.imdb].path)
	if err := r.blacklist(cur.hash); err != nil {
		out.Warning = fmt.Sprintf("The old release could not be blacklisted, so a sync may pick it again: %v", err)
	}
	return out, nil
}

// film reads the stub a library path names: movies/<file>, as the library lists it, or absolute.
func (r *FilmReplacer) film(path string) (movieFile, error) {
	e := r.movies.e
	rel := strings.TrimPrefix(filepath.ToSlash(path), "movies/")
	if filepath.IsAbs(path) {
		var err error
		if rel, err = filepath.Rel(e.moviesDir, path); err != nil {
			return movieFile{}, errNotAFilm
		}
	}
	if !filepath.IsLocal(rel) || !strings.HasSuffix(strings.ToLower(rel), ".mkv") {
		return movieFile{}, errNotAFilm
	}
	full := filepath.Join(e.moviesDir, rel)
	data, err := os.ReadFile(full)
	if os.IsNotExist(err) {
		return movieFile{}, errors.New("this release is no longer in the library: it was replaced or removed meanwhile")
	}
	if err != nil {
		return movieFile{}, err
	}
	var stub struct {
		IMDB string `json:"imdb"`
	}
	hash, _ := stubTarget(full)
	if json.Unmarshal(data, &stub) != nil || stub.IMDB == "" || hash == "" {
		return movieFile{}, errors.New("this film has no IMDb id to search by: search for it by name and add a release")
	}
	is4K := is4KName(rel)
	return movieFile{path: full, imdb: stub.IMDB, hash: hash, score: e.movieQuality(filepath.Base(rel), 0, is4K), is4K: is4K}, nil
}

var errNotAFilm = errors.New("path is a film's, movies/<file>.mkv as the library lists it")
