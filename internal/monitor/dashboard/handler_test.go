package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"tiramisu/internal/monitor/collector"
	"tiramisu/internal/usenet"
)

// /api/usenet answers the panel's fields and never a login.
func TestUsenetJSON(t *testing.T) {
	ss := usenet.Servers{
		usenet.NewServer("secure.news.example.com:563", "alice-user", "s3cret-pass", 60),
		usenet.NewServer("nzb.example.net:443", "bob-user", "other-pass", 30),
	}
	st := usenet.NewStats(ss)
	_, _, done := st.Track(context.Background(), "abc", "Film.2024.1080p.mkv", io.Discard)
	done(nil)
	_, _, done = st.Track(context.Background(), "def", "Show.S01E01.mkv", io.Discard)
	done(errors.New("usenet secure.news.example.com:563: BODY: 500 what"))

	c := collector.New(nil, "", "", "", "", "", 0, 0, "")
	c.SetUsenet(st, func() (int, int) { return 12, 3 })
	w := httptest.NewRecorder()
	New(c, "").Usenet(w, httptest.NewRequest("GET", "/api/usenet", nil))

	body := w.Body.String()
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("content type %q", ct)
	}
	for _, secret := range []string{"alice-user", "s3cret-pass", "bob-user", "other-pass"} {
		if strings.Contains(body, secret) {
			t.Errorf("the answer carries %q: %s", secret, body)
		}
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for k := range got {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	want := []string{"active", "enabled", "failures", "rate_bps", "releases_filed", "releases_parked", "servers", "today_bytes", "total_bytes"}
	if !slices.Equal(keys, want) {
		t.Errorf("keys %v; want %v", keys, want)
	}
	var s struct {
		Enabled bool `json:"enabled"`
		Servers []map[string]any
		Active  []map[string]any
		Failure []map[string]any `json:"failures"`
		Filed   int              `json:"releases_filed"`
	}
	json.Unmarshal([]byte(body), &s)
	if !s.Enabled || len(s.Servers) != 2 || s.Filed != 12 {
		t.Fatalf("answer %s", body)
	}
	if srv := s.Servers[0]; srv["host"] != "secure.news.example.com" || srv["limit"] != 60.0 || srv["in_use"] != 0.0 || srv["errors"] != 0.0 || len(srv) != 4 {
		t.Errorf("server %v", srv)
	}
	if len(s.Active) != 2 {
		t.Fatalf("active %v", s.Active)
	}
	for _, k := range []string{"id", "name", "rate_bps", "connections", "started", "last"} {
		if _, ok := s.Active[0][k]; !ok {
			t.Errorf("an active read lacks %s: %v", k, s.Active[0])
		}
	}
	if len(s.Failure) != 1 || s.Failure[0]["name"] != "Show.S01E01.mkv" || s.Failure[0]["reason"] != "server error" || s.Failure[0]["time"] == nil || s.Failure[0]["error"] == nil {
		t.Errorf("failures %v", s.Failure)
	}
}
