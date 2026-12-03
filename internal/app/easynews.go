package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"tiramisu/internal/bridge"
	"tiramisu/internal/config"
	"tiramisu/internal/easynews"
	"tiramisu/internal/newznab"
	"tiramisu/internal/syncer/engines"
	"tiramisu/internal/usenet"
)

// torrentBackend is the engine's Backend with the filed Easynews items beside its torrents:
// the library and every sync must share it, or one of them sees an Easynews stub as a stub
// without a release and removes it.
func torrentBackend() engines.Backend { return engines.WithEasynews(engines.EngineBackend(eng)) }

// startEasynews loads the filed Easynews items and sends their reads around the engine. An
// unreadable list stops the start: going on without it would let the syncs remove its stubs.
func startEasynews() {
	sv, err := easynews.Start(GetStateDir(), easynews.ClientFromEnv(), newznab.FromEnv(), usenet.ServersFromEnv())
	if err != nil {
		config.Fatal(fmt.Errorf("easynews: %w", err))
	}
	easynews.Active = sv
	bridge.Direct = sv.Serve
	http.HandleFunc("/api/easynews/search", easynewsSearch)
	if sv.CanSearchIndexer() {
		logger.Printf("[Easynews] NZBGeek on: its releases are read from %s", usenet.ServersFromEnv())
	}
	switch n := len(sv.Filed()); {
	case sv.CanSearchSets():
		logger.Printf("[Easynews] On with NNTP (%s), %d release(s) filed", usenet.ServersFromEnv(), n)
	case sv.CanSearch():
		logger.Printf("[Easynews] On, %d release(s) filed", n)
	case n > 0:
		logger.Printf("[Easynews] WARNING: EASYNEWS_USERNAME/EASYNEWS_PASSWORD unset, %d filed release(s) cannot play", n)
	}
}

// easynewsHit is one release of an Easynews search, as /api/easynews/search lists it. Name is
// the post's file name, or the set's release name, without the extension.
type easynewsHit struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"` // "post" (HTTPS), "set" (RAR set over NNTP) or "nzb" (NZBGeek's release, over NNTP)
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	Volumes int    `json:"volumes,omitempty"`
	ByID    bool   `json:"by_id,omitempty"` // an indexer hit its id search found: the title's, whatever its name
}

// easynewsSearch answers GET /api/easynews/search?q=: the Easynews posts matching q, with NNTP
// servers the RAR sets listed whole, and with an NZBGeek key its releases, unscored. Each is
// remembered, so /api/library/add files it by its id. The caller picks: the Seerr bridge applies
// its private rules, which take the SD and 720p releases the profile refuses. A failed NZBGeek
// search only logs: the Easynews hits stand without it.
//
// With imdb= (a film), or tvdb= and season= (a TV season), NZBGeek is searched by that id first
// and by q only when the id finds nothing, as the syncs search it (Sonarr's and Radarr's order);
// the id's hits carry by_id.
func easynewsSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if r.Method != http.MethodGet || q == "" {
		http.Error(w, "GET with q", http.StatusBadRequest)
		return
	}
	sv := easynews.Active
	if !sv.CanSearch() && !sv.CanSearchIndexer() {
		http.Error(w, "Easynews is not set up", http.StatusServiceUnavailable)
		return
	}
	hits := []easynewsHit{}
	if sv.CanSearch() {
		posts, err := sv.Search(r.Context(), q)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		for _, it := range posts {
			hits = append(hits, easynewsHit{ID: it.ID(), Kind: "post", Name: it.Filename, Size: it.Size})
		}
	}
	if sv.CanSearchSets() {
		sets, err := sv.SearchSets(r.Context(), q)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		for _, it := range sets {
			hits = append(hits, easynewsHit{ID: it.ID(), Kind: "set", Name: it.Filename, Size: it.Size, Volumes: len(it.Vols)})
		}
	}
	if sv.CanSearchIndexer() {
		items, byID, err := indexerHits(r, sv, q)
		if err != nil {
			logger.Printf("[Easynews] NZBGeek search for %q: %v", q, err)
		}
		for _, it := range items {
			hits = append(hits, easynewsHit{ID: it.ID(), Kind: "nzb", Name: it.Filename, Size: it.Size, ByID: byID})
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"hits": hits})
}

// indexerHits searches NZBGeek for a request: by the imdb, or tvdb and season, it names, then by
// q when the id found nothing or there is none. byID says the items came from the id.
func indexerHits(r *http.Request, sv *easynews.Service, q string) (items []easynews.Item, byID bool, err error) {
	v := r.URL.Query()
	var id *newznab.Query
	if imdb := strings.TrimSpace(v.Get("imdb")); imdb != "" {
		id = &newznab.Query{Type: "movie", Cats: newznab.MovieCategories, IMDb: imdb}
	} else if tvdb, _ := strconv.Atoi(v.Get("tvdb")); tvdb > 0 {
		season, _ := strconv.Atoi(v.Get("season"))
		id = &newznab.Query{Type: "tvsearch", Cats: newznab.TVCategories, TVDB: tvdb, Season: season}
	}
	if id != nil {
		items, _, err = sv.SearchIndexer(r.Context(), *id)
		if err != nil || len(items) > 0 {
			return items, err == nil, err
		}
	}
	items, _, err = sv.SearchIndexer(r.Context(), newznab.Query{Type: "search", Cats: append(slices.Clone(newznab.MovieCategories), newznab.TVCategories...), Q: q})
	return items, false, err
}
