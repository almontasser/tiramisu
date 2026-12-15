package health

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tiramisu/internal/catalog/mediaserver"
	"tiramisu/internal/library"
	"tiramisu/internal/metadb"
	"tiramisu/internal/syncer/engines"
	"tiramisu/internal/usenet"
	"tiramisu/internal/usenetstore"
)

// Config is what the job reads from the configuration at the start of every run.
type Config struct {
	// DryRun writes the measurements and verdicts and logs every planned replacement, drop
	// and upgrade, and changes nothing else (health.dry_run, default true).
	DryRun bool
	// LowReadsPerRun bounds the middle reads of low releases a run, a third of them films
	// (refile-dead.py --check-low, default 60).
	LowReadsPerRun int
	// BadHashesFile lists releases (one hash a line) never replaced or filed; "" for none.
	BadHashesFile string
	// ReplaceMinutes ends a run's episode replacements, the rest waiting for the next run; 0: no
	// limit.
	ReplaceMinutes int
	// UpgradeSeasonsPerRun bounds the seasons the upgrade pass searches a run.
	UpgradeSeasonsPerRun int
	// ProbesPerRun is how many filed torrents a run speed-probes, one at a time
	// (probeTorrents); 0 none.
	ProbesPerRun int
	// ProbeEpisodesPerRun and ProbeFilmsPerRun cap a run's replacements of releases slow on the
	// word of their speed probes alone (Finding.Probe), in episodes and films: the syncs' caps on
	// replacing a release that still plays in one run (tv.max_upgrades_per_run,
	// movies.max_upgrades_per_run), so a probe gone wrong cannot swap more in a run than an
	// upgrade sync may. The day's change budget applies too. 0 replaces none.
	ProbeEpisodesPerRun int
	ProbeFilmsPerRun    int
	// Caps are the daily caps of change_budget, shared with the syncs.
	Caps metadb.BudgetCaps
}

// UsenetReleases is the Usenet store as the job reads it (*usenetstore.Store).
type UsenetReleases interface {
	Listed(id string) bool
	Parked(id string) bool
	Info(id string) (usenetstore.Ref, bool)
	Serve(id string) usenetstore.Reader
	// CheckSample asks the servers for a sample of a release's articles (checkUsenet).
	CheckSample(ctx context.Context, id string, percent int, rnd *rand.Rand) error
}

// Deps are the job's ways into the rest of Tiramisu.
type Deps struct {
	DB     *metadb.DB
	Config func() Config
	// Library lists the stubs of a tree: "movie", "tv" or "anime" (library.Manager.List).
	Library func(kind string) ([]library.Item, error)
	Usenet  UsenetReleases
	// ProbeSpeed plays a torrent file at its bitrate for a couple of minutes (the app's
	// speedProbe); nil: no probes.
	ProbeSpeed func(ctx context.Context, hash string, fileID int, size int64) (ProbeResult, error)
	// ReadRange reads a torrent file in-process (the bridge's ReadRange).
	ReadRange func(ctx context.Context, hash string, fileID int, off int64, p []byte) (int, error)
	// Playing reports a release with an open playback session.
	Playing  func(hash string) bool
	Trackers []Tracker
	Now      func() time.Time
	// Out receives the job's log lines (health-sync.log and stdout); nil discards them.
	Out io.Writer

	// TV and Movies are the engines' entry points; nil leaves that part out.
	TV     TVEngine
	Movies MovieEngine
	// VideoSizes reads Jellyfin's video width and height of stubs, for the backfill of rows whose
	// names state no resolution (mediaserver.Reporter.VideoSizes); nil when there is none.
	VideoSizes func(ctx context.Context, paths []string) (map[string][2]int, error)
	// AudioTracks reads Jellyfin's audio tracks of stubs and SeriesLanguages its series'
	// original languages by folder, for the undub pass (mediaserver.Reporter); nil leaves the
	// pass out.
	AudioTracks     func(ctx context.Context, paths []string) (map[string]mediaserver.AudioInfo, error)
	SeriesLanguages func(ctx context.Context) (map[string]string, error)
}

