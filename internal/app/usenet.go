package app

import (
	"fmt"

	"tiramisu/internal/bridge"
	"tiramisu/internal/config"
	"tiramisu/internal/engine/bt"
	"tiramisu/internal/library"
	"tiramisu/internal/prowlarr"
	"tiramisu/internal/syncer/engines"
	"tiramisu/internal/usenet"
	"tiramisu/internal/usenetstore"
)

// usenetStore holds the filed Usenet releases; set by startUsenet before anything lists them.
var usenetStore *usenetstore.Store

// usenetStats counts the NNTP traffic and the Usenet reads for the dashboard; set by startUsenet.
var usenetStats *usenet.Stats

// torrentBackend is the engine's Backend with the filed Usenet releases beside its torrents:
// the library and every sync must share it, or one of them sees a Usenet stub as a stub
// without a release and removes it.
func torrentBackend() engines.Backend {
	if usenetStore == nil {
		return engines.EngineBackend(eng)
	}
	return engines.WithUsenet(engines.EngineBackend(eng), usenetStore)
}

// usenetForShows is usenet.tv, or usenet.anime for an anime show, read at every use.
func usenetForShows(anime bool) bool {
	if anime {
		return gc().Usenet.Anime
	}
	return gc().Usenet.TV
}

// releaseFiles reads a filed release's own name and files without hydrating it: a Usenet
// release from its store, a torrent from its stored metainfo. The film upgrade pass scores a
// film by this name, and the numbering guard reads the number an episode's file carries.
func releaseFiles(hash string) (string, []library.FileStat, bool) {
	if r, ok := usenetStore.Info(hash); ok {
		return r.Name, []library.FileStat{{ID: 1, Path: r.Name, Length: r.Size}}, true
	}
	if eng == nil {
		return "", nil, false
	}
	info := eng.InfoBytes(hash)
	if info == nil {
		return "", nil, false
	}
	files, ok := engines.RowFiles(eng)(hash)
	return bt.InfoName(info), files, ok
}

// startUsenet loads the filed Usenet releases, sends their reads around the engine and lets
// Prowlarr's searches tell it the Usenet results an add may file. An unreadable list stops
// the start: going on without it would let the syncs remove its stubs.
func startUsenet() {
	servers := usenet.ServersFromEnv()
	st, err := usenetstore.Open(GetStateDir(), servers, prowlarr.FetchNZB)
	if err != nil {
		config.Fatal(fmt.Errorf("usenet: %w", err))
	}
	usenetStore = st
	usenetStats = usenet.NewStats(servers)
	st.SetStats(usenetStats)
	bridge.Direct = st.Serve
	prowlarr.SetUsenetSink(st)
	refs, parked := st.Refs(), 0
	for _, r := range refs {
		if st.Parked(r.ID) {
			parked++
		}
	}
	switch {
	case len(servers) > 0:
		logger.Printf("[Usenet] NNTP: %s; %d release(s) filed, %d Easynews post(s) parked until the health job replaces them", servers, len(refs)-parked, parked)
	case len(refs) > 0:
		logger.Printf("[Usenet] WARNING: USENET_SERVER_1 unset: %d filed release(s) cannot play", len(refs))
	}
}
