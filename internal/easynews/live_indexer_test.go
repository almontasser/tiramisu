package easynews

import (
	"bytes"
	"context"
	"io"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"tiramisu/internal/newznab"
	"tiramisu/internal/usenet"
)

// TestLiveIndexer runs against NZBGeek and the NNTP servers: NZBGEEK_LIVE=1, NZBGEEK_API_KEY,
// USENET_SERVER_1 and on, and NZBGEEK_QUERIES, comma-separated tv:<tvdb>:<season>:<episode>
// and movie:<imdb>. For each it files the first of up to five releases that passes, as an add
// would, then reads its head (a video's), middle and tail and times a long read. Each release
// NZBGEEK_REFUSE names (exact titles, |-separated) must be refused: encrypted, 7z, compressed,
// not a video, or taken down.
func TestLiveIndexer(t *testing.T) {
	if os.Getenv("NZBGEEK_LIVE") != "1" || os.Getenv("NZBGEEK_QUERIES")+os.Getenv("NZBGEEK_REFUSE") == "" {
		t.Skip("NZBGEEK_LIVE=1, the key, the NNTP logins and NZBGEEK_QUERIES or NZBGEEK_REFUSE run it")
	}
	ctx := context.Background()
	s, err := Start(t.TempDir(), nil, newznab.FromEnv(), usenet.ServersFromEnv())
	if err != nil || !s.CanSearchIndexer() {
		t.Fatalf("start: %v, indexer %v", err, s.CanSearchIndexer())
	}
	for _, title := range strings.Split(os.Getenv("NZBGEEK_REFUSE"), "|") {
		if title == "" {
			continue
		}
		items, _, err := s.SearchIndexer(ctx, newznab.Query{Type: "search", Cats: append(slices.Clone(newznab.MovieCategories), newznab.TVCategories...), Q: title})
		if err != nil {
			t.Errorf("refuse %s: search: %v", title, err)
			continue
		}
		i := slices.IndexFunc(items, func(it Item) bool { return it.Filename == title })
		if i < 0 {
			t.Logf("refuse %s: not listed among %d", title, len(items))
			continue
		}
		t0 := time.Now()
		if err := s.Keep(ctx, items[i].ID()); err == nil {
			t.Errorf("refuse %s: filed", title)
		} else {
			t.Logf("refused %s in %v: %v", title, time.Since(t0).Round(time.Millisecond), err)
		}
	}
	for _, spec := range strings.Split(os.Getenv("NZBGEEK_QUERIES"), ",") {
		if spec == "" {
			continue
		}
		f := strings.Split(strings.TrimSpace(spec), ":")
		var q newznab.Query
		switch {
		case f[0] == "tv" && len(f) == 4:
			q.Type, q.Cats = "tvsearch", newznab.TVCategories
			q.TVDB, _ = strconv.Atoi(f[1])
			q.Season, _ = strconv.Atoi(f[2])
			q.Episode, _ = strconv.Atoi(f[3])
		case f[0] == "movie" && len(f) == 2:
			q.Type, q.Cats, q.IMDb = "movie", newznab.MovieCategories, f[1]
		default:
			t.Fatalf("bad query %q", spec)
		}
		items, total, err := s.SearchIndexer(ctx, q)
		if err != nil {
			t.Errorf("%s: search: %v", spec, err)
			continue
		}
		// 1080p, then 720p, then the rest; 4K last: a 4K remux is the slowest test.
		rank := func(it Item) int {
			n := strings.ToLower(it.Filename)
			switch {
			case strings.Contains(n, "2160p"):
				return 3
			case strings.Contains(n, "1080p"):
				return 0
			case strings.Contains(n, "720p"):
				return 1
			}
			return 2
		}
		sort.SliceStable(items, func(i, j int) bool { return rank(items[i]) < rank(items[j]) })
		guids := map[string]bool{}
		for _, it := range items {
			guids[it.NZB] = true
		}
		t.Logf("%s: %d releases listed, %d distinct (total %d)", spec, len(items), len(guids), total)
		if len(guids) != len(items) || (total <= 1000 && len(items) != total) {
			t.Errorf("%s: paging lost or repeated releases", spec)
		}
		var filed Item
		for _, it := range items[:min(5, len(items))] {
			t0 := time.Now()
			err := s.Keep(ctx, it.ID())
			t.Logf("  file %s (%.2f GB): %v in %v", it.Filename, float64(it.Size)/(1<<30), err, time.Since(t0).Round(time.Millisecond))
			if err == nil {
				filed, _ = s.Item(it.ID())
				break
			}
		}
		if filed.Hash == "" {
			t.Logf("  %s: no release passed", spec)
			continue
		}
		rel, err := s.release(filed.ID())
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("  filed %s%s: %d bytes, %d volume(s), inner name %s", filed.Filename, filed.Ext, filed.Size, len(rel.Volumes), rel.Name)
		serve := s.Serve(filed.ID())
		for _, off := range []int64{0, filed.Size / 2, filed.Size - 1<<20} {
			var b bytes.Buffer
			t0 := time.Now()
			if err := serve(ctx, off, 1<<20, &b); err != nil {
				t.Errorf("  read at %d: %v", off, err)
				break
			}
			t.Logf("  1 MiB at %d in %v", off, time.Since(t0).Round(time.Millisecond))
			if off == 0 && !bytes.HasPrefix(b.Bytes(), []byte{0x1a, 0x45, 0xdf, 0xa3}) && string(b.Bytes()[4:8]) != "ftyp" {
				t.Errorf("  %s does not start like a video: % x", filed.Filename, b.Bytes()[:8])
			}
		}
		t0 := time.Now()
		if err := serve(ctx, filed.Size/3, 128<<20, io.Discard); err != nil {
			t.Errorf("  long read: %v", err)
			continue
		}
		t.Logf("  128 MiB: %.1f MB/s", float64(128<<20)/time.Since(t0).Seconds()/1e6)
	}
}
