package engines

import (
	"context"
	"fmt"
	"net"
	"syscall"
	"testing"
	"time"

	"tiramisu/internal/metadb"
	"tiramisu/internal/usenet"
)

// secondRow files S01E02 from a dead release beside the fixture's S01E01, and returns the
// request that replaces both.
func secondRow(h *HealthTV, key, path string) (SeasonRequest, string) {
	two := h.e.episodeKey("Show", "2020-01-01", 1, 2)
	h.e.registry[two] = TVEpisodeEntry{Hash: usenetID("inc2"), FilePath: path + "2", Source: "api", QualityScore: 1 << 30}
	req := replaceReq(key, path, true)
	req.Entries = append(req.Entries, metadb.EpisodeEntry{EpisodeKey: two, FilePath: path + "2", Hash: usenetID("inc2"), ShowIMDB: "tt1"})
	req.DubAllowed[two] = true
	return req, two
}

// The episodes a health search replaces are tried until a release files, past the singles limit:
// failed tries of one leave the next its own.
func TestHealthReplacementTriesPastTheSinglesLimit(t *testing.T) {
	var items []map[string]any
	for i := range tvSinglesLimit + 5 {
		items = append(items, usenetItem(fmt.Sprintf("gone%d", i), fmt.Sprintf("Show.S01E01.1080p.WEB.h264-GONE%d", i), 3))
	}
	items = append(items, usenetItem("good", "Show.S01E01.1080p.WEB.h264-GOOD", 2), usenetItem("good2", "Show.S01E02.1080p.WEB.h264-GOOD", 1))
	h, store, key, path, _ := healthTVFixture(t, items)
	for i := range tvSinglesLimit + 5 {
		store.errs[usenetID(fmt.Sprintf("gone%d", i))] = usenet.ErrNoArticle
	}
	req, two := secondRow(h, key, path)
	res, err := h.Season(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Replaced[key] != usenetID("good") || res.Replaced[two] != usenetID("good2") || len(res.Deferred) != 0 {
		t.Fatalf("replaced %v, deferred %v after %d tries; want both", res.Replaced, res.Deferred, len(store.tries))
	}
}

// A season search that loses Usenet, or runs out of time, says which episodes it never tried.
func TestHealthSearchDefersWhatItNeverTried(t *testing.T) {
	items := []map[string]any{
		usenetItem("gone", "Show.S01E01.1080p.WEB.h264-GONE", 3),
		usenetItem("down", "Show.S01E01.1080p.WEB.h264-DOWN", 2),
		usenetItem("two", "Show.S01E02.1080p.WEB.h264-TWO", 1),
	}
	broken := fmt.Errorf("usenet x:443: %w", &net.OpError{Op: "write", Err: syscall.EPIPE})

	h, store, key, path, _ := healthTVFixture(t, items)
	store.errs[usenetID("gone")], store.errs[usenetID("down")] = usenet.ErrNoArticle, broken
	req, two := secondRow(h, key, path)
	res, err := h.Season(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Deferred[key] || !res.Deferred[two] || len(store.tries) != 2 {
		t.Errorf("Usenet down: deferred %v after %d tries; want S01E02 alone, S01E01 was tried", res.Deferred, len(store.tries))
	}

	h, store, key, path, _ = healthTVFixture(t, items)
	req, two = secondRow(h, key, path)
	req.Until = time.Now().Add(-time.Second)
	if res, err = h.Season(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if !res.Deferred[key] || !res.Deferred[two] || len(store.tries) != 0 {
		t.Errorf("out of time: deferred %v after %d tries; want both and none", res.Deferred, len(store.tries))
	}
}