// Job is the scheduler job "health".
type Job struct {
	d      Deps
	run    sync.Mutex
	logMu  sync.Mutex
	lines  []string // the summary lines of the run in progress
	source *Source

	// readsInFlight are the Usenet releases the job is reading now: the store's missing-article
	// hook must not count the same read twice.
	// holes lists the library's shows with holes (SetHoles).
	holes atomic.Pointer[func() ([]HoleShow, error)]

	// scrapeWait is how long a tracker is given to answer (scrapeTimeout; shorter in tests).
	scrapeWait time.Duration

	readsMu       sync.Mutex
	readsInFlight map[string]bool
	hookSeen      map[string]time.Time
}

// New builds the job. It installs nothing: see Source and RecordUsenetFailure.
func New(d Deps) *Job {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Trackers == nil {
		d.Trackers = DefaultTrackers
	}
	if d.Out == nil {
		d.Out = io.Discard
	}
	j := &Job{d: d, scrapeWait: scrapeTimeout, readsInFlight: map[string]bool{}, hookSeen: map[string]time.Time{}}
	j.source = &Source{job: j}
	return j
}

func (j *Job) Name() string { return "health" }

// logf writes one line of the job's log.
func (j *Job) logf(format string, args ...any) {
	j.logMu.Lock()
	defer j.logMu.Unlock()
	fmt.Fprintf(j.d.Out, "%s [Health] %s\n", j.d.Now().Format("2006/01/02 15:04:05"), fmt.Sprintf(format, args...))
}

// summary logs a line of the run's summary and keeps it for last_run.
func (j *Job) summary(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	j.logf("%s", line)
	j.logMu.Lock()
	j.lines = append(j.lines, line)
	j.logMu.Unlock()
}

// LastRun is the last health run, for GET /api/library/health: a stack cron sends its summary
// lines to Telegram as swarm-health.sh did.
type LastRun struct {
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished,omitzero"`
	DryRun   bool      `json:"dry_run"`
	Summary  []string  `json:"summary"`
	Error    string    `json:"error,omitempty"`
}

const lastRunKey = "health:last_run"

// lastRunKeep is how long the last run is served: past a week the job has stopped running.
const lastRunKeep = 8 * 24 * time.Hour

// Last returns the last run, false when none is known.
func (j *Job) Last() (LastRun, bool) {
	var lr LastRun
	if j.d.DB == nil {
		return lr, false
	}
	b, ok := j.d.DB.CacheGet(lastRunKey, lastRunKeep)
	if !ok || json.Unmarshal(b, &lr) != nil {
		return lr, false
	}
	return lr, true
}

func (j *Job) saveLast(lr LastRun) {
	if j.d.DB == nil {
		return
	}
	if b, err := json.Marshal(lr); err == nil {
		j.d.DB.CachePut(lastRunKey, b)
	}
}

// Run is one health run: measure, judge, replace, upgrade.
func (j *Job) Run(ctx context.Context) error {
	if !j.run.TryLock() {
		return errors.New("a health run is in progress")
	}
	defer j.run.Unlock()
	if j.d.DB == nil {
		return errors.New("health: the state DB is unavailable")
	}
	cfg := j.d.Config()
	j.logMu.Lock()
	j.lines = nil
	j.logMu.Unlock()
	lr := LastRun{Started: j.d.Now(), DryRun: cfg.DryRun}
	j.logf("Starting the health run (dry run %v)", cfg.DryRun)

	m, err := j.runOnce(ctx, cfg)
	j.logMu.Lock()
	lr.Summary = append([]string{}, j.lines...)
	j.logMu.Unlock()
	lr.Finished = j.d.Now()
	if err != nil {
		lr.Error = err.Error()
		if !hasPrefix(lr.Summary, "refile:") {
			// swarm-health.sh sent this line when the refiler did not finish.
			line := "refile: failed, see the health log: " + errString(err)
			j.logf("%s", line)
			lr.Summary = append(lr.Summary, line)
		}
	}
	// Saved before the checks and probes, which take hours: a restart in them is no missed
	// run, so it brings no catch-up run with a second round of replacements.
	j.saveLast(lr)
	if m != nil && ctx.Err() == nil {
		j.tail(ctx, cfg, m)
		j.logMu.Lock()
		lr.Summary = append([]string{}, j.lines...)
		j.logMu.Unlock()
		lr.Finished = j.d.Now()
		j.saveLast(lr)
	}
	return err
}

