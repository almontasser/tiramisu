package mediaserver

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// Each stub's item id is computed from its path on the server, asked in one request, and its
// video stream's size read; an item Jellyfin does not hold is left out.
func TestVideoSizes(t *testing.T) {
	root := "/data/library"
	ep := filepath.Join(root, "tv", "Show (2020)", "Season.01", "Show_S01E01_aaaaaaaa.mkv")
	other := filepath.Join(root, "tv", "Show (2020)", "Season.01", "Show_S01E02_bbbbbbbb.mkv")
	id := itemID(episodeClass, "/media/tv/Show (2020)/Season.01/Show_S01E01_aaaaaaaa.mkv")
	asked := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Library/VirtualFolders":
			fmt.Fprint(w, `[{"ItemId":"lib","Locations":["/media/tv"]}]`)
		case "/Items":
			asked = r.URL.Query().Get("ids")
			fmt.Fprintf(w, `{"Items":[{"Id":%q,"MediaStreams":[{"Type":"Audio"},{"Type":"Video","Width":1920,"Height":800}]}]}`, id)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	r := NewReporter("jellyfin", srv.URL, "k", root, log.New(io.Discard, "", 0))
	got, err := r.VideoSizes(context.Background(), []string{ep, other})
	if err != nil {
		t.Fatal(err)
	}
	if got[ep] != [2]int{1920, 800} || len(got) != 1 || len(strings.Split(asked, ",")) != 2 {
		t.Fatalf("sizes %v, asked %q", got, asked)
	}
}
