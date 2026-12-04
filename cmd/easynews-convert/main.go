// Command easynews-convert turns the Easynews posts of a Tiramisu STATE (the fork's
// easynews.json) into Usenet releases read over NNTP, each under the post's old id, so its
// stub, registry rows and watch state stay with it and the minimal build needs no Easynews
// HTTPS reader. It is a one-shot tool, not part of the server; delete it once the
// conversion is done.
//
// The posts of one show season (or of one month of a date-named show) share one Easynews
// search; a post that search does not list, and a film, is searched alone (its hash, else its
// exact name and size, else a shorter query). Then: fetch its NZB with dl-nzb, lay it out
// with usenet.FromNZB, check that the video holds exactly the post's size and that a sample
// of its articles is on the servers, then file it with usenetstore (layout, usenet.json, and
// last its removal from easynews.json). A post Easynews no longer lists, or whose NZB fails,
// is searched for on Prowlarr's tagged Usenet indexers by name. Searches and dl-nzb each have
// their own pacer (--search-pace, --nzb-pace), and all of them share one more (--pace, 4 s):
// Easynews limits them together. The NNTP work of a few posts (--workers) runs while the next
// posts' Easynews requests go out.
//
// Beside that Easynews lane, a Prowlarr lane (--lanes) takes groups from the other end of the
// queue and files what Prowlarr's tagged Usenet indexers hold at exactly the post's size,
// without an Easynews request; what it cannot file goes back to the Easynews lane.
//
// Run it against a copy of STATE, inside the VPN's network namespace:
//
//	easynews-convert --limit 20 /work/STATE
//
// Credentials come from the environment only: EASYNEWS_USERNAME, EASYNEWS_PASSWORD,
// USENET_SERVER_n, USENET_USER_n, USENET_PASS_n, USENET_CONNECTIONS_n (n = 1..9, as the
// server reads them) and PROWLARR_API_KEY. A run resumes where the last one stopped: the
// converted posts have left easynews.json, and the report file remembers the rest.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"tiramisu/internal/prowlarr"
	"tiramisu/internal/usenet"
	"tiramisu/internal/usenetstore"
)

// Easynews request spacing, measured on this account through jf-vpn on 2026-12-04 with real
// conversion requests (posts of the STATE copy converted for good).
//
// One kind at a time, in short bursts, nothing was refused:
//
//   - search: 21 requests 2 s apart (20 show-season searches, 1 alone) in 40 s, no 429.
//     Before that, on 2026-12-03, 64 unpaced searches got 429s and the same searches 4 s
//     apart none. Nothing between 0 and 2 s was tried, so 2 s is also the floor.
//   - dl-nzb: 20 requests 1 s apart in 19.2 s, no 429; 20 at 0.5 s in 11.1 s (gaps 0.50 s
//     at least, 0.58 s median), no 429; 20 with no spacing, one at a time, in 11.1 s (gaps
//     0.25 s at least, 0.60 s median), no 429.
//
// Together, at those spacings, Easynews refused them: the full run's first 429s came about
// 60 s in, after 52 dl-nzb and 28 searches (about 80 requests a minute), and with each kind
// then set back to 4 s (about 30 a minute together) about every second dl-nzb was still
// refused, Retry-After 1 to 60 s. Easynews limits both kinds together, over a window longer
// than a minute. So every request also waits on one shared pacer, sharedPace: one request
// of either kind every 4 s, the spacing the trial of 2026-12-04 held for 40 requests with no
// 429 (one pacer for both kinds). No faster sustained rate is known.
const (
	safePace          = 4 * time.Second
	sharedPace        = 4 * time.Second
	defaultSearchPace = 2 * time.Second
	defaultNZBPace    = 0
	minSearchPace     = 2 * time.Second
)