func hasPrefix(lines []string, p string) bool {
	for _, l := range lines {
		if strings.HasPrefix(l, p) {
			return true
		}
	}
	return false
}

// row is one stub of the library with the tree it is in.
type row struct {
	library.Item
	kind   string // movie, tv, anime
	folder string // a show's folder
}

func (j *Job) rows() ([]row, error) {
	var out []row
	for _, kind := range []string{"movie", "tv", "anime"} {
		items, err := j.d.Library(kind)
		if err != nil {
			return nil, fmt.Errorf("list the %s stubs: %w", kind, err)
		}
		for _, it := range items {
			it.Hash = strings.ToLower(it.Hash)
			r := row{Item: it, kind: kind}
			if kind != "movie" {
				r.folder = filepath.Base(filepath.Dir(filepath.Dir(it.Path)))
			}
			out = append(out, r)
		}
	}
	return out, nil
}

// measured is what a run established about the library.
type measured struct {
	rows      []row
	byHash    map[string][]row
	findings  map[string]Finding
	played    map[string]bool // played in the last 14 days
	slowOnce  map[string]bool // slow in one playback session of the last 14 days
	usenet    map[string]bool
	histories map[string]*metadb.HealthHistory
}

func (j *Job) runOnce(ctx context.Context, cfg Config) (*measured, error) {
	m, err := j.measure(ctx, cfg)
	if err != nil {
		return nil, err
	}
	j.source.set(m)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return m, j.act(ctx, cfg, m)
}

// tail runs after the run is saved: the Usenet article checks (the first run checks every
// release; what a check finds condemns a release only on the next run's verdicts, two failed
// checks) and the torrent probes (minutes each, one at a time; a torrent slow in two probes in
// a row is slow on the next run's verdicts). They use different servers, so they run together.
func (j *Job) tail(ctx context.Context, cfg Config, m *measured) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		j.probeTorrents(ctx, cfg, m)
	}()
	j.checkUsenet(ctx, m)
	wg.Wait()
}

// SetVideoSizes gives the job Jellyfin's video sizes for the backfill.
func (j *Job) SetVideoSizes(f func(ctx context.Context, paths []string) (map[string][2]int, error)) {
	j.d.VideoSizes = f
}

// SetHoles gives the job the library view's shows with holes, built after the job.
func (j *Job) SetHoles(f func() ([]HoleShow, error)) { j.holes.Store(&f) }

// measure scrapes and reads every filed release, and judges each.
func (j *Job) measure(ctx context.Context, cfg Config) (*measured, error) {
	rows, err := j.rows()
	if err != nil {
		return nil, err
	}
	now := j.d.Now()
	m := &measured{rows: rows, byHash: map[string][]row{}, findings: map[string]Finding{}, usenet: map[string]bool{}}
	for _, r := range rows {
		if r.Hash != "" {
			m.byHash[r.Hash] = append(m.byHash[r.Hash], r)
		}
	}
	// Usenet ids are SHA-1s too: a scrape would read every one as 0 seeders.
	var torrents, nntp []string
	for h := range m.byHash {
		if j.d.Usenet != nil && j.d.Usenet.Listed(h) {
			m.usenet[h] = true
			nntp = append(nntp, h)
		} else if len(h) == 40 {
			torrents = append(torrents, h)
		}
	}
	sort.Strings(torrents)
	sort.Strings(nntp)
	j.logf("stubs %d, torrents %d, Usenet releases %d", len(rows), len(torrents), len(nntp))

	counts := scrape(ctx, j.d.Trackers, torrents, j.scrapeWait, j.logf)
	if err := j.d.DB.AddScrapes(now, counts); err != nil {
		return nil, fmt.Errorf("store the scrapes: %w", err)
	}
	j.readUsenet(ctx, nntp, now)
	keep := make(map[string]bool, len(m.byHash))
	for h := range m.byHash {
		keep[h] = true
	}
	if _, err := j.d.DB.PruneHealth(keep); err != nil {
		j.logf("WARNING: could not prune the measurements of releases gone: %v", err)
	}

	in, err := j.inputs(now)
	if err != nil {
		return nil, err
	}
	m.played, m.slowOnce = in.played, in.slowOnce
	m.histories = in.histories
	for h := range m.byHash {
		if f := judge(h, in.verdictInputs); f.Verdict != "" {
			m.findings[h] = f
		}
	}
	slowFiled, probeSlow := 0, 0
	for _, f := range m.findings {
		switch {
		case f.Verdict == Slow && f.Probe:
			probeSlow++
		case f.Verdict == Slow:
			slowFiled++
		}
	}
	j.logf("  slow in playback: %d listed, %d filed here; slow in two speed probes in a row: %d", len(in.slow), slowFiled, probeSlow)
	j.readLows(ctx, cfg, m)
	j.report(m)
	return m, nil
}

