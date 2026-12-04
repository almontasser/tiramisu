package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tiramisu/internal/usenet"
	"tiramisu/internal/usenetstore"
)

func TestShortQuery(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		// The sample's post 317: the full name finds nothing, "-SiGMA" reading as "not SiGMA".
		{"3rd Rock from the Sun (1996) - S03E16 - Pickles and Ice Cream - [AMZN WEBDL-1080p AAC 5.1] [72389]-SiGMA",
			"3rd Rock from the Sun 1996 S03E16 Pickles and Ice Cream"},
		{"The.Penguins.Of.Madagascar.S03E32.Tunnel.of.Love.AAC2.0.1080p.WEBRip.x265-PoF",
			"The.Penguins.Of.Madagascar.S03E32.Tunnel.of.Love.AAC2.0.1080p.WEBRip.x265"},
		{"Show S01E02 {tracker} [eztv]", "Show S01E02"},
	} {
		if got := shortQuery(c.in); got != c.want {
			t.Errorf("shortQuery(%q) = %q; want %q", c.in, got, c.want)
		}
	}
}

func TestMatchPrefersTheHash(t *testing.T) {
	p := usenetstore.Post{Hash: "H1", Filename: "Film.2020.1080p-GRP", Ext: ".mkv", Size: 100}
	rows := []row{
		{Hash: "OTHER", Filename: "Film.2020.1080p-GRP", Ext: ".mkv", Size: 100},
		{Hash: "h1", Filename: "renamed", Ext: ".mkv", Size: 5},
	}
	if r, how, ok := match(rows, p); !ok || how != "hash" || r.Hash != "h1" {
		t.Errorf("match = %+v %q %v", r, how, ok)
	}
	if r, how, ok := match(rows[:1], p); !ok || how != "name+size" || r.Hash != "OTHER" {
		t.Errorf("name+size match = %+v %q %v", r, how, ok)
	}
	off := []row{{Hash: "X", Filename: "Film.2020.1080p-GRP", Ext: ".mkv", Size: 101}}
	if _, _, ok := match(off, p); ok {
		t.Error("a row one byte off matched")
	}
	pw := []row{{Hash: "X", Filename: "Film.2020.1080p-GRP", Ext: ".mkv", Size: 100, Passwd: true}}
	if _, _, ok := match(pw, p); ok {
		t.Error("a passworded row matched by name")
	}
}

// The dl-nzb form is the fork's: autoNZB, the key "0&sig=<sig>" naming hash|b64(name):b64(ext)
// (unpadded), and nameZipQ0.
func TestNZBForm(t *testing.T) {
	form := nzbForm(row{Hash: "abc", Filename: "Film", Ext: ".mkv", Sig: "S/IG+="})
	v, err := url.ParseQuery(form)
	if err != nil {
		t.Fatal(err)
	}
	if v.Get("autoNZB") != "1" || v.Get("nameZipQ0") != "Film" {
		t.Errorf("form %v", v)
	}
	if got := v.Get("0&sig=S/IG+="); got != "abc|RmlsbQ:Lm1rdg" {
		t.Errorf("volume key: %q (form %s)", got, form)
	}
}

func TestDecodeRows(t *testing.T) {
	rows, err := decodeRows([]byte(`{"data":[{"0":"h","10":"Name","11":"MKV","rawSize":12,"sig":"s","5":"06-12-2010 03:25:58"},{"0":"","10":"x"},"junk"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Ext != ".mkv" || rows[0].Size != 12 || rows[0].Posted != "06-12-2010 03:25:58" {
		t.Errorf("rows %+v", rows)
	}
}

// --- a fake Easynews, Prowlarr and NNTP ---

type fakePost struct {
	hash, name, ext string
	size            int64
}

func postID(hash string) string {
	sum := sha1.Sum([]byte("easynews:" + hash))
	return hex.EncodeToString(sum[:])
}

// fake serves the members API and Prowlarr. NZB subjects carry what the fake layout returns:
// "size=N" and "missing".
type fake struct {
	t         *testing.T
	mu        sync.Mutex
	searches  map[string][]map[string]any // gps -> rows
	nzbs      map[string]string           // hash -> subject
	answers   []int                       // queued statuses for the next Easynews requests
	empty     int                         // empty search bodies to send
	nzbStatus int                         // every dl-nzb answers this, when set
	times     []time.Time                 // every Easynews request
	byKind    map[string][]time.Time      // "search" or "dl-nzb" -> its requests
	nzbAsked  []url.Values
	enQueries []string // Easynews searches
	// Prowlarr
	prResults map[string][]map[string]any // query -> results
	prNZB     map[string]string           // path -> subject
	prFetched []string
	prQueries []string
	srv       *httptest.Server
}

func nzbDoc(subject string) string {
	return `<?xml version="1.0" encoding="iso-8859-1"?>
<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb"><file subject="` + subject + `"><segments><segment number="1" bytes="10">a@b</segment></segments></file></nzb>`
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, searches: map[string][]map[string]any{}, nzbs: map[string]string{}, byKind: map[string][]time.Time{},
		prResults: map[string][]map[string]any{}, prNZB: map[string]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.HasPrefix(r.URL.Path, "/prowlarr/"):
		f.serveProwlarr(w, r)
		return
	case strings.HasPrefix(r.URL.Path, "/2.0/"):
	default:
		http.NotFound(w, r)
		return
	}
	f.times = append(f.times, time.Now())
	kind := "search"
	if r.URL.Path == "/2.0/api/dl-nzb" {
		kind = "dl-nzb"
	}
	f.byKind[kind] = append(f.byKind[kind], time.Now())
	if u, p, ok := r.BasicAuth(); !ok || u != "user" || p != "pass" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if len(f.answers) > 0 {
		code := f.answers[0]
		f.answers = f.answers[1:]
		if code != http.StatusOK {
			w.WriteHeader(code)
			return
		}
	}
	switch r.URL.Path {
	case "/2.0/search/solr-search/":
		if f.empty > 0 {
			f.empty--
			return
		}
		q := r.URL.Query()
		f.enQueries = append(f.enQueries, q.Get("gps"))
		if q.Get("fty[]") != "VIDEO" || q.Get("pby") != "250" {
			f.t.Errorf("search params %v", q)
		}
		json.NewEncoder(w).Encode(map[string]any{"data": f.searches[q.Get("gps")]})
	case "/2.0/api/dl-nzb":
		if f.nzbStatus != 0 {
			w.WriteHeader(f.nzbStatus)
			return
		}
		body, _ := io.ReadAll(r.Body)
		v, _ := url.ParseQuery(string(body))
		f.nzbAsked = append(f.nzbAsked, v)
		for k, val := range v {
			if strings.HasPrefix(k, "0") {
				hash := strings.SplitN(val[0], "|", 2)[0]
				if subj, ok := f.nzbs[hash]; ok && subj == "" {
					return // an empty NZB
				}
				io.WriteString(w, nzbDoc(f.nzbs[hash]))
				return
			}
		}
		f.t.Errorf("dl-nzb without a volume: %v", v)
	}
}

func (f *fake) serveProwlarr(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/prowlarr/nzb/") {
		f.prFetched = append(f.prFetched, r.URL.Path)
		io.WriteString(w, nzbDoc(f.prNZB[r.URL.Path]))
		return
	}
	if r.Header.Get("X-Api-Key") != "prkey" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.URL.Path {
	case "/prowlarr/api/v1/tag":
		io.WriteString(w, `[{"id":3,"label":"other"},{"id":7,"label":"Tiramisu"}]`)
	case "/prowlarr/api/v1/indexer":
		io.WriteString(w, `[{"id":1,"name":"NZBgeek","enable":true,"protocol":"usenet","tags":[7]},
			{"id":2,"name":"Torrents","enable":true,"protocol":"torrent","tags":[7]},
			{"id":3,"name":"Off","enable":false,"protocol":"usenet","tags":[7]}]`)
	case "/prowlarr/api/v1/search":
		q := r.URL.Query()
		if got := q["indexerIds"]; len(got) != 1 || got[0] != "1" {
			f.t.Errorf("prowlarr indexers %v", got)
		}
		f.prQueries = append(f.prQueries, q.Get("query"))
		json.NewEncoder(w).Encode(f.prResults[q.Get("query")])
	default:
		http.NotFound(w, r)
	}
}

