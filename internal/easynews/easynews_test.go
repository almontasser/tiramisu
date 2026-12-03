package easynews

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseSearchKeepsPlayableVideoOnly(t *testing.T) {
	body := `{"downURL":"https://members.easynews.com/dl","dlFarm":"auto","dlPort":443,"data":[
		{"0":"aa","10":"Film.2024.1080p","11":".mkv","rawSize":5000,"type":"VIDEO"},
		{"0":"aa","10":"Film.2024.1080p","11":".mkv","rawSize":5000,"type":"VIDEO"},
		{"0":"bb","10":"Film.2024.1080p","11":"mp4","rawSize":5000},
		{"0":"cc","10":"Film.2024.1080p","11":".rar","rawSize":5000,"type":"VIDEO"},
		{"0":"dd","10":"Film.2024.1080p","11":".mkv","rawSize":5000,"passwd":true},
		{"0":"ee","10":"Film.2024.1080p","11":".mkv","rawSize":5000,"virus":true},
		{"0":"ff","10":"Film.2024.1080p","11":".mkv","rawSize":0},
		{"0":"gg","10":"film.2024.1080p.web.h264-grp-sample","11":".mkv","rawSize":5000},
		{"0":"hh","10":"Film.2024.1080p.WEB","11":".mkv","rawSize":5000,"runtime":61}
	]}`
	items, err := parseSearch(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].Hash != "aa" || items[1].Hash != "bb" || items[1].Ext != ".mp4" {
		t.Fatalf("items = %+v", items)
	}
	if got, want := items[0].url(), "https://members.easynews.com/dl/auto/443/aa.mkv/Film.2024.1080p.mkv"; got != want {
		t.Fatalf("url = %s, want %s", got, want)
	}
	if id := items[0].ID(); len(id) != 40 || id == items[1].ID() {
		t.Fatalf("id = %s", id)
	}
}

// rangeServer serves data honouring Range, or ignoring it when ignore is set.
func rangeServer(data []byte, ignore bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ignore {
			w.Write(data)
			return
		}
		var a, b int
		fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &a, &b)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", a, b, len(data)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(data[a : b+1])
	}))
}

func TestCopyServesExactlyTheRange(t *testing.T) {
	data := []byte("0123456789")
	srv := rangeServer(data, false)
	defer srv.Close()
	c := &Client{hc: srv.Client()}
	it := Item{Hash: "h", Filename: "f", Ext: ".mkv", Size: int64(len(data)), DownURL: srv.URL, Farm: "x", Port: "1"}
	for _, tc := range []struct {
		off, length int64
		want        string
	}{{0, 3, "012"}, {4, -1, "456789"}, {8, 10, "89"}, {10, 5, ""}} {
		var buf bytes.Buffer
		if err := c.Copy(context.Background(), it, tc.off, tc.length, &buf); err != nil || buf.String() != tc.want {
			t.Fatalf("Copy(%d, %d) = %q, %v; want %q", tc.off, tc.length, buf.String(), err, tc.want)
		}
	}
}

func TestCopyRefusesAServerThatIgnoresTheRange(t *testing.T) {
	srv := rangeServer([]byte("0123456789"), true)
	defer srv.Close()
	c := &Client{hc: srv.Client()}
	it := Item{Hash: "h", Filename: "f", Ext: ".mkv", Size: 10, DownURL: srv.URL, Farm: "x", Port: "1"}
	var buf bytes.Buffer
	if err := c.Copy(context.Background(), it, 4, 2, &buf); err == nil || buf.Len() != 0 {
		t.Fatalf("Copy past byte 0 on a 200 = %q, %v; want an error and no bytes", buf.String(), err)
	}
}

func TestFiledItemsSurviveARestartWithoutCredentials(t *testing.T) {
	data := []byte("0123456789")
	srv := rangeServer(data, false)
	defer srv.Close()
	dir := t.TempDir()
	s, err := Start(dir, &Client{hc: srv.Client()}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	it := Item{Hash: "aa", Filename: "Film", Ext: ".mkv", Size: int64(len(data)), DownURL: srv.URL, Farm: "x", Port: "1"}
	wrong := it
	wrong.Hash, wrong.Size = "bb", 11
	s.seen[it.ID()], s.seen[wrong.ID()] = it, wrong
	if err := s.Keep(context.Background(), wrong.ID()); err == nil || s.Kept(wrong.ID()) {
		t.Fatalf("a post whose server reports another size must not be filed: %v", err)
	}
	if err := s.Keep(context.Background(), it.ID()); err != nil {
		t.Fatal(err)
	}
	s2, err := Start(dir, nil, nil, nil)
	if err != nil || !s2.Kept(it.ID()) || s2.CanSearch() {
		t.Fatalf("restart: kept=%v canSearch=%v err=%v", s2.Kept(it.ID()), s2.CanSearch(), err)
	}
	if serve := s2.Serve(it.ID()); serve == nil || serve(context.Background(), 0, 1, &bytes.Buffer{}) != ErrNoCredentials {
		t.Fatal("a filed item without credentials must fail its reads, not vanish")
	}
	if err := s2.Drop(it.ID()); err != nil || s2.Kept(it.ID()) {
		t.Fatalf("drop: %v", err)
	}
	var nilService *Service
	if nilService.Serve(it.ID()) != nil || nilService.Kept(it.ID()) || len(nilService.Filed()) != 0 {
		t.Fatal("a nil service must answer as no Easynews")
	}
}

// The members URL redirects to a download server; the link is reused, and a stale one is
// dropped for a fresh redirect without serving a byte from it.
func TestCopyReusesTheDownloadLinkAndRecoversFromAStaleOne(t *testing.T) {
	data := []byte("0123456789")
	members, stale := 0, false
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/cdn/") {
			if stale {
				http.Error(w, "gone", http.StatusForbidden)
				return
			}
			var a, b int
			fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &a, &b)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", a, b, len(data)))
			w.WriteHeader(http.StatusPartialContent)
			w.Write(data[a : b+1])
			return
		}
		if _, _, ok := r.BasicAuth(); !ok {
			http.Error(w, "login", http.StatusUnauthorized)
			return
		}
		members++
		stale = false
		http.Redirect(w, r, srv.URL+"/cdn"+r.URL.Path, http.StatusFound)
	}))
	defer srv.Close()
	c := &Client{user: "u", pass: "p", hc: srv.Client()}
	it := Item{Hash: "h", Filename: "f", Ext: ".mkv", Size: int64(len(data)), DownURL: srv.URL, Farm: "x", Port: "1"}
	read := func(off, n int64) string {
		var buf bytes.Buffer
		if err := c.Copy(context.Background(), it, off, n, &buf); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	if read(0, 2) != "01" || read(5, 2) != "56" || members != 1 {
		t.Fatalf("members asked %d times, want 1", members)
	}
	stale = true
	if got := read(7, 3); got != "789" || members != 2 {
		t.Fatalf("after a stale link: %q, members asked %d times", got, members)
	}
}