// inputs reads what verdicts rest on besides the scrapes and reads.
type inputs struct {
	verdictInputs
	played   map[string]bool
	slowOnce map[string]bool
}

func (j *Job) inputs(now time.Time) (inputs, error) {
	in := inputs{verdictInputs: verdictInputs{failed: map[string]bool{}, slow: map[string]bool{}}}
	var err error
	if in.histories, err = j.d.DB.HealthHistories(); err != nil {
		return in, fmt.Errorf("read the measurements: %w", err)
	}
	if j.d.Usenet != nil {
		in.usenet, in.parked = j.d.Usenet.Listed, j.d.Usenet.Parked
	}
	failed, err := j.d.DB.MetadataFailuresOver(engines.DeadReleaseFailures, engines.DeadReleaseSpan)
	if err != nil {
		return in, fmt.Errorf("read the failure counters: %w", err)
	}
	for _, h := range failed {
		in.failed[strings.ToLower(h)] = true
	}
	slow, err := j.d.DB.SlowReleases(now.Add(-slowWindow))
	if err != nil {
		return in, fmt.Errorf("read the slow releases: %w", err)
	}
	for _, s := range slow {
		in.slow[s.Hash] = true
	}
	if in.played, err = j.d.DB.PlayedSince(now.Add(-slowWindow)); err != nil {
		return in, fmt.Errorf("read the playbacks: %w", err)
	}
	if in.slowOnce, err = j.d.DB.SlowOnceSince(now.Add(-slowWindow)); err != nil {
		return in, fmt.Errorf("read the slow playbacks: %w", err)
	}
	if in.probes, err = j.d.DB.ProbeHistories(); err != nil {
		return in, fmt.Errorf("read the speed probes: %w", err)
	}
	return in, nil
}

// Usenet reads, from swarm-health.py: 4 at a time, the last 64 KB of the file within 60 s.
const (
	readWorkers = 4
	readTimeout = 60 * time.Second
	tailRead    = 64 << 10
	middleRead  = 8 << 20
)

// readUsenet reads the end of every Usenet release that can be served. Only an article on no
// server is a failed read: a timeout or a server down says nothing about the release, as an
// unanswered scrape batch gives no verdict. A parked Easynews post is dead without a read.
func (j *Job) readUsenet(ctx context.Context, ids []string, now time.Time) {
	if j.d.Usenet == nil {
		return
	}
	work := make(chan string)
	var wg sync.WaitGroup
	var mu sync.Mutex
	failed, read, unknown := 0, 0, 0
	for range readWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range work {
				ok, known := j.tailRead(ctx, id)
				mu.Lock()
				switch {
				case !known:
					unknown++
				case ok:
					read++
				default:
					read++
					failed++
				}
				mu.Unlock()
				if known {
					if err := j.d.DB.AddRead(id, now, ok); err != nil {
						j.logf("WARNING: could not store the read of %s: %v", id[:8], err)
					}
				}
			}
		}()
	}
	for _, id := range ids {
		if ctx.Err() != nil || j.d.Usenet.Parked(id) {
			continue
		}
		work <- id
	}
	close(work)
	wg.Wait()
	j.logf("  Usenet reads failed: %d of %d (%d without an answer)", failed, read, unknown)
}