var reSizeTag = regexp.MustCompile(`size=(\d+)`)

// fakeLayout lays out what an NZB's subject says.
func fakeLayout(_ context.Context, files []usenet.NZBFile, name string) (*usenet.Release, error) {
	subj := files[0].Subject
	if strings.Contains(subj, "missing") {
		return nil, fmt.Errorf("usenet: first article of x: article <a@b>: %w", usenet.ErrNoArticle)
	}
	if strings.Contains(subj, "badanswer") {
		return nil, fmt.Errorf("usenet: first article of x: article <a@b>: usenet news.example:563: BODY: 502 not now")
	}
	if strings.Contains(subj, "sevenzip") {
		return nil, fmt.Errorf("usenet: x is a 7z archive: compressed, it cannot be read in place")
	}
	m := reSizeTag.FindStringSubmatch(subj)
	n, _ := strconv.ParseInt(m[1], 10, 64)
	return &usenet.Release{Name: name + ".mkv", Size: n,
		Volumes: []usenet.Volume{{Name: name + ".mkv", Size: n, PartSize: n, IDs: files[0].IDs}},
		Extents: []usenet.Extent{{Volume: 0, Offset: 0, Length: n}}}, nil
}

// writeState writes a fork STATE with posts and one RAR set (with its layout).
func writeState(t *testing.T, posts []fakePost) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "STATE")
	os.MkdirAll(filepath.Join(dir, "usenet"), 0o700)
	var items []map[string]any
	for i, p := range posts {
		items = append(items, map[string]any{"hash": p.hash, "filename": p.name, "ext": p.ext, "size": p.size,
			"down_url": "https://members.example.invalid/dl", "farm": "auto", "port": "443"})
		if i == 1 {
			items = append(items, map[string]any{"kind": "set", "hash": "nzbgeek-g1", "filename": "Set.Film", "ext": ".mkv", "size": 7000, "nzb": "g1"})
		}
	}
	data, _ := json.MarshalIndent(items, "", "  ")
	os.WriteFile(filepath.Join(dir, "easynews.json"), data, 0o600)
	layout, err := os.ReadFile("../../internal/usenetstore/testdata/fork-state/usenet/b268c04ec5f0b4ddefde33e5e5bfca88e2a45e74.json")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha1.Sum([]byte("easynews-set:nzbgeek-g1"))
	os.WriteFile(filepath.Join(dir, "usenet", hex.EncodeToString(sum[:])+".json"), layout, 0o600)
	return dir
}

func testOptions(t *testing.T, f *fake, state string) *options {
	return &options{state: state, report: filepath.Join(filepath.Dir(state), "report.json"),
		searchPace: 30 * time.Millisecond, nzbPace: 30 * time.Millisecond, safePace: 30 * time.Millisecond, backoffs: []time.Duration{10 * time.Millisecond}, max429: 2,
		easynewsURL: f.srv.URL, prowlarrURL: f.srv.URL + "/prowlarr", prowlarrTag: "tiramisu", maxGrabs: 2,
		checkTries: 2, checkWait: time.Millisecond, skipIPCheck: true, workers: 3, dateGroup: dateByMonth, easynewsLane: true,
		logger: log.New(io.Discard, "", 0), stdout: io.Discard, httpClient: f.srv.Client(),
		envUser: "user", envPass: "pass", prowlarrKey: "prkey",
		layout: fakeLayout, check: func(context.Context, *usenet.Release) error { return nil }}
}

func row4(p fakePost, hash string) map[string]any {
	return map[string]any{"0": hash, "10": p.name, "11": strings.TrimPrefix(p.ext, "."), "rawSize": p.size,
		"sig": "sig-" + hash, "5": "01-02-2020 03:04:05", "type": "VIDEO"}
}

type refInfo struct {
	name string
	size int64
}

func refsOf(t *testing.T, state string) (map[string]refInfo, *usenetstore.Store) {
	t.Helper()
	s, err := usenetstore.Open(state, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]refInfo{}
	for _, r := range s.Refs() {
		out[r.ID] = refInfo{r.Name, r.Size}
	}
	return out, s
}

