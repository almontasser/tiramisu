package engines

import (
	"context"
	"strings"

	"tiramisu/internal/library"
	"tiramisu/internal/usenetstore"
)

// UsenetReleases is the Usenet store as the backend wrapper uses it (*usenetstore.Store).
type UsenetReleases interface {
	Known(id string) bool  // filed, or a recent search result
	Listed(id string) bool // filed
	File(ctx context.Context, id string) error
	Info(id string) (usenetstore.Ref, bool)
	Drop(id string) error
	Refs() []usenetstore.Ref
}

// WithUsenet puts the filed Usenet releases beside the engine's torrents. The library and
// every sync add, list and remove releases through b, so they treat a Usenet id as one more
// torrent: listed, it keeps its stubs (the syncs drop stubs whose hash no one lists); added,
// it is filed from its NZB and never reaches the engine as a magnet nobody seeds.
func WithUsenet(b Backend, u UsenetReleases) Backend {
	if u == nil {
		return b
	}
	return usenetBackend{Backend: b, u: u}
}

type usenetBackend struct {
	Backend
	u UsenetReleases
}

// IsUsenet reports an id the Usenet store knows: filed, or a recent search result.
func (b usenetBackend) IsUsenet(id string) bool { return b.u.Known(strings.ToLower(id)) }

func (b usenetBackend) Add(ctx context.Context, link, title string) (string, bool, error) {
	if id := strings.ToLower(library.HashFromMagnet(link)); id != "" && b.u.Known(id) {
		// A failed NZB fetch or article check files nothing: the add answers 502.
		if err := b.u.File(ctx, id); err != nil {
			return "", false, err
		}
		return id, true, nil
	}
	return b.Backend.Add(ctx, link, title)
}

func (b usenetBackend) Info(ctx context.Context, hash string) (*TorrentStats, error) {
	if r, ok := b.u.Info(hash); ok {
		return &TorrentStats{Hash: r.ID, Title: r.Name, Length: r.Size,
			FileStats: []FileStat{{ID: 1, Path: r.Name, Length: r.Size}}}, nil
	}
	return b.Backend.Info(ctx, hash)
}

func (b usenetBackend) Remove(ctx context.Context, hash string) error {
	switch {
	case b.u.Listed(hash):
		return b.u.Drop(hash)
	case b.u.Known(hash):
		return nil // a search result never filed: nothing to remove
	}
	return b.Backend.Remove(ctx, hash)
}

func (b usenetBackend) Refs(ctx context.Context) ([]TorrentRef, error) {
	refs, err := b.Backend.Refs(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range b.u.Refs() {
		refs = append(refs, TorrentRef{Hash: r.ID, Title: r.Name})
	}
	return refs, nil
}

func (b usenetBackend) Hydrated(ctx context.Context) ([]string, error) {
	hs, err := b.Backend.Hydrated(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range b.u.Refs() {
		hs = append(hs, r.ID)
	}
	return hs, nil
}
