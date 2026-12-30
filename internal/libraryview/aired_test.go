package libraryview

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"tiramisu/internal/catalog/tmdb"
)

// A season TMDB numbers on from the one before ends at First-1+len, not at len: its episodes on
// disk are not "aired, not on disk".
func TestAiredAfterContinuedNumbering(t *testing.T) {
	answer := func(r *http.Request) string {
		switch {
		case strings.Contains(r.URL.Path, "/search/tv"):
			return `{"results":[{"id":7,"name":"Show","first_air_date":"1999-01-01"}]}`
		case strings.HasSuffix(r.URL.Path, "/season/2"):
			return `{"episodes":[{"episode_number":33,"air_date":"2001-01-01"},{"episode_number":34,"air_date":"2001-01-08"},
				{"episode_number":35,"air_date":"2001-01-15"},{"episode_number":36,"air_date":"2999-01-01"}]}`
		case strings.HasSuffix(r.URL.Path, "/tv/7"):
			return `{"id":7,"name":"Show","seasons":[{"season_number":2,"episode_count":4}]}`
		}
		return `{}`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, answer(r)) }))
	defer srv.Close()
	defer tmdb.SetBaseURLForTest(tmdb.SetBaseURLForTest(srv.URL))
	v := &View{tmdb: func() (*tmdb.Client, error) { return tmdb.NewClient("k"), nil }}
	v.d.Now = time.Now
	sd := &seriesData{Show: Show{Key: "Show (1999)", Name: "Show", Year: "1999",
		Seasons: []Season{{N: 2, First: 33, Episodes: []string{"ok", "ok"}}}}}
	got, err := v.airedAfter(context.Background(), sd)
	if err != nil || !reflect.DeepEqual(got, []string{"S02E35"}) {
		t.Fatalf("aired after S02E34: %v %v, want S02E35", got, err)
	}
}