func loadTestReport(t *testing.T, path string) *report {
	t.Helper()
	r, err := loadReport(path, "")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A run converts what it can under the old ids, leaves the rest parked, and lists every id
// with the same name and size before and after.
func TestRunConvertsUnderTheOldIDs(t *testing.T) {
	posts := []fakePost{
		{"hashA", "Film.A.2020.1080p-GRP", ".mkv", 1000},                                      // by hash
		{"hashB", "Film.B.2021.1080p-GRP", ".mp4", 2000},                                      // same name and size, other hash
		{"hashC", "Show (1996) - S03E16 - Title - [WEBDL-1080p] [72389]-SiGMA", ".mkv", 3000}, // short query
		{"hashD", "Film.D.2022.1080p-GRP", ".mkv", 4000},                                      // other size on Easynews, right one on Prowlarr
		{"hashE", "Film.E.2023.1080p-GRP", ".mkv", 5000},                                      // nowhere
		{"hashF", "Film.F.2024.1080p-GRP", ".mkv", 6000},                                      // articles gone, nowhere else
		{"hashG", "Film.G.2025.1080p-GRP", ".mkv", 7000},                                      // a 7z, nowhere else
	}
	state := writeState(t, posts)
	f := newFake(t)
	f.searches[solrClean(posts[0].name)] = []map[string]any{row4(posts[0], "hashA")}
	f.nzbs["hashA"] = "a size=1000"
	f.searches[solrClean(posts[1].name)] = []map[string]any{row4(posts[1], "hashB-relisted")}
	f.nzbs["hashB-relisted"] = "b size=2000"
	f.searches[shortQuery(posts[2].name)] = []map[string]any{row4(posts[2], "hashC")}
	f.nzbs["hashC"] = "c size=3000"
	f.searches[solrClean(posts[3].name)] = []map[string]any{row4(posts[3], "hashD")}
	f.nzbs["hashD"] = "d size=3999"
	f.prResults[posts[3].name] = []map[string]any{
		{"guid": "https://nzbgeek.info/geekseek.php?guid=gD", "title": "Film.D.2022.1080p-GRP", "size": 4200,
			"protocol": "usenet", "indexer": "NZBgeek", "indexerId": 1, "downloadUrl": f.srv.URL + "/prowlarr/nzb/d"},
		{"guid": "x2", "title": "Other.Film", "size": 4200, "protocol": "usenet", "indexer": "NZBgeek", "indexerId": 1,
			"downloadUrl": f.srv.URL + "/prowlarr/nzb/x"},
	}
	f.prNZB["/prowlarr/nzb/d"] = "d2 size=4000"
	f.searches[solrClean(posts[5].name)] = []map[string]any{row4(posts[5], "hashF")}
	f.nzbs["hashF"] = "f missing"
	f.searches[solrClean(posts[6].name)] = []map[string]any{row4(posts[6], "hashG")}
	f.nzbs["hashG"] = "g sevenzip"

	before, _ := refsOf(t, state)
	o := testOptions(t, f, state)
	if err := runMain(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	after, s := refsOf(t, state)
	if len(after) != len(before) {
		t.Fatalf("refs %d -> %d", len(before), len(after))
	}
	for id, r := range before {
		if after[id] != r {
			t.Errorf("ref %s: %+v -> %+v", id, r, after[id])
		}
	}
	want := map[string]string{"hashA": outConverted, "hashB": outConverted, "hashC": outConverted,
		"hashD": outConvertedProwlarr, "hashE": outNotFound, "hashF": outArticlesMissing, "hashG": outLayoutRefused}
	rep := loadTestReport(t, o.report)
	for _, p := range posts {
		id := postID(p.hash)
		rec, ok := rep.last(id)
		if !ok || rec.Outcome != want[p.hash] {
			t.Errorf("%s: %+v; want %s", p.hash, rec, want[p.hash])
		}
		if parked := s.Parked(id); parked == converted(want[p.hash]) {
			t.Errorf("%s parked %v", p.hash, parked)
		}
		if converted(want[p.hash]) {
			e, ok := s.Filed(id)
			if !ok || e.Name != p.name || e.Ext != p.ext || e.Size != p.size {
				t.Errorf("%s entry %+v", p.hash, e)
			}
		}
	}
	if rec, _ := rep.last(postID("hashB")); rec.Match != "name+size" {
		t.Errorf("B matched by %q", rec.Match)
	}
	if rec, _ := rep.last(postID("hashC")); rec.Match != "short query, hash" {
		t.Errorf("C matched by %q", rec.Match)
	}
	if e, _ := s.Filed(postID("hashD")); e.GUID != "gD" || e.Indexer != "NZBgeek" || e.IndexerID != 1 {
		t.Errorf("D entry %+v", e)
	}
	if e, _ := s.Filed(postID("hashA")); e.GUID != "easynews:hashA" || e.Indexer != "easynews" {
		t.Errorf("A entry %+v", e)
	}
	// dl-nzb asked with the hit's hash and sig, never the stored hash, for B.
	foundB := false
	for _, v := range f.nzbAsked {
		if v.Get("0&sig=sig-hashB-relisted") != "" {
			foundB = true
		}
	}
	if !foundB {
		t.Errorf("dl-nzb for B: %v", f.nzbAsked)
	}
	// Only D's named result was fetched: one grab.
	if len(f.prFetched) != 1 || f.prFetched[0] != "/prowlarr/nzb/d" {
		t.Errorf("prowlarr fetched %v", f.prFetched)
	}
	// Each kind paced on its own.
	for kind, times := range f.byKind {
		for i := 1; i < len(times); i++ {
			if d := times[i].Sub(times[i-1]); d < 20*time.Millisecond { // paced 30 ms when sent; arrival times vary with connection setup
				t.Errorf("Easynews %s requests %d and %d %s apart", kind, i-1, i, d)
			}
		}
	}
	if rep.Totals[outConverted] != 3 || rep.Totals[outConvertedProwlarr] != 1 || len(rep.NotConverted) != 3 || rep.PostsLeft != 3 {
		t.Errorf("totals %v, not converted %v, left %d", rep.Totals, rep.NotConverted, rep.PostsLeft)
	}
	// easynews.json keeps the set and the two left, in order.
	data, _ := os.ReadFile(filepath.Join(state, "easynews.json"))
	var left []map[string]any
	json.Unmarshal(data, &left)
	if len(left) != 4 || left[0]["kind"] != "set" || left[1]["hash"] != "hashE" || left[2]["hash"] != "hashF" ||
		left[3]["hash"] != "hashG" || left[1]["farm"] != "auto" {
		t.Errorf("easynews.json left %v", left)
	}

	// A second run tries nothing: E, F and G were given up on.
	n := len(f.times)
	if err := runMain(context.Background(), testOptions(t, f, state)); err != nil {
		t.Fatal(err)
	}
	if len(f.times) != n {
		t.Errorf("second run sent %d Easynews requests", len(f.times)-n)
	}
	rep = loadTestReport(t, o.report)
	if len(rep.Runs) != 2 || rep.Runs[1].Processed != 0 {
		t.Errorf("runs %+v", rep.Runs)
	}
	// --only names F: tried again.
	o3 := testOptions(t, f, state)
	o3.only, o3.onlyList = map[string]bool{postID("hashF"): true}, []string{postID("hashF")}
	if err := runMain(context.Background(), o3); err != nil {
		t.Fatal(err)
	}
	if rep = loadTestReport(t, o.report); rep.Runs[2].Processed != 1 {
		t.Errorf("--only run %+v", rep.Runs[2])
	}
}

// A 429 waits and asks again; too many in a row stop the run with the post left to retry.
// An empty search body twice is inconclusive: an error, never not-found, and no fallback.
func TestThrottlingIsNeverNotFound(t *testing.T) {
	posts := []fakePost{{"hashA", "Film.A", ".mkv", 1000}, {"hashB", "Film.B", ".mkv", 2000}, {"hashC", "Film.C", ".mkv", 3000}}
	state := writeState(t, posts)
	f := newFake(t)
	f.searches["Film.A"] = []map[string]any{row4(posts[0], "hashA")}
	f.nzbs["hashA"] = "a size=1000"
	f.answers = []int{429, 200} // A's search: one 429, then fine
	o := testOptions(t, f, state)
	o.limit = 1
	if err := runMain(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if rec, _ := loadTestReport(t, o.report).last(postID("hashA")); rec.Outcome != outConverted {
		t.Fatalf("A after one 429: %+v", rec)
	}
	// B: two empty bodies.
	f.empty = 2
	o = testOptions(t, f, state)
	o.limit = 1
	if err := runMain(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	rep := loadTestReport(t, o.report)
	if rec, _ := rep.last(postID("hashB")); rec.Outcome != outError || rec.Prowlarr != "" {
		t.Errorf("B after empty answers: %+v", rec)
	}
	if len(f.prQueries) != 0 {
		t.Errorf("prowlarr asked %v", f.prQueries)
	}
	// B again (errors are retried) and C: 429s past max-429 stop the run at B.
	f.answers = []int{429, 429, 429, 429}
	o = testOptions(t, f, state)
	if err := runMain(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	rep = loadTestReport(t, o.report)
	last := rep.Runs[len(rep.Runs)-1]
	if last.Processed != 1 || !strings.Contains(last.Stopped, "429") {
		t.Errorf("run %+v", last)
	}
	if _, ok := rep.last(postID("hashC")); ok {
		t.Error("C was tried after the run stopped")
	}
	_, s := refsOf(t, state)
	if !s.Parked(postID("hashB")) || !s.Parked(postID("hashC")) {
		t.Error("B or C unparked")
	}
}

// A dry run searches and checks but writes nothing.
func TestDryRunWritesNothing(t *testing.T) {
	posts := []fakePost{{"hashA", "Film.A", ".mkv", 1000}}
	state := writeState(t, posts)
	before, _ := os.ReadFile(filepath.Join(state, "easynews.json"))
	f := newFake(t)
	f.searches["Film.A"] = []map[string]any{row4(posts[0], "hashA")}
	f.nzbs["hashA"] = "a size=1000"
	o := testOptions(t, f, state)
	o.dryRun = true
	var out bytes.Buffer
	o.stdout = &out
	if err := runMain(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(filepath.Join(state, "easynews.json"))
	if !bytes.Equal(before, after) {
		t.Error("easynews.json changed")
	}
	for _, p := range []string{filepath.Join(state, "usenet.json"), filepath.Join(state, "usenet", postID("hashA")+".json"), o.report} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s written", p)
		}
	}
	var rep report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil || len(rep.Posts) != 1 || rep.Posts[0].Outcome != outConverted {
		t.Errorf("dry-run report %v %s", err, out.String())
	}
}

// A post a fresh easynews.json put back over a converted copy is finished without a request.
func TestRerunFinishesWithoutRequests(t *testing.T) {
	posts := []fakePost{{"hashA", "Film.A", ".mkv", 1000}}
	state := writeState(t, posts)
	fresh, _ := os.ReadFile(filepath.Join(state, "easynews.json"))
	f := newFake(t)
	f.searches["Film.A"] = []map[string]any{row4(posts[0], "hashA")}
	f.nzbs["hashA"] = "a size=1000"
	if err := runMain(context.Background(), testOptions(t, f, state)); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(state, "easynews.json"), fresh, 0o600)
	n := len(f.times)
	if err := runMain(context.Background(), testOptions(t, f, state)); err != nil {
		t.Fatal(err)
	}
	if len(f.times) != n {
		t.Errorf("%d requests to finish", len(f.times)-n)
	}
	_, s := refsOf(t, state)
	if s.Parked(postID("hashA")) {
		t.Error("still parked")
	}
}

// A refused account stops the run at once.
func TestUnauthorizedStops(t *testing.T) {
	posts := []fakePost{{"hashA", "Film.A", ".mkv", 1000}, {"hashB", "Film.B", ".mkv", 2000}}
	state := writeState(t, posts)
	f := newFake(t)
	o := testOptions(t, f, state)
	o.envPass = "wrong"
	if err := runMain(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	rep := loadTestReport(t, o.report)
	if len(f.times) != 1 || rep.Runs[0].Processed != 1 || !strings.Contains(rep.Runs[0].Stopped, "401") {
		t.Errorf("%d requests, run %+v", len(f.times), rep.Runs[0])
	}
}

// The --pace floor holds.
func TestPaceFloor(t *testing.T) {
	if _, err := parseFlags([]string{"--pace", "3s", "/x/STATE"}); err == nil {
		t.Error("--pace 3s accepted")
	}
	if _, err := parseFlags([]string{"--search-pace", "1s", "/x/STATE"}); err == nil {
		t.Error("--search-pace 1s accepted")
	}
	if _, err := parseFlags([]string{"--nzb-pace", "-1s", "/x/STATE"}); err == nil {
		t.Error("--nzb-pace -1s accepted")
	}
	o, err := parseFlags([]string{"--only", "AB, cd", "/x/STATE"})
	if err != nil || o.report != "/x/easynews-convert-report.json" || len(o.onlyList) != 2 || o.onlyList[0] != "ab" {
		t.Errorf("%+v %v", o, err)
	}
}

func TestMetaTitle(t *testing.T) {
	for _, c := range []struct {
		m           postMeta
		title, kind string
	}{
		{postMeta{Path: "/mnt/tiramisu-mkv-real/tv/3rd_Rock_from_the_Sun (1996)/Season.03/3rd_Rock_from_the_Sun_S03E16_b9c8d1be.mkv",
			EpisodeKey: "3rdrockfromthesun1996_s03e16"}, "3rd Rock from the Sun (1996)", "episode"},
		{postMeta{Path: "/mnt/tiramisu-mkv-real/movies/CQ_2001_1080p_9f3b9939.mkv"}, "CQ 2001 1080p", "film"},
		{postMeta{}, "", "unknown"},
	} {
		if c.m.title() != c.title || c.m.kind() != c.kind {
			t.Errorf("%+v: %q %q", c.m, c.m.title(), c.m.kind())
		}
	}
}

// A snapshot lists the set's layout as served and the posts as parked.
func TestSnapshot(t *testing.T) {
	state := writeState(t, []fakePost{{"hashA", "Film.A", ".mkv", 1000}, {"hashB", "Film.B", ".mkv", 2000}})
	f := newFake(t)
	o := testOptions(t, f, state)
	o.snapshot = filepath.Join(t.TempDir(), "snap.json")
	if err := runMain(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(o.snapshot)
	var refs []snapRef
	json.Unmarshal(data, &refs)
	parked := 0
	for _, r := range refs {
		if r.Parked {
			parked++
		}
	}
	if len(refs) != 3 || parked != 2 || len(f.times) != 0 {
		t.Errorf("snapshot %v, %d requests", refs, len(f.times))
	}
}

// The run refuses the forbidden IP, and an IP it cannot read, before any other request.
func TestPublicIPGate(t *testing.T) {
	state := writeState(t, []fakePost{{"hashA", "Film.A", ".mkv", 1000}})
	f := newFake(t)
	ipSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		io.WriteString(w, "46.4.38.218\n")
	}))
	defer ipSrv.Close()
	for _, path := range []string{"/", "/bad"} {
		o := testOptions(t, f, state)
		o.skipIPCheck, o.forbidIP, o.ipURL = false, "46.4.38.218", ipSrv.URL+path
		if err := runMain(context.Background(), o); err == nil {
			t.Errorf("%s: ran", path)
		}
	}
	if len(f.times) != 0 {
		t.Errorf("%d Easynews requests", len(f.times))
	}
}

// A first article fetched without a 430 (a 502, say) is an error the next run retries, never
// layout-refused, and Prowlarr is not asked.
func TestAnUnansweredArticleIsNotARefusal(t *testing.T) {
	posts := []fakePost{{"hashA", "Film.A", ".mkv", 1000}}
	state := writeState(t, posts)
	f := newFake(t)
	f.searches["Film.A"] = []map[string]any{row4(posts[0], "hashA")}
	f.nzbs["hashA"] = "a badanswer"
	o := testOptions(t, f, state)
	if err := runMain(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if rec, _ := loadTestReport(t, o.report).last(postID("hashA")); rec.Outcome != outError || len(f.prQueries) != 0 {
		t.Errorf("%+v, prowlarr asked %v", rec, f.prQueries)
	}
}

// A stop signal during a post lets it finish and be recorded; the next post is untouched,
// and the next run resumes there.
func TestStopSignalResumes(t *testing.T) {
	posts := []fakePost{{"hashA", "Film.A", ".mkv", 1000}, {"hashB", "Film.B", ".mkv", 2000}}
	state := writeState(t, posts)
	f := newFake(t)
	for _, p := range posts {
		f.searches[p.name] = []map[string]any{row4(p, p.hash)}
		f.nzbs[p.hash] = fmt.Sprintf("%s size=%d", p.hash, p.size)
	}
	o := testOptions(t, f, state)
	o.stopSignaled = &atomic.Bool{}
	o.layout = func(ctx context.Context, files []usenet.NZBFile, name string) (*usenet.Release, error) {
		o.stopSignaled.Store(true) // the signal arrives mid-post
		return fakeLayout(ctx, files, name)
	}
	if err := runMain(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	rep := loadTestReport(t, o.report)
	if rec, _ := rep.last(postID("hashA")); rec.Outcome != outConverted {
		t.Errorf("A: %+v", rec)
	}
	if _, ok := rep.last(postID("hashB")); ok {
		t.Error("B was tried after the signal")
	}
	if r := rep.Runs[0]; r.Stopped != "signal" || r.Processed != 1 || r.PostsLeft != 1 {
		t.Errorf("run %+v", r)
	}
	if err := runMain(context.Background(), testOptions(t, f, state)); err != nil {
		t.Fatal(err)
	}
	rep = loadTestReport(t, o.report)
	if rec, _ := rep.last(postID("hashB")); rec.Outcome != outConverted || rep.Runs[1].Processed != 1 || rep.PostsLeft != 0 {
		t.Errorf("resume: B %+v, run %+v", rec, rep.Runs[1])
	}
}

// A 429 on one kind sets only that kind back to the safe spacing, after the back-off, and the
// pacing stats count it.
func TestA429SlowsOnlyItsKind(t *testing.T) {
	var mu sync.Mutex
	var searchTimes, nzbTimes []time.Time
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/2.0/api/dl-nzb" {
			nzbTimes = append(nzbTimes, time.Now())
			if n++; n == 2 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			io.WriteString(w, nzbDoc("x size=1"))
			return
		}
		searchTimes = append(searchTimes, time.Now())
		io.WriteString(w, `{"data":[]}`)
	}))
	defer srv.Close()
	en := &easynews{base: srv.URL, user: "u", pass: "p", hc: srv.Client(),
		searchPace: newPacer("search", 5*time.Millisecond), nzbPace: newPacer("dl-nzb", 5*time.Millisecond),
		safe: 80 * time.Millisecond, backoffs: []time.Duration{time.Millisecond}, max429: 3, logf: t.Logf}
	ctx := context.Background()
	for i := 0; i < 4; i++ {
		if _, err := en.nzb(ctx, row{Hash: "h", Filename: "f", Ext: ".mkv"}); err != nil {
			t.Fatal(err)
		}
		if _, err := en.search(ctx, "q"); err != nil {
			t.Fatal(err)
		}
	}
	// dl-nzb: 1 ok, 2 429, 3 (the retry) and on at 80 ms at least.
	for i := 3; i < len(nzbTimes); i++ {
		if d := nzbTimes[i].Sub(nzbTimes[i-1]); d < 65*time.Millisecond { // paced 80 ms when sent; arrival times vary with connection setup
			t.Errorf("dl-nzb %d after the 429: %s after the one before", i, d)
		}
	}
	ns, ss := en.nzbPace.stats(), en.searchPace.stats()
	if ns.MinGap < 0.001 {
		t.Errorf("dl-nzb sent %.4fs apart", ns.MinGap)
	}
	if ns.Requests != 5 || ns.Got429 != 1 || ns.First429 != 2 || ns.Final != 0.08 || ns.Spacing != 0.005 {
		t.Errorf("dl-nzb stats %+v", ns)
	}
	if ss.Requests != 4 || ss.Got429 != 0 || ss.Final != 0.005 {
		t.Errorf("search stats %+v", ss)
	}
	if len(searchTimes) != 4 {
		t.Fatalf("%d searches", len(searchTimes))
	}
}

