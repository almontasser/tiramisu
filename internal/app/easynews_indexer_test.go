package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"tiramisu/internal/easynews"
	"tiramisu/internal/newznab"
	"tiramisu/internal/usenet"
)

// The scripts' search lists NZBGeek's hits as kind "nzb", and a failed NZBGeek search leaves
// the answer a 200 with what the other sources found.
func TestEasynewsSearchListsIndexerHitsAndSurvivesItsFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if fail {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			if r.URL.Query().Get("t") != "search" || r.URL.Query().Get("q") != "Solaris 2002" || r.URL.Query().Get("cat") == "" {
				t.Errorf("query %s", r.URL.RawQuery)
			}
			fmt.Fprint(w, `<rss xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel><newznab:response offset="0" total="1"/>`+
				`<item><title>Solaris.2002.1080p.BluRay.x265-iVy</title><newznab:attr name="guid" value="abc"/><newznab:attr name="size" value="1831765293"/></item></channel></rss>`)
		}))
		sv, err := easynews.Start(t.TempDir(), nil, newznab.New(srv.URL, "KEY", srv.Client()), usenet.Servers{&usenet.Server{Addr: "unused:563"}})
		if err != nil {
			t.Fatal(err)
		}
		old := easynews.Active
		easynews.Active = sv
		rec := httptest.NewRecorder()
		easynewsSearch(rec, httptest.NewRequest(http.MethodGet, "/api/easynews/search?q=Solaris+2002", nil))
		easynews.Active = old
		srv.Close()
		var got struct{ Hits []easynewsHit }
		if err := json.NewDecoder(rec.Body).Decode(&got); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("fail=%v: %d %v", fail, rec.Code, err)
		}
		switch {
		case fail && len(got.Hits) != 0:
			t.Fatalf("hits %+v from a failed search", got.Hits)
		case !fail && (len(got.Hits) != 1 || got.Hits[0].Kind != "nzb" || got.Hits[0].Name != "Solaris.2002.1080p.BluRay.x265-iVy" || got.Hits[0].Size != 1831765293):
			t.Fatalf("hits %+v", got.Hits)
		}
	}
}

// With an id the bridge's search asks NZBGeek by that id first and marks its hits by_id; the
// name search runs only when the id finds nothing.
func TestEasynewsSearchAsksTheIndexerByIDFirst(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		idHits      bool
		want        []string // the indexer queries, in order
		byID        bool
	}{
		{"film", "q=Solaris+2002&imdb=tt0307479", true, []string{"movie imdbid=0307479"}, true},
		{"season", "q=Show+S02&tvdb=99&season=2", true, []string{"tvsearch tvdbid=99 season=2"}, true},
		{"id finds nothing", "q=Solaris+2002&imdb=tt0307479", false, []string{"movie imdbid=0307479", "search q=Solaris 2002"}, false},
		{"no id", "q=Solaris+2002", true, []string{"search q=Solaris 2002"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				v := r.URL.Query()
				q := v.Get("t")
				for _, k := range []string{"imdbid", "tvdbid", "season", "q"} {
					if v.Get(k) != "" {
						q += " " + k + "=" + v.Get(k)
					}
				}
				asked = append(asked, q)
				body := `<rss xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel><newznab:response offset="0" total="0"/></channel></rss>`
				if tc.idHits || v.Get("t") == "search" {
					body = `<rss xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel><newznab:response offset="0" total="1"/>` +
						`<item><title>Release.1080p.WEB.h264-GRP</title><newznab:attr name="guid" value="` + v.Get("t") + `"/><newznab:attr name="size" value="2000000000"/></item></channel></rss>`
				}
				fmt.Fprint(w, body)
			}))
			defer srv.Close()
			sv, err := easynews.Start(t.TempDir(), nil, newznab.New(srv.URL, "KEY", srv.Client()), usenet.Servers{&usenet.Server{Addr: "unused:563"}})
			if err != nil {
				t.Fatal(err)
			}
			old := easynews.Active
			easynews.Active = sv
			defer func() { easynews.Active = old }()
			rec := httptest.NewRecorder()
			easynewsSearch(rec, httptest.NewRequest(http.MethodGet, "/api/easynews/search?"+tc.query, nil))
			var got struct{ Hits []easynewsHit }
			if err := json.NewDecoder(rec.Body).Decode(&got); rec.Code != http.StatusOK || err != nil {
				t.Fatalf("%d %v", rec.Code, err)
			}
			if fmt.Sprint(asked) != fmt.Sprint(tc.want) {
				t.Errorf("asked %q, want %q", asked, tc.want)
			}
			if len(got.Hits) != 1 || got.Hits[0].ByID != tc.byID {
				t.Errorf("hits %+v, want one with by_id=%v", got.Hits, tc.byID)
			}
		})
	}
}
