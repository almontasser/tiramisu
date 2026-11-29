package app

import (
	"fmt"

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
	switch n := len(sv.Filed()); {
	case sv.CanSearchSets():
		logger.Printf("[Easynews] On with NNTP (%s), %d release(s) filed", usenet.ServersFromEnv(), n)
	case sv.CanSearch():
		logger.Printf("[Easynews] On, %d release(s) filed", n)
	case n > 0:
		logger.Printf("[Easynews] WARNING: EASYNEWS_USERNAME/EASYNEWS_PASSWORD unset, %d filed release(s) cannot play", n)
	}
}
