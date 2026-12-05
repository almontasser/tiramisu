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

// Each stub is joined to its item through ids= (a private film is asked for by id, never
// found in a listing); its audio tracks, the film's original language and the episode's series
// come back. An item with no audio stream yet is left out.
func TestAudioTracks(t *testing.T) {
	root := "/data/library"
	film := filepath.Join(root, "movies", "Film_2020_1080p_aaaaaaaa.mkv")
	ep := filepath.Join(root, "tv", "Show (2020)", "Season.01", "Show_S01E01_bbbbbbbb.mkv")
	silent := filepath.Join(root, "tv", "Show (2020)", "Season.01", "Show_S01E02_cccccccc.mkv")
	filmID := itemID(movieClass, "/media/movies/Film_2020_1080p_aaaaaaaa.mkv")
	epID := itemID(episodeClass, "/media/tv/Show (2020)/Season.01/Show_S01E01_bbbbbbbb.mkv")
	silentID := itemID(episodeClass, "/media/tv/Show (2020)/Season.01/Show_S01E02_cccccccc.mkv")
	asked := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Library/VirtualFolders":
			fmt.Fprint(w, `[{"ItemId":"m","Locations":["/media/movies"]},{"ItemId":"t","Locations":["/media/tv"]}]`)
		case "/Items":
			asked = r.URL.Query().Get("ids")
			fmt.Fprintf(w, `{"Items":[
				{"Id":%q,"OriginalLanguage":"en","MediaStreams":[{"Type":"Video"},{"Type":"Audio","Language":"pol","Title":"Lektor"}]},
				{"Id":%q,"SeriesId":"s1","MediaStreams":[{"Type":"Audio","Language":"eng"},{"Type":"Audio"},{"Type":"Subtitle","Language":"ara"}]},
				{"Id":%q,"SeriesId":"s1","MediaStreams":[{"Type":"Video"}]}]}`, filmID, epID, silentID)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	r := NewReporter("jellyfin", srv.URL, "k", root, log.New(io.Discard, "", 0))
	got, err := r.AudioTracks(context.Background(), []string{film, ep, silent})
	if err != nil {
		t.Fatal(err)
	}
	if len(strings.Split(asked, ",")) != 3 || len(got) != 2 {
		t.Fatalf("asked %q, got %+v", asked, got)
	}
	if f := got[film]; f.OriginalLanguage != "en" || len(f.Tracks) != 1 || f.Tracks[0] != (AudioTrack{"pol", "Lektor"}) {
		t.Errorf("film %+v", f)
	}
	if e := got[ep]; e.SeriesID != "s1" || len(e.Tracks) != 2 || e.Tracks[0].Language != "eng" || e.Tracks[1].Language != "" {
		t.Errorf("episode %+v", e)
	}
}

// Each series' original language by folder, private series included.
func TestSeriesLanguages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("Tags") == "jf-private" {
			fmt.Fprint(w, `{"Items":[{"Path":"/media/tv/Hidden (2021)","OriginalLanguage":"ko"}]}`)
			return
		}
		fmt.Fprint(w, `{"Items":[{"Path":"/media/anime/Doraemon (1979)/","OriginalLanguage":"ja"},{"Path":"/media/tv/None (2020)"}]}`)
	}))
	defer srv.Close()
	r := NewReporter("jellyfin", srv.URL, "k", "/data", log.New(io.Discard, "", 0))
	got, err := r.SeriesLanguages(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["Doraemon (1979)"] != "ja" || got["Hidden (2021)"] != "ko" {
		t.Errorf("languages %v", got)
	}
}