// The pacer holds its spacing across callers and reports the gaps it achieved.
func TestPacerSpacesCallers(t *testing.T) {
	p := newPacer("x", 20*time.Millisecond)
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.wait(context.Background())
		}()
	}
	wg.Wait()
	st := p.stats()
	if st.Requests != 5 || st.MinGap < 0.019 || st.Seconds < 0.079 {
		t.Errorf("stats %+v", st)
	}
	if p.slowTo(10 * time.Millisecond) {
		t.Error("slowTo lowered the spacing")
	}
}

// checkStoreFiles reads the store's files as a restart would and fails on any state a stop
// could leave that is neither parked nor fully converted: a post gone from easynews.json
// without its usenet.json entry, or an entry without its layout.
func checkStoreFiles(state string, posts []fakePost) error {
	data, err := os.ReadFile(filepath.Join(state, "easynews.json"))
	if err != nil {
		return err
	}
	var items []map[string]any
	if err := json.Unmarshal(data, &items); err != nil {
		return err
	}
	parked := map[string]bool{}
	for _, it := range items {
		if h, _ := it["hash"].(string); h != "" {
			parked[h] = true
		}
	}
	entries := map[string]usenetstore.Entry{}
	if data, err := os.ReadFile(filepath.Join(state, "usenet.json")); err == nil {
		var list []usenetstore.Entry
		if err := json.Unmarshal(data, &list); err != nil {
			return err
		}
		for _, e := range list {
			entries[e.ID] = e
		}
	}
	for _, p := range posts {
		id := postID(p.hash)
		e, filed := entries[id]
		if !parked[p.hash] && (!filed || e.Size != p.size || e.Name != p.name) {
			return fmt.Errorf("%s left easynews.json, usenet.json lists %+v", p.hash, e)
		}
		if filed {
			data, err := os.ReadFile(filepath.Join(state, "usenet", id+".json"))
			if err != nil {
				return fmt.Errorf("%s in usenet.json without its layout: %v", p.hash, err)
			}
			var rel usenet.Release
			if err := json.Unmarshal(data, &rel); err != nil || rel.Size != p.size {
				return fmt.Errorf("%s layout %d bytes, %v", p.hash, rel.Size, err)
			}
		}
	}
	return nil
}