// A set is offered only when the page lists it whole; a gap, a set cut at a full volume and a
// disc image are left out.
func TestSetItemsKeepWholeSets(t *testing.T) {
	row := func(hash, name, ext string, size int64) searchRow {
		return searchRow{Hash: hash, Filename: name, Ext: ext, RawSize: size, Type: "ARCHIVE", Sig: "s" + hash}
	}
	pg := &searchPage{Rows: []searchRow{
		row("a1", "film.2024.1080p-grp", ".rar", 100), row("a2", "film.2024.1080p-grp", ".r00", 100), row("a3", "film.2024.1080p-grp", ".r01", 40),
		row("b1", "show.s01e02.1080p-grp.part01", ".rar", 100), row("b2", "show.s01e02.1080p-grp.part02", ".rar", 30),
		row("c1", "gap.2024-grp", ".rar", 100), row("c3", "gap.2024-grp", ".r01", 40), // .r00 missing
		row("d1", "cut.2024-grp", ".rar", 100), row("d2", "cut.2024-grp", ".r00", 100), // last is full: maybe more
		row("e1", "dune.2024.complete.uhd.bluray-grp", ".rar", 100), row("e2", "dune.2024.complete.uhd.bluray-grp", ".r00", 10),
		row("f1", "single.2024-grp", ".rar", 100),
	}}
	got := map[string]Item{}
	for _, it := range setItems(pg) {
		got[it.Filename] = it
	}
	if len(got) != 3 {
		t.Fatalf("sets: %v", got)
	}
	film := got["film.2024.1080p-grp"]
	if film.Kind != KindSet || film.Hash != "a1" || film.Size != 240 || len(film.Vols) != 3 || film.Vols[2].Ext != ".r01" || film.Vols[0].Sig != "sa1" {
		t.Fatalf("film set: %+v", film)
	}
	if show := got["show.s01e02.1080p-grp"]; len(show.Vols) != 2 || show.Vols[1].Hash != "b2" {
		t.Fatalf("new-style set: %+v", show)
	}
	if film.ID() == (Item{Hash: "a1"}).ID() {
		t.Fatal("a set and a post with the same hash must not share an id")
	}
}

// A rate is the average of the last full seconds; the second in progress waits.
func TestRateAveragesFullSeconds(t *testing.T) {
	var r rate
	r.add(100, 300)
	r.add(101, 600)
	r.add(102, 900)
	r.add(103, 5000) // in progress
	if got := r.perSec(103); got != 600 {
		t.Fatalf("rate at 103 = %v, want 600", got)
	}
	if got := r.perSec(110); got != 0 {
		t.Fatalf("rate long after = %v, want 0", got)
	}
}

// What a release reads shows on the dashboard with its sources, named by host.
func TestActivityListsAReleaseAndItsSources(t *testing.T) {
	s, err := Start(t.TempDir(), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	it := Item{Kind: KindSet, Hash: "aa", Filename: "Film.2024.1080p-GRP", Ext: ".mkv", Size: 1000}
	id := it.ID()
	s.kept[id] = it
	s.meter.served(id, 300)
	s.meter.fetched(id, "news.example.com:563", 310)
	s.meter.fetched(id, easynewsSource, 5)
	got := s.Activity()
	if len(got) != 1 || got[0].Title != "Film.2024.1080p-GRP.mkv" || got[0].BytesRead != 300 || len(got[0].Sources) != 2 {
		t.Fatalf("activity: %+v", got)
	}
	hosts := map[string]string{}
	for _, src := range got[0].Sources {
		hosts[src.Host] = src.Kind
	}
	if hosts["news.example.com"] != "nntp" || hosts[easynewsSource] != "https" {
		t.Fatalf("sources: %+v", got[0].Sources)
	}
	var none *Service
	if none.Activity() != nil {
		t.Fatal("a nil service has no activity")
	}
}
