package newznab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// page is an answer of n items, from offset, of total.
func page(offset, n, total int) string {
	var b strings.Builder
	fmt.Fprintf(&b, `<?xml version="1.0"?><rss xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel>`+
		`<newznab:response offset="%d" total="%d"/>`, offset, total)
	for i := range n {
		fmt.Fprintf(&b, `<item><title>Show.S01E%02d.1080p.WEB.x264-GRP</title><pubDate>Mon, 02 Jan 2006 15:04:05 -0700</pubDate>`+
			`<enclosure length="1000"/><newznab:attr name="guid" value="g%d"/><newznab:attr name="size" value="%d"/>`+
			`<newznab:attr name="category" value="5040"/></item>`, offset+i+1, offset+i, 2000+offset+i)
	}
	b.WriteString(`</channel></rss>`)
	return b.String()
}

// fast removes the pacing for a test and puts it back after.
func fast(t *testing.T) {
	old := minInterval
	minInterval = 0
	t.Cleanup(func() { minInterval = old })
}

func TestSearchAllPagesUntilTheTotal(t *testing.T) {
	fast(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Query().Get("tvdbid") != "269641" || r.URL.Query().Get("season") != "5" || r.URL.Query().Get("limit") != "100" {
			t.Errorf("query %s", r.URL.RawQuery)
		}
		off, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		fmt.Fprint(w, page(off, min(100, 250-off), 250))
	}))
	defer srv.Close()
	c := New(srv.URL, "KEY", srv.Client())
	res, total, err := c.SearchAll(context.Background(), Query{Type: "tvsearch", TVDB: 269641, Season: 5})
	if err != nil || len(res) != 250 || total != 250 || calls.Load() != 3 {
		t.Fatalf("%d results of %d in %d calls: %v", len(res), total, calls.Load(), err)
	}
	if r := res[249]; r.GUID != "g249" || r.Size != 2249 || r.Categories[0] != 5040 || r.Posted.IsZero() {
		t.Fatalf("last result %+v", r)
	}
}

func TestSearchAllStopsAtAThousand(t *testing.T) {
	fast(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		off, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		fmt.Fprint(w, page(off, 100, 5000))
	}))
	defer srv.Close()
	res, total, err := New(srv.URL, "KEY", srv.Client()).SearchAll(context.Background(), Query{Type: "search", Q: "x"})
	if err != nil || len(res) != 1000 || total != 5000 || calls.Load() != 10 {
		t.Fatalf("%d results of %d in %d calls: %v", len(res), total, calls.Load(), err)
	}
}

func TestErrorsNeverCarryTheKey(t *testing.T) {
	fast(t)
	c := New("http://127.0.0.1:1/api", "SECRETKEY", &http.Client{Timeout: time.Second})
	_, err := c.Search(context.Background(), Query{Type: "search", Q: "x"})
	if err == nil || strings.Contains(err.Error(), "SECRETKEY") || !strings.Contains(err.Error(), "<key>") {
		t.Fatalf("error %v", err)
	}
}

// clock is a client whose time the test moves, started long enough ago to be past the grace.
func clock(c *Client, past time.Duration) *time.Time {
	now := time.Now()
	c.started = now.Add(-past)
	c.now = func() time.Time { return now }
	return &now
}

func TestBackOffClimbsAndStepsDownAsSonarrDoes(t *testing.T) {
	fast(t)
	fail := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, page(0, 1, 1))
	}))
	defer srv.Close()
	c := New(srv.URL, "KEY", srv.Client())
	now := clock(c, time.Hour)
	ctx := context.Background()
	for i, want := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute} {
		if _, err := c.Search(ctx, Query{Type: "search", Q: "x"}); err == nil {
			t.Fatal("no error")
		}
		if got := c.restTill.Sub(*now); got != want {
			t.Fatalf("failure %d rests %v, want %v", i+1, got, want)
		}
		if _, err := c.Search(ctx, Query{Type: "search", Q: "x"}); !errors.Is(err, ErrDisabled) {
			t.Fatalf("resting: %v", err)
		}
		*now = c.restTill
	}
	fail = false
	if _, err := c.Search(ctx, Query{Type: "search", Q: "x"}); err != nil || c.level != 2 || !c.restTill.IsZero() {
		t.Fatalf("success: %v, level %d, rest till %v", err, c.level, c.restTill)
	}
}