func manyPosts(n int, f *fake) []fakePost {
	var posts []fakePost
	for i := 0; i < n; i++ {
		p := fakePost{fmt.Sprintf("hash%02d", i), fmt.Sprintf("Film.%02d.2020.1080p-GRP", i), ".mkv", int64(1000 + i)}
		posts = append(posts, p)
		f.searches[solrClean(p.name)] = []map[string]any{row4(p, p.hash)}
		f.nzbs[p.hash] = fmt.Sprintf("%s size=%d", p.hash, p.size)
	}
	return posts
}

// With several workers the NNTP work of posts overlaps, and the next posts' Easynews requests
// go out meanwhile; the store's files are whole at every point a worker looks at them, and
// every post ends converted.
func TestPipelineOverlapsAndKeepsTheStoreWhole(t *testing.T) {
	f := newFake(t)
	posts := manyPosts(12, f)
	state := writeState(t, posts)
	o := testOptions(t, f, state)
	o.searchPace, o.nzbPace, o.workers = 5*time.Millisecond, 5*time.Millisecond, 4
	var mu sync.Mutex
	inLayout, most, requestsDuringLayout := 0, 0, 0
	o.layout = func(ctx context.Context, files []usenet.NZBFile, name string) (*usenet.Release, error) {
		if err := checkStoreFiles(state, posts); err != nil {
			t.Error(err)
		}
		f.mu.Lock()
		before := len(f.times)
		f.mu.Unlock()
		mu.Lock()
		inLayout++
		most = max(most, inLayout)
		mu.Unlock()
		time.Sleep(40 * time.Millisecond)
		mu.Lock()
		inLayout--
		mu.Unlock()
		f.mu.Lock()
		requestsDuringLayout = max(requestsDuringLayout, len(f.times)-before)
		f.mu.Unlock()
		return fakeLayout(ctx, files, name)
	}
	if err := runMain(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := checkStoreFiles(state, posts); err != nil {
		t.Error(err)
	}
	if most < 2 || requestsDuringLayout == 0 {
		t.Errorf("at most %d layouts at once, %d Easynews requests during one", most, requestsDuringLayout)
	}
	rep := loadTestReport(t, o.report)
	if rep.Totals[outConverted] != len(posts) || rep.PostsLeft != 0 || rep.Runs[0].Processed != len(posts) {
		t.Errorf("totals %v, left %d, run %+v", rep.Totals, rep.PostsLeft, rep.Runs[0])
	}
	_, s := refsOf(t, state)
	for _, p := range posts {
		if s.Parked(postID(p.hash)) {
			t.Errorf("%s parked", p.hash)
		}
	}
	if pc := rep.Runs[0].Pacing; pc["search"].Requests != len(posts) || pc["dl-nzb"].Requests != len(posts) ||
		pc["search"].MinGap < 0.005 || pc["dl-nzb"].MinGap < 0.005 {
		t.Errorf("pacing %+v", pc)
	}
}

// A stop while posts wait in the queues: the posts being checked finish and are recorded, the
// queued ones stay parked and unrecorded, and the next run converts them.
func TestStopLeavesQueuedPostsParked(t *testing.T) {
	f := newFake(t)
	posts := manyPosts(8, f)
	state := writeState(t, posts)
	o := testOptions(t, f, state)
	o.searchPace, o.nzbPace, o.workers = time.Millisecond, time.Millisecond, 1
	o.stopSignaled = &atomic.Bool{}
	first := true
	o.layout = func(ctx context.Context, files []usenet.NZBFile, name string) (*usenet.Release, error) {
		if first {
			first = false
			// Let the Easynews stages fill the queue, then stop mid-post.
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				f.mu.Lock()
				n := len(f.byKind["dl-nzb"])
				f.mu.Unlock()
				if n >= 4 {
					break
				}
				time.Sleep(time.Millisecond)
			}
			o.stopSignaled.Store(true)
		}
		return fakeLayout(ctx, files, name)
	}
	if err := runMain(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := checkStoreFiles(state, posts); err != nil {
		t.Error(err)
	}
	rep := loadTestReport(t, o.report)
	if r := rep.Runs[0]; r.Stopped != "signal" || r.Processed != 1 || r.PostsLeft != len(posts)-1 {
		t.Errorf("run %+v", r)
	}
	_, s := refsOf(t, state)
	for i, p := range posts {
		rec, ok := rep.last(postID(p.hash))
		if i == 0 && (!ok || rec.Outcome != outConverted || s.Parked(postID(p.hash))) {
			t.Errorf("first post %+v", rec)
		}
		if i > 0 && (ok || !s.Parked(postID(p.hash))) {
			t.Errorf("queued post %s recorded %v, parked %v", p.hash, ok, s.Parked(postID(p.hash)))
		}
	}
	if err := runMain(context.Background(), testOptions(t, f, state)); err != nil {
		t.Fatal(err)
	}
	rep = loadTestReport(t, o.report)
	if rep.Totals[outConverted] != len(posts) || rep.PostsLeft != 0 {
		t.Errorf("resume: totals %v, left %d", rep.Totals, rep.PostsLeft)
	}
}

// A refused dl-nzb stops the searches at once, and records the post it was for.
func TestAbortOnNZBStopsTheSearches(t *testing.T) {
	f := newFake(t)
	posts := manyPosts(6, f)
	state := writeState(t, posts)
	f.nzbStatus = http.StatusForbidden
	o := testOptions(t, f, state)
	o.searchPace, o.nzbPace = 20*time.Millisecond, 20*time.Millisecond
	if err := runMain(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	rep := loadTestReport(t, o.report)
	if r := rep.Runs[0]; r.Processed != 1 || !strings.Contains(r.Stopped, "403") {
		t.Errorf("run %+v", r)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	nzb := f.byKind["dl-nzb"]
	after := 0
	for _, s := range f.byKind["search"] {
		if s.After(nzb[0].Add(5 * time.Millisecond)) {
			after++
		}
	}
	if len(nzb) != 1 || after > 0 {
		t.Errorf("%d dl-nzb, %d searches after the 403", len(nzb), after)
	}
	if err := checkStoreFiles(state, posts); err != nil {
		t.Error(err)
	}
}

func TestGroupQuery(t *testing.T) {
	for _, c := range []struct{ name, year, month string }{
		{"The.West.Wing.S01E19.Let.Bartlet.Be.Bartlet.1080p.AMZN.WEB-DL.DD+2.0.H.264-DON", "The West Wing S01", ""},
		{"3rd Rock from the Sun (1996) - S06E02 - Fear and Loathing - [AMZN WEBDL-1080p] [72389]-SiGMA", "3rd Rock from the Sun 1996 S06", ""},
		{"3rd.Rock.from.the.Sun-S04E08-Indecent.Dick.(1080p.x265.EDGE2020)", "3rd Rock from the Sun S04", ""},
		{"[Shuilong].Martial.Universe.S02E04(16).AAC.x264.1080p", "Shuilong Martial Universe S02", ""},
		{"hells.kitchen.s23e07.1080p.web.h264-spamneggs", "hells kitchen S23", ""},
		{"WWE.Friday.Night.Smackdown.S26E34.2024-08-23.4K.2160p.60FPS.H265.HEVC-SC-SDH", "WWE Friday Night Smackdown S26", ""},
		{"WWE.NXT.2016.04.06.720p.WEB.h264-HATCHETGEAR", "WWE NXT 2016", "WWE NXT 2016 04"},
		{"Naked News 2015-01-12 1080p", "Naked News 2015", "Naked News 2015 01"},
		{"Naked.News.01.31.2016.1080p.WEB-DL.H264.NoGrp", "Naked News 2016", "Naked News 01 2016"},
		{"[SubsPlease] Frieren - 12 (1080p) [ABCD1234]", "SubsPlease Frieren", ""},
		{"Frieren - 103v2 [1080p]", "Frieren", ""},
		// Films: no marker.
		{"Karate.Kid.Legends.2025.1080p.NF.WEB-DL.DDP5.1.Atmos.HDR.AV1-Saon", "", ""},
		{"Monsters.Inc.2001.1080p.BDRip.10bit.HDR.AC3-Webhiker", "", ""},
		{"The Holdovers (2023) (1080p MA WEB-DL H264 SDR DDP 5.1 English - HONE)", "", ""},
		{"Detective Conan - The Last Wizard of the Century (1999) (BDRip 1920x1080p x265)", "", ""},
		// A marker alone names no show.
		{"S01E01.1080p.WEB", "", ""},
	} {
		month := c.month
		if month == "" {
			month = c.year
		}
		if got := groupQuery(c.name, dateByYear); got != c.year {
			t.Errorf("groupQuery(%q, year) = %q; want %q", c.name, got, c.year)
		}
		if got := groupQuery(c.name, dateByMonth); got != month {
			t.Errorf("groupQuery(%q, month) = %q; want %q", c.name, got, month)
		}
	}
}

func TestGroupPosts(t *testing.T) {
	ps := func(names ...string) []usenetstore.Post {
		var out []usenetstore.Post
		for _, n := range names {
			out = append(out, usenetstore.Post{ID: n, Filename: n})
		}
		return out
	}
	gs := groupPosts(ps("show.s01e02.x", "Film.2020.1080p", "Show.S01E01.y", "Show.S02E01.z", "wwe.nxt.2016.04.06.a", "WWE.NXT.2016.05.04.b"), dateByYear)
	var got []string
	for _, g := range gs {
		var ids []string
		for _, p := range g.posts {
			ids = append(ids, p.ID)
		}
		got = append(got, fmt.Sprintf("%q:%s", g.query, strings.Join(ids, ",")))
	}
	want := []string{`"show S01":show.s01e02.x,Show.S01E01.y`, `"":Film.2020.1080p`, `"":Show.S02E01.z`, `"wwe nxt 2016":wwe.nxt.2016.04.06.a,WWE.NXT.2016.05.04.b`}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("groups\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if gs := groupPosts(ps("wwe.nxt.2016.04.06.a", "WWE.NXT.2016.05.04.b"), dateByMonth); len(gs) != 2 || gs[0].query != "" {
		t.Errorf("by month: %+v", gs)
	}
}

// One search serves a show season: its posts are matched by hash, else name and size; a post
// it does not list is searched alone (a fallback), and only that search may find it gone. A
// film is searched alone, once.
func TestGroupSearchAndFallbacks(t *testing.T) {
	posts := []fakePost{
		{"hashE1", "Show.S01E01.1080p.WEB.h264-GRP", ".mkv", 1001},
		{"hashE2", "Show.S01E02.1080p.WEB.h264-GRP", ".mkv", 1002},
		{"hashE3", "Show.S01E03.1080p.WEB.h264-GRP", ".mkv", 1003},
		{"hashE4", "Show.S01E04.1080p.WEB.h264-GRP", ".mkv", 1004},
		{"hashF", "Film.2020.1080p-GRP", ".mkv", 2000},
	}
	state := writeState(t, posts)
	f := newFake(t)
	f.searches["Show S01"] = []map[string]any{row4(posts[0], "hashE1"), row4(posts[1], "hashE2-relisted"),
		{"0": "other", "10": "Show.S01E05.1080p.WEB.h264-GRP", "11": "mkv", "rawSize": 1005}}
	f.searches[solrClean(posts[2].name)] = []map[string]any{row4(posts[2], "hashE3")} // past the group's page
	f.searches[solrClean(posts[3].name)] = []map[string]any{}                         // gone
	f.searches[solrClean(posts[4].name)] = []map[string]any{row4(posts[4], "hashF")}
	for _, p := range posts {
		f.nzbs[p.hash] = fmt.Sprintf("%s size=%d", p.hash, p.size)
	}
	f.nzbs["hashE2-relisted"] = "e2 size=1002"
	o := testOptions(t, f, state)
	o.prowlarrKey = "" // no fallback: E4 is not-found
	if err := runMain(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	rep := loadTestReport(t, o.report)
	want := map[string][2]string{
		"hashE1": {outConverted, "group, hash"}, "hashE2": {outConverted, "group, name+size"},
		"hashE3": {outConverted, "hash"}, "hashE4": {outNotFound, ""}, "hashF": {outConverted, "hash"},
	}
	for _, p := range posts {
		rec, _ := rep.last(postID(p.hash))
		if rec.Outcome != want[p.hash][0] || rec.Match != want[p.hash][1] {
			t.Errorf("%s: %s %q; want %v", p.hash, rec.Outcome, rec.Match, want[p.hash])
		}
	}
	st := rep.Runs[0].Searches
	if st == nil || st.GroupSearches != 1 || st.GroupPosts != 4 || st.GroupHits != 2 || st.Fallbacks != 2 || st.Alone != 1 ||
		len(st.Groups) != 1 || st.Groups[0].Rows != 3 || st.Groups[0].Matched != 2 {
		t.Errorf("search stats %+v", st)
	}
	// 1 group search, E3 alone, E4 alone and by its short query, the film.
	if n := len(f.byKind["search"]); n != 5 {
		t.Errorf("%d searches", n)
	}
}

// A group search that says nothing (an empty body twice) never makes a post not-found: each is
// searched alone. A group hit whose NZB comes back empty is searched alone and asked again.
func TestGroupSearchInconclusiveAndEmptyNZB(t *testing.T) {
	posts := []fakePost{
		{"hashA1", "Show.S02E01.720p-GRP", ".mkv", 101},
		{"hashA2", "Show.S02E02.720p-GRP", ".mkv", 102},
		{"hashB1", "Other.S01E01.720p-GRP", ".mkv", 201},
		{"hashB2", "Other.S01E02.720p-GRP", ".mkv", 202},
	}
	state := writeState(t, posts)
	f := newFake(t)
	f.empty = 2 // the first group search: two empty bodies
	for _, p := range posts {
		f.searches[solrClean(p.name)] = []map[string]any{row4(p, p.hash)}
		f.nzbs[p.hash] = fmt.Sprintf("%s size=%d", p.hash, p.size)
	}
	f.searches["Other S01"] = []map[string]any{row4(posts[2], "hashB1-stale"), row4(posts[3], "hashB2")}
	f.nzbs["hashB1-stale"] = "" // empty
	o := testOptions(t, f, state)
	o.workers = 1
	if err := runMain(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	rep := loadTestReport(t, o.report)
	for _, p := range posts {
		if rec, _ := rep.last(postID(p.hash)); rec.Outcome != outConverted {
			t.Errorf("%s: %+v", p.hash, rec)
		}
	}
	if rec, _ := rep.last(postID("hashB1")); rec.Match != "hash (group hit's NZB empty)" {
		t.Errorf("B1 matched %q", rec.Match)
	}
	st := rep.Runs[0].Searches
	if st.GroupSearches != 2 || st.GroupFailed != 1 || st.Fallbacks != 2 || st.GroupHits != 2 || st.Researched != 1 {
		t.Errorf("search stats %+v", st)
	}
}

// Every request of either kind waits on the shared pacer too.
func TestSharedPaceSpacesBothKinds(t *testing.T) {
	f := newFake(t)
	posts := manyPosts(6, f)
	state := writeState(t, posts)
	o := testOptions(t, f, state)
	o.searchPace, o.nzbPace, o.pace = 0, 0, 40*time.Millisecond
	if err := runMain(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	rep := loadTestReport(t, o.report)
	all := rep.Runs[0].Pacing["all"]
	if all.Requests != 12 || all.MinGap < 0.04 || rep.Totals[outConverted] != 6 {
		t.Errorf("all %+v, totals %v", all, rep.Totals)
	}
	for i := 1; i < len(f.times); i++ {
		if d := f.times[i].Sub(f.times[i-1]); d < 30*time.Millisecond { // paced 40 ms when sent
			t.Errorf("requests %d and %d %s apart", i-1, i, d)
		}
	}
}

// The 429 level rises with each 429 and falls with each answered request, as Sonarr's
// provider status does: 429s between answers stay on the first steps (two requests run at
// once, so two 429s can come before an answer) and never stop the run.
func TestAlternating429sKeepTheFirstStep(t *testing.T) {
	f := newFake(t)
	posts := manyPosts(10, f)
	state := writeState(t, posts)
	for i := 0; i < 20; i++ {
		f.answers = append(f.answers, http.StatusOK, http.StatusTooManyRequests)
	}
	o := testOptions(t, f, state)
	o.searchPace, o.nzbPace, o.pace = 0, 0, 0
	o.backoffs = []time.Duration{5 * time.Millisecond, 30 * time.Millisecond, 60 * time.Millisecond}
	o.max429 = 3
	var logs bytes.Buffer
	o.logger = log.New(&logs, "", 0)
	if err := runMain(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	rep := loadTestReport(t, o.report)
	if r := rep.Runs[0]; strings.Contains(r.Stopped, "429") {
		t.Errorf("run stopped by 429s between answers: %+v", r)
	}
	for _, w := range regexp.MustCompile(`429, waiting (\S+) before`).FindAllStringSubmatch(logs.String(), -1) {
		if w[1] != "5ms" && w[1] != "30ms" {
			t.Errorf("a 429 between answers waited %s, want one of the first two steps", w[1])
		}
	}
	if err := checkStoreFiles(state, posts); err != nil {
		t.Error(err)
	}
}

// 429s in a row climb the steps and stop the run past --max-429.
func TestConsecutive429sStopTheRun(t *testing.T) {
	f := newFake(t)
	posts := manyPosts(10, f)
	state := writeState(t, posts)
	f.answers = append(f.answers, http.StatusTooManyRequests, http.StatusTooManyRequests,
		http.StatusTooManyRequests, http.StatusTooManyRequests)
	o := testOptions(t, f, state)
	o.searchPace, o.nzbPace, o.pace = 0, 0, 0
	o.backoffs = []time.Duration{5 * time.Millisecond, 30 * time.Millisecond, 60 * time.Millisecond}
	o.max429 = 3
	var logs bytes.Buffer
	o.logger = log.New(&logs, "", 0)
	if err := runMain(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	rep := loadTestReport(t, o.report)
	if r := rep.Runs[0]; !strings.Contains(r.Stopped, "429 escalation level 4") {
		t.Errorf("run %+v", r)
	}
	var got []string
	for _, w := range regexp.MustCompile(`429, waiting (\S+) before`).FindAllStringSubmatch(logs.String(), -1) {
		got = append(got, w[1])
	}
	if strings.Join(got, " ") != "5ms 30ms 60ms" {
		t.Errorf("waits %v", got)
	}
	if err := checkStoreFiles(state, posts); err != nil {
		t.Error(err)
	}
}

// Prowlarr requests are not spaced, but at most --prowlarr-inflight are out at once, each
// within prowlarrTimeout.
func TestProwlarrInflightBound(t *testing.T) {
	var mu sync.Mutex
	in, most := 0, 0
	pr := newProwlarrSearch("http://x.invalid", "k", "t", nil, func(ctx context.Context, _ string) ([]byte, error) {
		if dl, ok := ctx.Deadline(); !ok || time.Until(dl) > prowlarrTimeout {
			t.Errorf("no %s deadline", prowlarrTimeout)
		}
		mu.Lock()
		in++
		most = max(most, in)
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		in--
		mu.Unlock()
		return nil, nil
	}, 2)
	var wg sync.WaitGroup
	t0 := time.Now()
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pr.fetchNZB(context.Background(), "u")
		}()
	}
	wg.Wait()
	if most != 2 || time.Since(t0) > 200*time.Millisecond {
		t.Errorf("%d at once, %s", most, time.Since(t0))
	}
}

// prRelease lists p on the fake Prowlarr under query, its NZB holding size bytes.
func prRelease(f *fake, query string, p fakePost, size int64) {
	path := "/prowlarr/nzb/" + p.hash
	f.prResults[query] = append(f.prResults[query], map[string]any{"guid": "https://nzbgeek.info/geekseek.php?guid=g" + p.hash,
		"title": p.name, "size": size + 100, "protocol": "usenet", "indexer": "NZBgeek", "indexerId": 1,
		"downloadUrl": f.srv.URL + path})
	f.prNZB[path] = fmt.Sprintf("%s size=%d", p.hash, size)
}

// Both lanes at once: the Prowlarr lane files what it finds from the end of the queue and hands
// the rest back; the Easynews lane converts those without asking Prowlarr again, and never
// touches a post the Prowlarr lane filed.
func TestLanesMeetAndHandBack(t *testing.T) {
	f := newFake(t)
	posts := manyPosts(8, f)
	state := writeState(t, posts)
	prRelease(f, posts[7].name, posts[7], posts[7].size)
	prRelease(f, posts[6].name, posts[6], posts[6].size)
	prRelease(f, posts[5].name, posts[5], posts[5].size+1) // another size: handed back
	o := testOptions(t, f, state)
	o.prowlarrLane, o.prowlarrInflight = true, 2
	o.searchPace = 60 * time.Millisecond // the Easynews lane slower than the Prowlarr lane
	if err := runMain(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := checkStoreFiles(state, posts); err != nil {
		t.Error(err)
	}
	rep := loadTestReport(t, o.report)
	asked := map[string]int{}
	for _, q := range f.enQueries {
		asked[q]++
	}
	prAsked := map[string]int{}
	for _, q := range f.prQueries {
		prAsked[q]++
	}
	for i, p := range posts {
		rec, _ := rep.last(postID(p.hash))
		byProwlarr := asked[solrClean(p.name)] == 0
		switch {
		case !converted(rec.Outcome):
			t.Errorf("%s: %+v", p.hash, rec)
		case byProwlarr && (rec.Outcome != outConvertedProwlarr || rec.Match != "prowlarr name"):
			t.Errorf("%s not searched on Easynews but %s %q", p.hash, rec.Outcome, rec.Match)
		case !byProwlarr && rec.Outcome != outConverted:
			t.Errorf("%s searched on Easynews and %s", p.hash, rec.Outcome)
		}
		if i >= 6 && !byProwlarr {
			t.Errorf("%s: Prowlarr had it, Easynews was asked", p.hash)
		}
		if prAsked[p.name] > 1 {
			t.Errorf("%s: Prowlarr asked %d times", p.hash, prAsked[p.name])
		}
		if !byProwlarr && prAsked[p.name] == 1 && !strings.HasPrefix(rec.Prowlarr, "prowlarr lane:") {
			t.Errorf("%s handed back without the lane's note: %q", p.hash, rec.Prowlarr)
		}
	}
	ls := rep.Runs[0].ProwlarrLane
	if ls == nil || ls.Converted != 2 || ls.Posts != ls.Converted+ls.HandedBack || ls.HandedBack < 1 || rep.Runs[0].Lanes != "easynews,prowlarr" {
		t.Errorf("lane %+v, run %+v", ls, rep.Runs[0])
	}
}

// The Prowlarr lane alone: one search for a show season, a search by name for the post it
// did not list; what it cannot file stays parked and unrecorded, and Easynews gets no request.
func TestProwlarrLaneAlone(t *testing.T) {
	posts := []fakePost{
		{"hashE1", "Show.S01E01.1080p.WEB.h264-GRP", ".mkv", 1001},
		{"hashE2", "Show.S01E02.1080p.WEB.h264-GRP", ".mkv", 1002},
		{"hashE3", "Show.S01E03.1080p.WEB.h264-GRP", ".mkv", 1003},
		{"hashE4", "Show.S01E04.1080p.WEB.h264-GRP", ".mkv", 1004},
	}
	state := writeState(t, posts)
	f := newFake(t)
	prRelease(f, "Show S01", posts[0], posts[0].size)
	prRelease(f, "Show S01", posts[1], posts[1].size)
	prRelease(f, posts[2].name, posts[2], posts[2].size)
	o := testOptions(t, f, state)
	o.easynewsLane, o.prowlarrLane, o.prowlarrInflight = false, true, 3
	o.envUser, o.envPass = "", "" // not needed
	if err := runMain(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if len(f.times) != 0 {
		t.Errorf("%d Easynews requests", len(f.times))
	}
	rep := loadTestReport(t, o.report)
	want := map[string]string{"hashE1": "prowlarr group", "hashE2": "prowlarr group", "hashE3": "prowlarr name"}
	for _, p := range posts {
		rec, ok := rep.last(postID(p.hash))
		if m, conv := want[p.hash]; conv != (ok && rec.Outcome == outConvertedProwlarr) || rec.Match != m {
			t.Errorf("%s: %v %+v", p.hash, ok, rec)
		}
	}
	ls := rep.Runs[0].ProwlarrLane
	if ls.GroupSearches != 1 || ls.GroupHits != 2 || ls.NameSearches != 2 || ls.Converted != 3 || ls.HandedBack != 1 || ls.Posts != 4 {
		t.Errorf("lane %+v", ls)
	}
	_, s := refsOf(t, state)
	if !s.Parked(postID("hashE4")) || rep.PostsLeft != 1 {
		t.Errorf("E4 parked %v, left %d", s.Parked(postID("hashE4")), rep.PostsLeft)
	}
	if err := checkStoreFiles(state, posts); err != nil {
		t.Error(err)
	}
}

// A stop with both lanes running: what was filed is whole, the rest parked and unrecorded, and
// a rerun converts it all.
func TestLanesStopAndResume(t *testing.T) {
	f := newFake(t)
	posts := manyPosts(10, f)
	state := writeState(t, posts)
	for _, p := range posts[5:] {
		prRelease(f, p.name, p, p.size)
	}
	o := testOptions(t, f, state)
	o.prowlarrLane, o.prowlarrInflight = true, 2
	o.searchPace = 20 * time.Millisecond
	o.stopSignaled = &atomic.Bool{}
	var n atomic.Int32
	o.layout = func(ctx context.Context, files []usenet.NZBFile, name string) (*usenet.Release, error) {
		if n.Add(1) == 3 {
			o.stopSignaled.Store(true)
		}
		time.Sleep(10 * time.Millisecond)
		return fakeLayout(ctx, files, name)
	}
	if err := runMain(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := checkStoreFiles(state, posts); err != nil {
		t.Error(err)
	}
	rep := loadTestReport(t, o.report)
	_, s := refsOf(t, state)
	recorded := 0
	for _, p := range posts {
		rec, ok := rep.last(postID(p.hash))
		if ok {
			recorded++
		}
		if ok != !s.Parked(postID(p.hash)) || (ok && !converted(rec.Outcome)) {
			t.Errorf("%s: recorded %v %+v, parked %v", p.hash, ok, rec, s.Parked(postID(p.hash)))
		}
	}
	if r := rep.Runs[0]; r.Stopped != "signal" || recorded == len(posts) || recorded < 3 {
		t.Errorf("run %+v, %d recorded", r, recorded)
	}
	o2 := testOptions(t, f, state)
	o2.prowlarrLane, o2.prowlarrInflight = true, 2
	if err := runMain(context.Background(), o2); err != nil {
		t.Fatal(err)
	}
	rep = loadTestReport(t, o.report)
	if rep.PostsLeft != 0 || rep.Totals[outConverted]+rep.Totals[outConvertedProwlarr] != len(posts) {
		t.Errorf("resume: totals %v, left %d", rep.Totals, rep.PostsLeft)
	}
	if err := checkStoreFiles(state, posts); err != nil {
		t.Error(err)
	}
}

func TestClaimsMeetOnce(t *testing.T) {
	var gs []group
	for i := 0; i < 50; i++ {
		gs = append(gs, group{posts: []usenetstore.Post{{ID: fmt.Sprint(i)}}})
	}
	cl := newClaims(gs, 1)
	var mu sync.Mutex
	seen := map[string]int{}
	backHad40 := false
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for u := cl.takeFront(); u != nil; u = cl.takeFront() {
			mu.Lock()
			seen[u.posts[0].ID]++
			mu.Unlock()
		}
	}()
	go func() {
		defer wg.Done()
		defer cl.laneDone()
		for u := cl.takeBack(); u != nil; u = cl.takeBack() {
			mu.Lock()
			seen[u.posts[0].ID]++
			mu.Unlock()
			if u.posts[0].ID == "40" {
				backHad40 = true
				cl.giveBack("", u.posts, map[string]string{"40": "none"})
			}
		}
	}()
	wg.Wait()
	for i := 0; i < 50; i++ {
		want := 1
		if i == 40 && backHad40 {
			want = 2 // the Prowlarr lane, then the Easynews lane
		}
		if seen[fmt.Sprint(i)] != want {
			t.Errorf("unit %d taken %d times", i, seen[fmt.Sprint(i)])
		}
	}
}