type options struct {
	state        string
	report       string
	limit        int
	only         map[string]bool
	onlyList     []string
	dryRun       bool
	snapshot     string
	readIDs      []string
	publicIP     string
	retryFailed  bool
	searchPace   time.Duration
	nzbPace      time.Duration
	pace         time.Duration // every Easynews request, of either kind
	safePace     time.Duration // the spacing a 429 sets a kind back to, and Prowlarr's
	max429       int
	backoffs     []time.Duration // sonarrBackoffs; tests shorten them
	easynewsURL  string
	ipURL        string
	forbidIP     string
	noProwlarr   bool
	prowlarrURL  string
	prowlarrTag  string
	maxGrabs     int
	checkTries   int
	checkWait    time.Duration
	skipIPCheck  bool // tests only: no flag sets it
	logger       *log.Logger
	stdout       io.Writer
	servers      usenet.Servers
	httpClient   *http.Client
	envUser      string
	envPass      string
	prowlarrKey  string
	layout       func(ctx context.Context, files []usenet.NZBFile, name string) (*usenet.Release, error)
	check        func(ctx context.Context, rel *usenet.Release) error
	stopSignaled *atomic.Bool
	workers      int
	// prowlarrInflight bounds Prowlarr requests out at once; the Prowlarr lane runs as many
	// posts at once.
	prowlarrInflight int
	easynewsLane     bool
	prowlarrLane     bool
	dateGroup        string
}

func main() {
	o, err := parseFlags(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	o.logger = log.New(os.Stderr, "", log.LstdFlags)
	o.stdout = os.Stdout
	o.servers = usenet.ServersFromEnv()
	o.httpClient = &http.Client{}
	o.envUser, o.envPass = os.Getenv("EASYNEWS_USERNAME"), os.Getenv("EASYNEWS_PASSWORD")
	o.prowlarrKey = strings.TrimSpace(os.Getenv("PROWLARR_API_KEY"))

	// The first SIGINT or SIGTERM stops the run: no new Easynews request, and the posts being
	// laid out and checked finish; a second one interrupts those too.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	o.stopSignaled = &atomic.Bool{}
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigs
		o.logger.Printf("signal: stopping once the posts being checked finish (again to interrupt them)")
		o.stopSignaled.Store(true)
		<-sigs
		o.logger.Printf("signal: interrupting")
		cancel()
	}()
	if err := runMain(ctx, o); err != nil {
		o.logger.Printf("error: %v", err)
		os.Exit(1)
	}
}

