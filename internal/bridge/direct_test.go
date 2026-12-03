package bridge

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"tiramisu/internal/streamer"
)

// A release served outside the engine (Usenet) never touches it: its reads go to Direct, it
// counts one connection, and waking it activates nothing.
func TestDirectReleasesBypassTheEngine(t *testing.T) {
	const id = "ba1fd49d4ed434c7f3b759caf3224783ec22cbce"
	data := []byte("0123456789abcdef")
	failing := errors.New("no such article")
	old := Direct
	defer func() { Direct = old }()
	Direct = func(hash string) func(ctx context.Context, off, length int64, w io.Writer) error {
		switch hash {
		case id:
			return func(_ context.Context, off, length int64, w io.Writer) error {
				_, err := w.Write(data[off : off+length])
				return err
			}
		case "dead":
			return func(context.Context, int64, int64, io.Writer) error { return failing }
		}
		return nil
	}
	c := &NativeClient{} // no engine: any read that reached it would fail with ErrNotFound

	var buf bytes.Buffer
	if err := c.WriteStreamAs(context.Background(), id, 1, 4, 6, streamer.KindDemand, &buf); err != nil || buf.String() != "456789" {
		t.Fatalf("WriteStreamAs = %q, %v", buf.String(), err)
	}
	p := make([]byte, 5)
	if n, err := c.PrefetchBlock(id, 1, 10, p); err != nil || string(p[:n]) != "abcde" {
		t.Fatalf("PrefetchBlock = %q, %v", p[:n], err)
	}
	if _, err := c.PrefetchBlock("dead", 1, 0, p); err == nil {
		t.Fatal("a failing direct read succeeded")
	}
	if n := c.ActivePeers(id); n != 1 {
		t.Errorf("ActivePeers = %d; want 1", n)
	}
	if n := c.ActivePeers("0000000000000000000000000000000000000000"); n != 0 {
		t.Errorf("a torrent without an engine has %d peers", n)
	}
	if err := c.Wake(context.Background(), "magnet:?xt=urn:btih:"+id+"&dn=x", 0); err != nil {
		t.Errorf("Wake = %v", err)
	}
	if err := c.WriteStreamAs(context.Background(), "0000000000000000000000000000000000000000", 1, 0, 1, streamer.KindDemand, io.Discard); !errors.Is(err, ErrNotFound) {
		t.Errorf("a torrent read: %v; want ErrNotFound from the engine path", err)
	}
}