func TestStartupGraceCapsTheRest(t *testing.T) {
	c := New("http://unused", "KEY", nil)
	now := clock(c, time.Minute)
	for range 5 {
		c.failed(0, true)
	}
	if c.level != 1 || c.restTill.Sub(*now) != time.Minute {
		t.Fatalf("level %d, rest %v", c.level, c.restTill.Sub(*now))
	}
	c.failed(2*time.Hour, true) // a limit the indexer named still holds
	if c.restTill.Sub(*now) != 3*time.Hour {
		t.Fatalf("rest %v, want 3h", c.restTill.Sub(*now))
	}
}

func TestRequestLimitRestsAnHourOrRetryAfter(t *testing.T) {
	fast(t)
	for _, tc := range []struct {
		name string
		h    http.HandlerFunc
		want time.Duration
	}{
		{"429 without Retry-After", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTooManyRequests) }, time.Hour},
		{"429 with Retry-After", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "7200")
			w.WriteHeader(http.StatusTooManyRequests)
		}, 3 * time.Hour},
		{"error 500 Request limit reached", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `<?xml version="1.0"?><error code="500" description="Request limit reached (100/100)"/>`)
		}, time.Hour},
		{"error 100", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `<?xml version="1.0"?><error code="100" description="Incorrect user credentials"/>`)
		}, time.Minute},
	} {
		srv := httptest.NewServer(tc.h)
		c := New(srv.URL, "KEY", srv.Client())
		now := clock(c, time.Hour)
		_, err := c.Search(context.Background(), Query{Type: "search", Q: "x"})
		srv.Close()
		if err == nil || c.restTill.Sub(*now) != tc.want {
			t.Errorf("%s: %v, rests %v, want %v", tc.name, err, c.restTill.Sub(*now), tc.want)
		}
	}
}

func TestNZBRetriesServerErrorsAndSparesTheIndexerAGoneRelease(t *testing.T) {
	fast(t)
	oldBase := grabRetryBase
	grabRetryBase = time.Millisecond
	t.Cleanup(func() { grabRetryBase = oldBase })
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("id") {
		case "flaky":
			if calls.Add(1) < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `<?xml version="1.0"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb"></nzb>`)
		case "gone":
			w.WriteHeader(http.StatusNotFound)
		case "bad":
			fmt.Fprint(w, `<?xml version="1.0"?><error code="300" description="No such item"/>`)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "KEY", srv.Client())
	clock(c, time.Hour)
	if _, err := c.NZB(context.Background(), "flaky"); err != nil || calls.Load() != 3 {
		t.Fatalf("flaky: %v after %d calls", err, calls.Load())
	}
	if c.level != 0 {
		t.Fatalf("level %d after the retries succeeded", c.level)
	}
	if _, err := c.NZB(context.Background(), "gone"); !errors.Is(err, ErrGone) || c.level != 0 {
		t.Fatalf("gone: %v, level %d", err, c.level)
	}
	if _, err := c.NZB(context.Background(), "bad"); err == nil || c.level != 0 {
		t.Fatalf("bad: %v, level %d", err, c.level)
	}
}

func TestRequestsWaitTheirTurn(t *testing.T) {
	old := minInterval
	minInterval = 50 * time.Millisecond
	t.Cleanup(func() { minInterval = old })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, page(0, 1, 1)) }))
	defer srv.Close()
	c := New(srv.URL, "KEY", srv.Client())
	t0 := time.Now()
	for range 3 {
		if _, err := c.Search(context.Background(), Query{Type: "search", Q: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	if d := time.Since(t0); d < 100*time.Millisecond {
		t.Fatalf("three requests in %v", d)
	}
}