func parseFlags(args []string) (*options, error) {
	fs := flag.NewFlagSet("easynews-convert", flag.ContinueOnError)
	o := &options{}
	var only string
	fs.StringVar(&o.report, "report", "", "the cumulative JSON report and progress file (default: easynews-convert-report.json beside STATE)")
	fs.IntVar(&o.limit, "limit", 0, "convert at most N posts this run (0: all)")
	fs.StringVar(&only, "only", "", "comma-separated post ids: only these, even if an earlier run gave up on them")
	fs.BoolVar(&o.dryRun, "dry-run", false, "search and check, write nothing (the report goes to stdout)")
	var readIDs string
	fs.StringVar(&readIDs, "read", "", "no conversion: read the head and tail of these comma-separated ids through the store, as the server would, and exit (needs the NNTP servers)")
	fs.StringVar(&o.snapshot, "snapshot", "", "no conversion: write what the minimal build's store lists of STATE (id, name, size, parked) to this file, after loading every served layout, and exit")
	fs.BoolVar(&o.retryFailed, "retry-failed", false, "try again the posts an earlier run found gone, of another size, missing articles or not readable in place")
	// Measured on this account on 2026-12-03 through jf-vpn: 64 unpaced searches got HTTP
	// 429, the same searches 4 s apart got none. safePace is that 4 s: a 429 on either kind
	// sets that kind back to it for the rest of the run.
	o.safePace = safePace
	fs.DurationVar(&o.searchPace, "search-pace", defaultSearchPace, "at most one Easynews search per this interval")
	fs.DurationVar(&o.nzbPace, "nzb-pace", defaultNZBPace, "at most one Easynews dl-nzb per this interval")
	fs.DurationVar(&o.pace, "pace", sharedPace, "at most one Easynews request of either kind per this interval; never lower it")
	// The run's nth 429 waits Sonarr's escalating back-off (sonarrBackoffs), or Retry-After
	// when that is longer; the run stops once the last step, 24 h, was answered 429 too.
	o.backoffs = sonarrBackoffs
	fs.IntVar(&o.max429, "max-429", len(sonarrBackoffs), "the 429 escalation level that stops the run (+1 a 429, -1 an answered request)")
	// The trial of 2026-12-04 spent about 3.5 s a post on NNTP with 4 connections a server; the
	// measurement runs held 20 posts in 27 to 57 s with 6 workers on those connections.
	fs.IntVar(&o.workers, "workers", 6, "posts laid out and checked over NNTP at once")
	// By year, 6 of 20 searches of 2026-12-04 filled their 250-row page and one missed a post;
	// by month the largest page held 41 rows.
	fs.StringVar(&o.dateGroup, "date-group", dateByMonth, "date-named shows share one search per year of air dates (year) or per month (month)")
	fs.StringVar(&o.easynewsURL, "easynews-url", "https://members.easynews.com", "Easynews members API")
	fs.StringVar(&o.ipURL, "ip-url", "https://api.ipify.org", "service that answers the public IP")
	fs.StringVar(&o.forbidIP, "forbid-ip", "46.4.38.218", "refuse to run when the public IP is this one (the server's own)")
	fs.BoolVar(&o.noProwlarr, "no-prowlarr", false, "no Prowlarr fallback")
	fs.StringVar(&o.prowlarrURL, "prowlarr-url", "http://127.0.0.1:9696/prowlarr", "Prowlarr, as seen inside the VPN's namespace")
	fs.StringVar(&o.prowlarrTag, "prowlarr-tag", "tiramisu", "the Prowlarr tag of the indexers to search")
	// 3: no limit to respect (NZBGeek has none), but Prowlarr is the live stack's too, and each
	// post it finds still needs its NNTP layout and check over the same few connections the
	// Easynews lane's workers use; more posts at once would wait there, not on Prowlarr.
	fs.IntVar(&o.prowlarrInflight, "prowlarr-inflight", 3, "Prowlarr requests out at once, and posts the Prowlarr lane works on at once")
	var lanes string
	fs.StringVar(&lanes, "lanes", "easynews,prowlarr", "comma-separated: easynews (from the start of the queue), prowlarr (from its end)")
	fs.IntVar(&o.maxGrabs, "prowlarr-max-grabs", 2, "Prowlarr NZBs fetched per post at most (each counts a grab)")
	// NZBGet's defaults for an article that got no answer: ArticleRetries=3, ArticleInterval=10
	// (nzbgetcom/nzbget develop, nzbget.conf).
	fs.IntVar(&o.checkTries, "check-tries", 3, "attempts of a layout or article check that got no answer from the servers")
	fs.DurationVar(&o.checkWait, "check-wait", 10*time.Second, "wait between those attempts")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: easynews-convert [flags] STATE")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return nil, fmt.Errorf("one STATE directory, please")
	}
	o.state = fs.Arg(0)
	for _, id := range strings.Split(readIDs, ",") {
		if id = strings.ToLower(strings.TrimSpace(id)); id != "" {
			o.readIDs = append(o.readIDs, id)
		}
	}
	if o.report == "" {
		o.report = filepath.Join(filepath.Dir(filepath.Clean(o.state)), "easynews-convert-report.json")
	}
	if o.pace < sharedPace {
		return nil, fmt.Errorf("--pace %s: Easynews refused both kinds together well under %s", o.pace, sharedPace)
	}
	if o.searchPace < minSearchPace {
		return nil, fmt.Errorf("--search-pace %s: unpaced searches drew 429s, and nothing under %s was measured", o.searchPace, minSearchPace)
	}
	for _, l := range strings.Split(lanes, ",") {
		switch strings.TrimSpace(l) {
		case "easynews":
			o.easynewsLane = true
		case "prowlarr":
			o.prowlarrLane = true
		case "":
		default:
			return nil, fmt.Errorf("--lanes: unknown lane %q", l)
		}
	}
	if !o.easynewsLane && !o.prowlarrLane {
		return nil, fmt.Errorf("--lanes: none")
	}
	if o.dateGroup != dateByYear && o.dateGroup != dateByMonth {
		return nil, fmt.Errorf("--date-group %q: year or month", o.dateGroup)
	}
	if o.workers < 1 {
		return nil, fmt.Errorf("--workers %d: at least 1", o.workers)
	}
	if o.nzbPace < 0 {
		return nil, fmt.Errorf("--nzb-pace %s: negative", o.nzbPace)
	}
	if only != "" {
		o.only = map[string]bool{}
		for _, id := range strings.Split(only, ",") {
			if id = strings.ToLower(strings.TrimSpace(id)); id != "" {
				o.only[id] = true
				o.onlyList = append(o.onlyList, id)
			}
		}
	}
	return o, nil
}

