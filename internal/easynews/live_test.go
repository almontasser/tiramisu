package easynews

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"tiramisu/internal/usenet"
)

// TestLive runs against Easynews itself: EASYNEWS_LIVE=1 plus the login. It searches, checks
// a film, reads its head, middle and tail twice each and times a long read.
func TestLive(t *testing.T) {
	if os.Getenv("EASYNEWS_LIVE") != "1" {
		t.Skip("EASYNEWS_LIVE=1 and the login run it")
	}
	c := ClientFromEnv()
	if c == nil {
		t.Fatal("EASYNEWS_USERNAME and EASYNEWS_PASSWORD are not set")
	}
	ctx := context.Background()
	items, err := c.Search(ctx, "The Holdovers 2023")
	if err != nil {
		t.Fatal(err)
	}
	var it Item
	for _, x := range items {
		if strings.Contains(x.Filename, "LAMA") {
			it = x
		}
	}
	if it.Hash == "" {
		t.Fatalf("no LAMA post among %d hits", len(items))
	}
	t.Logf("%d hits; %s, %d bytes, id %s", len(items), it.Name(), it.Size, it.ID())
	t0 := time.Now()
	if err := c.Check(ctx, it); err != nil {
		t.Fatal(err)
	}
	t.Logf("check %v", time.Since(t0).Round(time.Millisecond))

	read := func(off, n int64) []byte {
		var buf bytes.Buffer
		t0 := time.Now()
		if err := c.Copy(ctx, it, off, n, &buf); err != nil {
			t.Fatalf("Copy(%d, %d): %v", off, n, err)
		}
		t.Logf("read %d MiB at %d in %v", n>>20, off, time.Since(t0).Round(time.Millisecond))
		return buf.Bytes()
	}
	for _, off := range []int64{0, it.Size / 2, it.Size - 1<<20} {
		a, b := read(off, 1<<20), read(off, 1<<20)
		if len(a) != 1<<20 || sha256.Sum256(a) != sha256.Sum256(b) {
			t.Fatalf("at %d: %d bytes, the second read differs: %v", off, len(a), sha256.Sum256(a) != sha256.Sum256(b))
		}
	}
	if tail := read(it.Size-100, -1); len(tail) != 100 {
		t.Fatalf("tail to the end: %d bytes, want 100", len(tail))
	}

	link, _ := c.links.Load(it.Hash)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, link.(string), nil)
	req.Header.Set("Range", "bytes=0-0")
	if resp, err := c.hc.Do(req); err == nil {
		resp.Body.Close()
		t.Logf("download server speaks %s", resp.Proto)
	}

	t0 = time.Now()
	if err := c.Copy(ctx, it, it.Size/3, 128<<20, io.Discard); err != nil {
		t.Fatal(err)
	}
	t.Logf("one stream, 128 MiB: %.1f MB/s", float64(128<<20)/time.Since(t0).Seconds()/1e6)

	t0 = time.Now()
	var wg sync.WaitGroup
	for i := range int64(4) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := c.Copy(ctx, it, it.Size/4+i*(32<<20), 32<<20, io.Discard); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	t.Logf("four streams, 32 MiB each: %.1f MB/s", float64(128<<20)/time.Since(t0).Seconds()/1e6)
}

// TestLiveSet files a RAR set over NNTP and checks its bytes against Easynews' own copy of
// the volumes: EASYNEWS_LIVE=1, the Easynews login, USENET_SERVER_1.. and EASYNEWS_SET_QUERY.
func TestLiveSet(t *testing.T) {
	if os.Getenv("EASYNEWS_LIVE") != "1" || os.Getenv("EASYNEWS_SET_QUERY") == "" {
		t.Skip("EASYNEWS_LIVE=1, the logins and EASYNEWS_SET_QUERY run it")
	}
	ctx := context.Background()
	s, err := Start(t.TempDir(), ClientFromEnv(), nil, usenet.ServersFromEnv())
	if err != nil || !s.CanSearchSets() {
		t.Fatalf("start: %v, sets %v", err, s.CanSearchSets())
	}
	sets, err := s.SearchSets(ctx, os.Getenv("EASYNEWS_SET_QUERY"))
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(sets, func(i, j int) bool { return sets[i].Size < sets[j].Size })
	t.Logf("%d whole sets", len(sets))
	var filed Item
	for _, it := range sets {
		if it.Size < 500<<20 {
			continue
		}
		t0 := time.Now()
		err := s.Keep(ctx, it.ID())
		t.Logf("file %s (%d vols, %.2f GB): %v in %v", it.Filename, len(it.Vols), float64(it.Size)/(1<<30), err, time.Since(t0).Round(time.Millisecond))
		if err == nil {
			filed, _ = s.Item(it.ID())
			break
		}
	}
	if filed.Hash == "" {
		t.Skip("no set passed its checks")
	}
	rel, err := s.release(filed.ID())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("filed %s%s, %d bytes, %d extents", filed.Filename, filed.Ext, filed.Size, len(rel.Extents))
	serve := s.Serve(filed.ID())
	// The same bytes from Easynews' HTTPS copy of the volume that holds them.
	direct := func(off int64, n int) []byte {
		var start int64
		for _, e := range rel.Extents {
			if off < start+e.Length {
				v := filed.Vols[e.Volume]
				post := Item{Hash: v.Hash, Filename: v.Filename, Ext: v.Ext, Size: v.Size, DownURL: membersURL + "/dl", Farm: "auto", Port: "443"}
				var b bytes.Buffer
				if err := s.c.Copy(ctx, post, e.Offset+(off-start), int64(min(int64(n), start+e.Length-off)), &b); err != nil {
					t.Fatalf("https copy of %s: %v", v.Filename+v.Ext, err)
				}
				return b.Bytes()
			}
			start += e.Length
		}
		return nil
	}
	for _, off := range []int64{0, filed.Size / 2, filed.Size - 1<<20} {
		var b bytes.Buffer
		t0 := time.Now()
		if err := serve(ctx, off, 1<<20, &b); err != nil {
			t.Fatalf("nntp read at %d: %v", off, err)
		}
		want := direct(off, 1<<20)
		t.Logf("1 MiB at %d over NNTP in %v, matches HTTPS: %v", off, time.Since(t0).Round(time.Millisecond), bytes.Equal(b.Bytes()[:len(want)], want))
		if !bytes.Equal(b.Bytes()[:len(want)], want) {
			t.Fatalf("bytes at %d differ", off)
		}
	}
	t0 := time.Now()
	if err := serve(ctx, filed.Size/3, 256<<20, io.Discard); err != nil {
		t.Fatal(err)
	}
	t.Logf("256 MiB over NNTP: %.1f MB/s", float64(256<<20)/time.Since(t0).Seconds()/1e6)
}
