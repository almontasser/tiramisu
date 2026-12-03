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