func runMain(ctx context.Context, o *options) error {
	logf := logfOrDiscard(o.logger)
	store, err := usenetstore.Open(o.state, o.servers, nil)
	if err != nil {
		return fmt.Errorf("STATE: %w", err)
	}
	if o.snapshot != "" {
		return writeSnapshot(o.state, store, o.snapshot, logf)
	}
	if len(o.readIDs) > 0 {
		if err := checkIP(ctx, o, logf); err != nil {
			return err
		}
		return readThrough(ctx, store, o.readIDs, logf)
	}
	if _, err := os.Stat(filepath.Join(o.state, "easynews.json")); err != nil {
		return fmt.Errorf("STATE: %w", err)
	}
	rep, err := loadReport(o.report, o.state)
	if err != nil {
		return fmt.Errorf("report %s: %w", o.report, err)
	}
	if o.dryRun {
		rep.path = "" // never written
	}
	posts := store.Posts()
	todo, notes := selectPosts(posts, rep, o)
	logf("%d Easynews posts parked; %d to try this run", len(posts), len(todo))
	r := run{Started: time.Now().UTC(), Limit: o.limit, Only: o.onlyList, DryRun: o.dryRun, Notes: notes}
	runNo := len(rep.Runs) + 1

	var en *easynews
	finish := func(stopped string) error {
		if en != nil {
			r.Pacing = map[string]pacing{"search": en.searchPace.stats(), "dl-nzb": en.nzbPace.stats(), "all": en.shared.stats()}
		}
		r.Ended = time.Now().UTC()
		r.Seconds = r.Ended.Sub(r.Started).Seconds()
		r.Stopped = stopped
		r.PostsLeft = len(store.Posts())
		rep.Runs = append(rep.Runs, r)
		rep.summarize(r.PostsLeft)
		if o.dryRun {
			data, err := rep.marshal()
			if err != nil {
				return err
			}
			_, err = o.stdout.Write(append(data, '\n'))
			return err
		}
		if err := rep.save(); err != nil {
			return err
		}
		logf("report: %s (%s)", o.report, stopped)
		return nil
	}
	if len(todo) == 0 {
		return finish("done: nothing to convert")
	}

	if o.easynewsLane && (o.envUser == "" || o.envPass == "") {
		return fmt.Errorf("EASYNEWS_USERNAME and EASYNEWS_PASSWORD must be set")
	}
	if len(o.servers) == 0 && o.layout == nil {
		return fmt.Errorf("no NNTP server: set USENET_SERVER_1 (and _2, _3 ...)")
	}
	if err := checkIP(ctx, o, logf); err != nil {
		return err
	}
	if o.publicIP != "" {
		r.Notes = append(r.Notes, "public IP "+o.publicIP)
	}
	if o.layout == nil {
		if err := loginServers(ctx, o.servers, logf); err != nil {
			return err
		}
		ss := o.servers
		o.layout = func(ctx context.Context, files []usenet.NZBFile, name string) (*usenet.Release, error) {
			return usenet.FromNZB(ctx, ss, files, name)
		}
		o.check = func(ctx context.Context, rel *usenet.Release) error { return usenetstore.CheckRelease(ctx, ss, rel) }
	}

	en = &easynews{base: strings.TrimRight(o.easynewsURL, "/"), user: o.envUser, pass: o.envPass, hc: o.httpClient,
		searchPace: newPacer("search", o.searchPace), nzbPace: newPacer("dl-nzb", o.nzbPace), shared: newPacer("all", o.pace), safe: o.safePace,
		backoffs: o.backoffs, max429: o.max429, logf: logf}
	c := &converter{store: store, layout: o.layout, check: o.check, tries: o.checkTries, retryWait: o.checkWait,
		maxGrabs: o.maxGrabs, dateBy: o.dateGroup, dryRun: o.dryRun, now: time.Now, logf: logf, en: en,
		easynewsLane: o.easynewsLane, prowlarrLane: o.prowlarrLane, prWorkers: o.prowlarrInflight}
	if !o.noProwlarr && o.prowlarrKey != "" {
		pr := newProwlarrSearch(strings.TrimRight(o.prowlarrURL, "/"), o.prowlarrKey, o.prowlarrTag, o.httpClient,
			prowlarr.FetchNZB, o.prowlarrInflight)
		if names, err := pr.load(ctx); err != nil {
			logf("prowlarr: %v: no fallback this run", err)
			r.Notes = append(r.Notes, "no Prowlarr fallback: "+err.Error())
		} else {
			logf("prowlarr fallback: %s", strings.Join(names, ", "))
			r.Notes = append(r.Notes, "Prowlarr fallback: "+strings.Join(names, ", "))
			c.pr = pr
		}
	} else {
		r.Notes = append(r.Notes, "no Prowlarr fallback (--no-prowlarr or no PROWLARR_API_KEY)")
	}
	var lanes []string
	if o.easynewsLane {
		lanes = append(lanes, "easynews")
	}
	if o.prowlarrLane && c.pr != nil {
		lanes = append(lanes, "prowlarr")
		r.ProwlarrLane = &laneStats{}
	} else if o.prowlarrLane {
		r.Notes = append(r.Notes, "no Prowlarr lane: no Prowlarr")
	}
	r.Lanes = strings.Join(lanes, ",")
	if len(lanes) == 0 {
		return finish("stopped: no lane to run")
	}
	logf("lanes: %s", r.Lanes)

	meta, err := openMeta(filepath.Join(o.state, "tiramisu.db"))
	if err != nil {
		logf("tiramisu.db: %v: the report goes without titles and episode keys", err)
		r.Notes = append(r.Notes, "no titles: "+err.Error())
	}
	defer meta.close()

	// Posts an earlier run filed but did not unpark are finished first, without a request.
	n := 0
	logPost := func(rec record) {
		n++
		r.Processed++
		logf("[%d/%d] %s %s -> %s %s (%.1fs)", n, len(todo), rec.ID, rec.Name, rec.Outcome, oneLine(rec.Detail, rec.Prowlarr), rec.Seconds)
	}
	save := func() error {
		if o.dryRun {
			return nil
		}
		rep.summarize(len(store.Posts()))
		return rep.save()
	}
	newRec := func(p usenetstore.Post) record {
		m := meta.lookup(p.ID)
		return record{ID: p.ID, Title: m.title(), Kind: m.kind(), EpisodeKey: m.EpisodeKey, Name: p.Filename + p.Ext,
			Size: p.Size, Run: runNo}
	}
	var rest []usenetstore.Post
	for _, p := range todo {
		done, err := c.finish(p)
		if err == nil && !done {
			rest = append(rest, p)
			continue
		}
		rec := newRec(p)
		rec.At = time.Now().UTC()
		if err != nil {
			rec.Outcome, rec.Detail = outError, err.Error()
		} else {
			rec.Outcome, rec.Detail = outConverted, "finished a conversion an earlier run filed"
		}
		rep.put(rec)
		logPost(rec)
		if err := save(); err != nil {
			return fmt.Errorf("report: %w", err)
		}
	}

	if o.stopSignaled == nil {
		o.stopSignaled = &atomic.Bool{}
	}
	var saveErr error
	r.Searches, r.DateBy = &searchStats{}, o.dateGroup
	lst := r.ProwlarrLane
	if lst == nil {
		lst = &laneStats{}
	}
	stopped := c.pipeline(ctx, rest, o.workers, o.stopSignaled, r.Searches, lst, newRec, func(j *job) {
		if !interrupted(ctx, j) {
			rep.put(j.rec) // an interrupted post is not recorded: the next run tries it again
		}
		logPost(j.rec)
		if err := save(); err != nil && saveErr == nil {
			saveErr = err
			o.stopSignaled.Store(true) // a report that cannot be written stops the run
		}
	})
	if saveErr != nil {
		return fmt.Errorf("report: %w", saveErr)
	}
	return finish(stopped)
}

