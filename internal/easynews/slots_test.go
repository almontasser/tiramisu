package easynews

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Searches from every caller share the account's two slots: a third waits.
func TestSearchesHoldTwoSlots(t *testing.T) {
	var inFlight, most atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inFlight.Add(1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
		inFlight.Add(-1)
		w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()
	defer SetMembersURLForTest(SetMembersURLForTest(srv.URL))
	c := &Client{hc: srv.Client()}
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.Search(context.Background(), "film"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := most.Load(); got != searchSlots {
		t.Errorf("searches in flight: most %d, want %d", got, searchSlots)
	}
}

// An empty answer, what Easynews gives past its cap, is asked again once.
func TestEmptyAnswerIsAskedAgainOnce(t *testing.T) {
	var calls atomic.Int32
	var alwaysEmpty atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 || alwaysEmpty.Load() {
			return // 200 with no body
		}
		w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()
	defer SetMembersURLForTest(SetMembersURLForTest(srv.URL))
	c := &Client{hc: srv.Client()}
	if _, err := c.Search(context.Background(), "film"); err != nil {
		t.Fatalf("the second answer should stand: %v", err)
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("want 2 requests, got %d", n)
	}

	alwaysEmpty.Store(true)
	calls.Store(0)
	if _, err := c.Search(context.Background(), "film"); err == nil {
		t.Error("two empty answers must fail the search")
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("want exactly one retry, got %d requests", n)
	}
}
