package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"tiramisu/internal/bridge"
	"tiramisu/internal/config"
	"tiramisu/internal/easynews"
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
	sv, err := easynews.Start(GetStateDir(), easynews.ClientFromEnv(), usenet.ServersFromEnv())
	if err != nil {
		config.Fatal(fmt.Errorf("easynews: %w", err))
	}
	easynews.Active = sv
	bridge.Direct = sv.Serve
	http.HandleFunc("/api/easynews/search", easynewsSearch)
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
	Kind    string `json:"kind"` // "post" (HTTPS) or "set" (RAR set over NNTP)
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	Volumes int    `json:"volumes,omitempty"`
}

// easynewsSearch answers GET /api/easynews/search?q=: the Easynews posts matching q, and with NNTP
// servers the RAR sets listed whole, unscored. Each is remembered, so /api/library/add files it by
// its id. The caller picks: the Seerr bridge applies its private rules, which take the SD and 720p
// releases the profile refuses.
func easynewsSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if r.Method != http.MethodGet || q == "" {
		http.Error(w, "GET with q", http.StatusBadRequest)
		return
	}
	sv := easynews.Active
	if !sv.CanSearch() {
		http.Error(w, "Easynews is not set up", http.StatusServiceUnavailable)
		return
	}
	posts, err := sv.Search(r.Context(), q)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	hits := []easynewsHit{}
	for _, it := range posts {
		hits = append(hits, easynewsHit{ID: it.ID(), Kind: "post", Name: it.Filename, Size: it.Size})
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
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"hits": hits})
}