func oneLine(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	s := strings.Join(out, " | ")
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}

// selectPosts picks this run's posts: --only's (in its order), else every parked post the
// report holds no final outcome for (or any, with --retry-failed), at most --limit.
func selectPosts(posts []usenetstore.Post, rep *report, o *options) ([]usenetstore.Post, []string) {
	var notes []string
	var out []usenetstore.Post
	if o.only != nil {
		byID := map[string]usenetstore.Post{}
		for _, p := range posts {
			byID[p.ID] = p
		}
		for _, id := range o.onlyList {
			if p, ok := byID[id]; ok {
				out = append(out, p)
			} else {
				notes = append(notes, id+" is not a parked post (converted already, a set or unknown)")
			}
		}
	} else {
		skipped := 0
		for _, p := range posts {
			if last, ok := rep.last(p.ID); ok && terminal(last.Outcome) && !converted(last.Outcome) && !o.retryFailed {
				skipped++
				continue
			}
			out = append(out, p)
		}
		if skipped > 0 {
			notes = append(notes, fmt.Sprintf("%d posts an earlier run gave up on were skipped (--retry-failed tries them)", skipped))
		}
	}
	if o.limit > 0 && len(out) > o.limit {
		out = out[:o.limit]
	}
	return out, notes
}

// checkIP refuses to go on when the public IP is the forbidden one or cannot be read.
func checkIP(ctx context.Context, o *options, logf func(string, ...any)) error {
	if o.skipIPCheck {
		return nil
	}
	ip, err := publicIP(ctx, o.httpClient, o.ipURL)
	if err != nil {
		return fmt.Errorf("public IP: %w (refusing to run without knowing it)", err)
	}
	logf("public IP %s", ip)
	if ip == o.forbidIP {
		return fmt.Errorf("public IP %s is the server's own: run inside the VPN's namespace", ip)
	}
	o.publicIP = ip
	return nil
}

func publicIP(ctx context.Context, hc *http.Client, u string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	if err != nil {
		return "", err
	}
	ip := strings.TrimSpace(string(body))
	if ip == "" || strings.ContainsAny(ip, " \n<") {
		return "", fmt.Errorf("not an IP: %q", ip)
	}
	return ip, nil
}

// loginServers logs in to every NNTP server with a STAT of an article no one has: a login
// that fails stops the run before Easynews gets a request.
func loginServers(ctx context.Context, ss usenet.Servers, logf func(string, ...any)) error {
	for i, s := range ss {
		ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		_, err := s.Stat(ctx, "easynews-convert-login-check@invalid")
		cancel()
		if err != nil {
			return fmt.Errorf("NNTP server %d (%s): %w", i+1, s.Addr, err)
		}
		logf("NNTP server %d: %s logged in", i+1, s.Addr)
	}
	return nil
}