// tailRead reads the last 64 KB of a Usenet release; known is false when the read says
// nothing about the release.
func (j *Job) tailRead(ctx context.Context, id string) (ok, known bool) {
	ref, found := j.d.Usenet.Info(id)
	serve := j.d.Usenet.Serve(id)
	if !found || serve == nil {
		return false, false
	}
	j.readsMu.Lock()
	j.readsInFlight[id] = true
	j.readsMu.Unlock()
	defer func() {
		j.readsMu.Lock()
		delete(j.readsInFlight, id)
		j.readsMu.Unlock()
	}()
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	off := max(0, (ref.Size-tailRead)/4096*4096)
	err := serve(rctx, off, tailRead, io.Discard)
	switch {
	case err == nil:
		return true, true
	case errors.Is(err, usenet.ErrNoArticle), errors.Is(err, usenet.ErrStrayArticle):
		return false, true
	}
	return false, false
}

// RecordUsenetFailure is the Usenet store's missing-article hook (usenetstore.HealthRecorder):
// a read that met an article on no server counts as a failed read, once an hour per release,
// and never twice for the job's own read.
func (j *Job) RecordUsenetFailure(id string) {
	id = strings.ToLower(id)
	now := j.d.Now()
	j.readsMu.Lock()
	if j.readsInFlight[id] || now.Sub(j.hookSeen[id]) < time.Hour {
		j.readsMu.Unlock()
		return
	}
	j.hookSeen[id] = now
	j.readsMu.Unlock()
	if j.d.DB != nil {
		_ = j.d.DB.AddRead(id, now, false)
	}
	j.source.invalidate()
}

// readLows reads 8 MiB from the middle of the largest file of low releases (at most 2 seeders
// in the latest scrape only), as refile-dead.py --health did: LowReadsPerRun of them, a third
// films, 4 at a time, 60 s each. A failed read counts as a failure (metadata_failures), so
// upstream's threshold condemns a release that keeps failing; a read that arrives clears it.
// pickLows decides which: every low release gets its turn, and one that failed is read again
// until it is condemned or answers. Each read is stored (release_health "read") for the order.
func (j *Job) readLows(ctx context.Context, cfg Config, m *measured) {
	if j.d.ReadRange == nil || cfg.LowReadsPerRun <= 0 {
		return
	}
	var films, others []string
	for h, f := range m.findings {
		if f.Verdict != Low || (j.d.Playing != nil && j.d.Playing(h)) {
			continue
		}
		if m.byHash[h][0].kind == "movie" {
			films = append(films, h)
		} else {
			others = append(others, h)
		}
	}
	fails, err := j.d.DB.MetadataFailureCounts()
	if err != nil {
		j.logf("WARNING: could not read the failure counters: %v", err)
		fails = map[string]int{}
	}
	lastRead := func(h string) int64 {
		if hh := m.histories[h]; hh != nil && len(hh.Reads) > 0 {
			return hh.Reads[len(hh.Reads)-1].At
		}
		return 0
	}
	lows := len(films) + len(others)
	nFilms := min(len(films), max(1, cfg.LowReadsPerRun/3))
	films = pickLows(films, nFilms, fails, lastRead)
	others = pickLows(others, min(len(others), cfg.LowReadsPerRun-len(films)), fails, lastRead)
	picked := append(films, others...)
	again := 0
	for _, h := range picked {
		if fails[h] > 0 {
			again++
		}
	}
	work := make(chan string)
	var wg sync.WaitGroup
	var mu sync.Mutex
	failed := 0
	for range readWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for h := range work {
				r := largest(m.byHash[h])
				rctx, cancel := context.WithTimeout(ctx, readTimeout)
				off := max(0, r.Size/2/(1<<20)*(1<<20))
				_, err := j.d.ReadRange(rctx, h, r.FileIndex, off, make([]byte, middleRead))
				cancel()
				if ctx.Err() != nil {
					return
				}
				_ = j.d.DB.AddRead(h, j.d.Now(), err == nil)
				if err == nil {
					if !cfg.DryRun {
						_ = j.d.DB.ClearMetadataFailure(h)
					}
					continue
				}
				mu.Lock()
				failed++
				mu.Unlock()
				j.logf("  low %s: 8 MiB from the middle did not arrive: %s", h[:8], errString(err))
				if !cfg.DryRun {
					if err := j.d.DB.RecordMetadataFailure(h); err != nil {
						j.logf("WARNING: could not count the failure of %s: %v", h[:8], err)
					}
				}
			}
		}()
	}
	for _, h := range picked {
		if ctx.Err() != nil {
			break
		}
		work <- h
	}
	close(work)
	wg.Wait()
	j.logf("  low releases read %d of %d (%d again after a failure), failed %d",
		len(picked), lows, again, failed)
}

