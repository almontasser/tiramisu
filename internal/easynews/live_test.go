package easynews

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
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
