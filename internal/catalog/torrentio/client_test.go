package torrentio

import (
	"context"
	"errors"
	"testing"
)

// An empty base URL is Torrentio off: the client sends nothing, not a request to "/stream/...".
func TestEmptyBaseURLIsOff(t *testing.T) {
	c := NewClient("", "cfg")
	if c.On() {
		t.Fatal("a client without a base URL reads as on")
	}
	if _, err := c.FetchMovieStreams(context.Background(), "tt1"); !errors.Is(err, ErrOff) {
		t.Errorf("movie fetch: want ErrOff, got %v", err)
	}
	if _, err := c.FetchEpisodeStreams(context.Background(), "tt1", 1, 1); !errors.Is(err, ErrOff) {
		t.Errorf("episode fetch: want ErrOff, got %v", err)
	}
	var nilClient *Client
	if nilClient.On() {
		t.Error("a nil client reads as on")
	}
}