// pickLows chooses n of the low releases hashes to read this run. First those with a
// failure on their counter (a failed read, or a playback or scan that got nothing), the most
// failed first, so a dying release reaches upstream's threshold (DeadReleaseFailures failures
// over DeadReleaseSpan) in about a day; they take at most half of n, so the rotation goes on.
// Then the rest by their last read, never read first: every low release gets its turn. The
// first version took the first n in hash order, so the same releases were read every run and
// those further down the order never were (2026-12-06: in six runs no failed read had a hash
// past 8; a dead film starting d1 was never read).
func pickLows(hashes []string, n int, fails map[string]int, lastRead func(string) int64) []string {
	if n <= 0 {
		return nil
	}
	var retry, rest []string
	for _, h := range hashes {
		if fails[h] > 0 {
			retry = append(retry, h)
		} else {
			rest = append(rest, h)
		}
	}
	sort.Slice(retry, func(a, b int) bool {
		if fails[retry[a]] != fails[retry[b]] {
			return fails[retry[a]] > fails[retry[b]]
		}
		return retry[a] < retry[b]
	})
	sort.Slice(rest, func(a, b int) bool {
		x, y := lastRead(rest[a]), lastRead(rest[b])
		if x != y {
			return x < y
		}
		return rest[a] < rest[b]
	})
	nRetry := min(len(retry), max(1, n/2))
	out := append([]string{}, retry[:nRetry]...)
	out = append(out, rest[:min(len(rest), n-len(out))]...)
	// Slots the rotation could not fill go back to the failed ones.
	if len(out) < n && nRetry < len(retry) {
		out = append(out, retry[nRetry:min(len(retry), nRetry+n-len(out))]...)
	}
	return out
}

func largest(rows []row) row {
	best := rows[0]
	for _, r := range rows[1:] {
		if r.Size > best.Size {
			best = r
		}
	}
	return best
}

// report logs swarm-health.py's report and its summary line.
func (j *Job) report(m *measured) {
	type key struct {
		kind string
		v    Verdict
	}
	counts := map[key]int{}
	total := map[Verdict]int{}
	worst := map[string]int{}
	for h, f := range m.findings {
		for _, r := range m.byHash[h] {
			counts[key{r.kind, f.Verdict}]++
			total[f.Verdict]++
			name := r.folder
			if name == "" {
				name = filepath.Base(r.Path)
			}
			worst[name]++
		}
	}
	j.logf("unhealthy stubs by library:")
	for _, kind := range []string{"movie", "tv", "anime"} {
		j.logf("  %-6s dead %5d  thin %5d  slow %5d  low %5d", kind,
			counts[key{kind, Dead}], counts[key{kind, Thin}], counts[key{kind, Slow}], counts[key{kind, Low}])
	}
	names := make([]string, 0, len(worst))
	for n := range worst {
		names = append(names, n)
	}
	sort.Slice(names, func(a, b int) bool {
		if worst[names[a]] != worst[names[b]] {
			return worst[names[a]] > worst[names[b]]
		}
		return names[a] < names[b]
	})
	j.logf("most unhealthy stubs:")
	for _, n := range names[:min(20, len(names))] {
		j.logf("  %5d  %s", worst[n], n)
	}
	j.summary("swarm health: %d stubs, dead %d, thin %d, slow %d, low %d (unconfirmed)",
		len(m.rows), total[Dead], total[Thin], total[Slow], total[Low])
}

// badHashes reads the configured list of releases never to replace or file.
func badHashes(path string) map[string]bool {
	out := map[string]bool{}
	if path == "" {
		return out
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	// One hash per line, then an optional note ("<hash> what the release really holds");
	// a line starting with # is a comment.
	for _, l := range strings.Split(string(data), "\n") {
		f := strings.Fields(l)
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		out[strings.ToLower(f[0])] = true
	}
	return out
}
