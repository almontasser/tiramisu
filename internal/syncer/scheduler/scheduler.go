package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// ErrAlreadyRunning is returned when TriggerRun is called on a job that is already running.
var ErrAlreadyRunning = errors.New("job already running")

// ErrBusy is returned when TriggerRun is called on a job that must not run
// alongside one that is running.
var ErrBusy = errors.New("cannot run while another job of its group is running")

// JobState tracks the runtime state of a scheduled job.
type JobState struct {
	LastRun    time.Time `json:"last_run,omitempty"`
	NextRun    time.Time `json:"next_run,omitempty"`
	Running    bool      `json:"running"`
	LastError  string    `json:"last_error,omitempty"`
	LastStatus string    `json:"last_status,omitempty"`
	HeldBy     string    `json:"held_by,omitempty"` // the library master holding the job; never stored
}

// Syncer is the interface all sync engines must implement.
type Syncer interface {
	Name() string
	Run(ctx context.Context) error
}

// ErrNotRunning is returned when StopJob is called on a job that is not running.
var ErrNotRunning = errors.New("job not running")

// exclusionGroups names the jobs that must never run at the same time. The TV
// and anime jobs are one engine over two trees, and each run's cleanup deletes
// the stubs and torrents that the registry it loaded does not list, which would
// include the other run's newest.
// The health job replaces episodes through the same engine, so it joins them.
var exclusionGroups = map[string]string{"tv": "series", "anime": "series", "health": "series"}

// Scheduler manages scheduled and manual sync jobs.
type Scheduler struct {
	cfg     func() SchedulerConfig
	jobs    map[string]Syncer
	state   *StateStore
	mu      sync.Mutex
	cancels map[string]context.CancelFunc
	after   atomic.Pointer[func(name string)]
	hold    atomic.Pointer[func() string]
	ended   chan struct{} // closed and replaced when a job ends (guarded by mu)
}

// jobEnded wakes whoever waits for jobs to stop.
func (s *Scheduler) jobEnded() {
	s.mu.Lock()
	if s.ended != nil {
		close(s.ended)
	}
	s.ended = make(chan struct{})
	s.mu.Unlock()
}

func (s *Scheduler) endedCh() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended == nil {
		s.ended = make(chan struct{})
	}
	return s.ended
}

// SetAfterJob runs f after every job, whatever its outcome.
func (s *Scheduler) SetAfterJob(f func(name string)) { s.after.Store(&f) }

// SchedulerConfig mirrors the config.go struct to avoid import cycles.
type SchedulerConfig struct {
	Enabled       bool
	MoviesSync    DailyJobConfig
	TVSync        DailyJobConfig
	AnimeSync     DailyJobConfig
	MusicSync     DailyJobConfig
	WatchlistSync WatchlistSyncConfig
	TVFeed        DailyJobConfig
	Health        DailyJobConfig
}

// DailyJobConfig mirrors config.go.
type DailyJobConfig struct {
	Enabled    bool
	DaysOfWeek []int
	Hour       int
	Minute     int
	// IntervalHours, above zero, runs the job every that many hours instead of
	// on DaysOfWeek at Hour:Minute. IntervalMinutes does the same in minutes and wins.
	IntervalHours   int
	IntervalMinutes int
}

// interval is the job's interval schedule, 0 when it runs on days of the week.
func (j DailyJobConfig) interval() time.Duration {
	if j.IntervalMinutes > 0 {
		return time.Duration(j.IntervalMinutes) * time.Minute
	}
	return time.Duration(max(j.IntervalHours, 0)) * time.Hour
}

// WatchlistSyncConfig mirrors config.go.
type WatchlistSyncConfig struct {
	Enabled       bool
	IntervalHours int
}

// New creates a Scheduler. cfg is read on every tick, so a schedule saved from
// the control panel applies within a minute, without a restart.
func New(cfg func() SchedulerConfig, jobs map[string]Syncer, store JobStore, logf func(string, ...any)) *Scheduler {
	ss := NewStateStore(store, logf)

	s := &Scheduler{
		cfg:     cfg,
		jobs:    jobs,
		state:   ss,
		cancels: make(map[string]context.CancelFunc),
	}

	// Pre-populate trackers for all jobs and reset stale running state
	for name := range jobs {
		jt := ss.Tracker(name)
		jt.SetRunning(false) // Reset stale running state from previous run
	}

	// Calculate initial NextRun times
	s.updateNextRuns(cfg(), nil)

	return s
}

// Run starts the scheduler loop. Blocks until stop is closed. Jobs start on
// their own only while the configuration has the scheduler enabled.
func (s *Scheduler) Run(stop <-chan struct{}) {
	logger := log.New(os.Stdout, "[Scheduler] ", log.LstdFlags)
	logger.Printf("started (tick=60s)")

	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			logger.Printf("stopping")
			s.state.Save()
			return
		case <-ticker.C:
			s.tick()
		}
	}
}

// TriggerRun starts a job immediately. It returns ErrAlreadyRunning if the job
// is already running, and ErrBusy if a job it must not overlap is.
func (s *Scheduler) TriggerRun(name string) error {
	syncer, ok := s.jobs[name]
	if !ok {
		return fmt.Errorf("unknown job: %s", name)
	}
	if s.heldBy(name) != "" {
		return ErrHeld
	}

	jt := s.state.Tracker(name)
	s.mu.Lock()
	if other := s.conflicting(name); other != "" {
		s.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrBusy, other)
	}
	// Check and set in one step: two requests at once must not both start the job.
	if !jt.TryStart() {
		s.mu.Unlock()
		return ErrAlreadyRunning
	}
	s.mu.Unlock()

	s.state.Save()
	s.start(name, syncer, jt)
	return nil
}

// StopJob cancels a running job. Returns ErrNotRunning if the job is not running.
func (s *Scheduler) StopJob(name string) error {
	s.mu.Lock()
	cancel, ok := s.cancels[name]
	s.mu.Unlock()

	if !ok {
		return ErrNotRunning
	}

	cancel()
	log.Printf("[Scheduler] %s stop requested", name)
	return nil
}

// Status returns a snapshot of all job states.
func (s *Scheduler) Status() map[string]JobState {
	st := s.state.Status()
	for name, js := range st {
		js.HeldBy = s.heldBy(name)
		st[name] = js
	}
	return st
}

// conflicting returns a running job that name must not overlap, or "". The
// caller holds s.mu.
func (s *Scheduler) conflicting(name string) string {
	group := exclusionGroups[name]
	if group == "" {
		return ""
	}
	for other := range s.jobs {
		if other != name && exclusionGroups[other] == group && s.state.Tracker(other).Snapshot().Running {
			return other
		}
	}
	return ""
}

func (s *Scheduler) tick() {
	cfg := s.cfg()
	blocked := map[string]bool{}
	if cfg.Enabled {
		names := make([]string, 0, len(s.jobs))
		for name := range s.jobs {
			names = append(names, name)
		}
		sort.Strings(names)

		for _, name := range names {
			jt := s.state.Tracker(name)
			if s.heldBy(name) != "" || !shouldRun(cfg, name, jt.Snapshot()) {
				continue
			}

			s.mu.Lock()
			if s.conflicting(name) != "" {
				// Still due on the next tick, so it starts once the other finishes.
				// Its NextRun stays put: advancing it would make a daily job wait
				// for tomorrow.
				blocked[name] = true
				s.mu.Unlock()
				continue
			}
			// A TriggerRun may have started it since the snapshot.
			if !jt.TryStart() {
				s.mu.Unlock()
				continue
			}
			s.mu.Unlock()
			s.start(name, s.jobs[name], jt)
		}
	}

	s.updateNextRuns(cfg, blocked)
	s.state.Save()
}

// jobConfig is the schedule of one job. The watchlist job only ever runs on an
// interval, so its config is expressed as an interval schedule.
func jobConfig(cfg SchedulerConfig, name string) (DailyJobConfig, bool) {
	switch name {
	case "movies":
		return cfg.MoviesSync, true
	case "tv":
		return cfg.TVSync, true
	case "anime":
		return cfg.AnimeSync, true
	case "music":
		return cfg.MusicSync, true
	case "watchlist":
		return DailyJobConfig{Enabled: cfg.WatchlistSync.Enabled, IntervalHours: cfg.WatchlistSync.IntervalHours}, true
	case "tv_feed":
		return cfg.TVFeed, true
	case "health":
		return cfg.Health, true
	}
	return DailyJobConfig{}, false
}

func shouldRun(cfg SchedulerConfig, name string, state JobState) bool {
	if state.Running {
		return false
	}
	job, ok := jobConfig(cfg, name)
	if !ok {
		return false
	}
	if every := job.interval(); every > 0 {
		return shouldRunInterval(state, job.Enabled, every)
	}
	return shouldRunDaily(state, job.Enabled, job.DaysOfWeek, job.Hour, job.Minute)
}

func shouldRunDaily(state JobState, enabled bool, daysOfWeek []int, hour, minute int) bool {
	if !enabled {
		return false
	}

	now := time.Now()
	if !state.NextRun.IsZero() && now.Before(state.NextRun) {
		return false
	}

	daySet := make(map[int]bool)
	for _, d := range daysOfWeek {
		daySet[d] = true
	}

	today := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, now.Location())
	if !daySet[int(today.Weekday())] {
		return false
	}

	if now.Before(today) {
		return false
	}

	if !state.LastRun.IsZero() {
		lastDay := time.Date(state.LastRun.Year(), state.LastRun.Month(), state.LastRun.Day(), 0, 0, 0, 0, now.Location())
		todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
		if !lastDay.Before(todayStart) {
			return false
		}
	}

	return true
}

// shouldRunInterval measures the interval from the end of the last run, so a
// run that takes longer than its interval is followed by the next one at once,
// never overlapped by it.
func shouldRunInterval(state JobState, enabled bool, every time.Duration) bool {
	if !enabled || every <= 0 {
		return false
	}

	if state.LastRun.IsZero() {
		return true
	}

	return time.Since(state.LastRun) >= every
}

// start registers the job's cancel before it runs, so a stop sent right after the run
// request finds it.
func (s *Scheduler) start(name string, syncer Syncer, jt *JobTracker) {
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.cancels[name] = cancel
	s.mu.Unlock()
	go s.runJob(ctx, cancel, syncer, jt)
}

func (s *Scheduler) forget(name string) {
	s.mu.Lock()
	delete(s.cancels, name)
	s.mu.Unlock()
}

func (s *Scheduler) runJob(ctx context.Context, cancel context.CancelFunc, syncer Syncer, jt *JobTracker) {
	name := syncer.Name()
	released := false // once true, a newer run may own the cancel and the running flag
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[Scheduler] %s PANIC: %v", name, r)
			if !released {
				s.forget(name)
				jt.SetRunning(false)
				s.jobEnded()
			}
			jt.SetStatus("failed", fmt.Sprintf("panic: %v", r))
			s.state.Save()
		}
	}()

	// Checked again here, after the cancel is registered: a hold that came since the first check
	// found no job to stop.
	if master := s.heldBy(name); master != "" {
		s.forget(name)
		jt.SetRunning(false)
		released = true
		jt.SetStatus("held", "")
		s.state.Save()
		cancel()
		s.jobEnded()
		log.Printf("[Scheduler] %s held by the library master %s", name, master)
		return
	}
	s.state.Save()
	log.Printf("[Scheduler] %s started", name)
	defer cancel()

	err := syncer.Run(ctx)

	// Before running goes false: a run started after that registers its own cancel.
	s.forget(name)
	jt.SetRunning(false)
	released = true
	defer s.jobEnded()
	if err != nil && ctx.Err() == nil {
		log.Printf("[Scheduler] %s failed: %v", name, err)
		jt.SetStatus("failed", err.Error())
	} else if master := s.heldBy(name); ctx.Err() != nil && master != "" {
		log.Printf("[Scheduler] %s stopped: held by the library master %s", name, master)
		jt.SetStatus("held", "")
	} else if ctx.Err() != nil {
		log.Printf("[Scheduler] %s stopped by user", name)
		jt.SetStatus("stopped", "")
	} else {
		log.Printf("[Scheduler] %s completed", name)
		jt.SetStatus("ok", "")
	}

	s.state.Save()
	if f := s.after.Load(); f != nil {
		(*f)(name)
	}
}

// updateNextRuns recomputes every job's NextRun except the blocked ones: those
// were due this tick but deferred for a conflicting job, and stay due.
func (s *Scheduler) updateNextRuns(cfg SchedulerConfig, blocked map[string]bool) {
	for name := range s.jobs {
		if blocked[name] {
			continue
		}
		jt := s.state.Tracker(name)
		state := jt.Snapshot()

		var next time.Time
		if job, ok := jobConfig(cfg, name); ok && job.Enabled {
			if every := job.interval(); every > 0 {
				next = state.LastRun.Add(every)
			} else {
				next = nextRunTime(job.Enabled, job.DaysOfWeek, job.Hour, job.Minute)
			}
		}

		if !next.Equal(state.NextRun) {
			jt.SetNextRun(next)
		}
	}
}

func nextRunTime(enabled bool, daysOfWeek []int, hour, minute int) time.Time {
	if !enabled {
		return time.Time{}
	}

	now := time.Now()
	daySet := make(map[int]bool)
	for _, d := range daysOfWeek {
		daySet[d] = true
	}

	for offset := 0; offset < 8; offset++ {
		candidate := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, now.Location()).AddDate(0, 0, offset)
		if offset == 0 {
			if candidate.After(now) && daySet[int(candidate.Weekday())] {
				return candidate
			}
			continue
		}
		if daySet[int(candidate.Weekday())] {
			return candidate
		}
	}

	return time.Time{}
}

// --- StateStore (embedded to avoid import cycles with engines) ---

// JobStore keeps each job's state as a JSON document: the state DB.
type JobStore interface {
	SchedulerJobs() (map[string][]byte, error)
	SaveSchedulerJobs(map[string][]byte) error
}

// StateStore holds the jobs' state and persists it to the JobStore.
type StateStore struct {
	store JobStore
	logf  func(string, ...any)
	mu    sync.Mutex
	jobs  map[string]*JobTracker
}

// NewStateStore loads the stored state; a store that cannot be read starts empty.
func NewStateStore(store JobStore, logf func(string, ...any)) *StateStore {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	ss := &StateStore{store: store, logf: logf, jobs: make(map[string]*JobTracker)}
	if store == nil {
		return ss
	}
	docs, err := store.SchedulerJobs()
	if err != nil {
		logf("[Scheduler] WARNING: cannot read the job state: %v", err)
		return ss
	}
	for name, doc := range docs {
		var js JobState
		if err := json.Unmarshal(doc, &js); err != nil {
			logf("[Scheduler] WARNING: job %s state unreadable: %v", name, err)
			continue
		}
		ss.jobs[name] = &JobTracker{state: js}
	}
	return ss
}

// Tracker returns the JobTracker for a named job, creating if needed.
func (ss *StateStore) Tracker(name string) *JobTracker {
	ss.mu.Lock()
	defer ss.mu.Unlock()

	if jt, ok := ss.jobs[name]; ok {
		return jt
	}
	jt := &JobTracker{}
	ss.jobs[name] = jt
	return jt
}

// Status returns a snapshot of all job states.
func (ss *StateStore) Status() map[string]JobState {
	ss.mu.Lock()
	defer ss.mu.Unlock()

	result := make(map[string]JobState)
	for name, jt := range ss.jobs {
		result[name] = jt.Snapshot()
	}
	return result
}

// Save persists all job states.
func (ss *StateStore) Save() error {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.store == nil {
		return nil
	}
	docs := make(map[string][]byte, len(ss.jobs))
	for name, jt := range ss.jobs {
		js := jt.Snapshot()
		doc, err := json.Marshal(js)
		if err != nil {
			return fmt.Errorf("marshal state: %w", err)
		}
		docs[name] = doc
	}
	if err := ss.store.SaveSchedulerJobs(docs); err != nil {
		ss.logf("[Scheduler] WARNING: cannot save the job state: %v", err)
		return err
	}
	return nil
}

// JobTracker is a thread-safe view of a single job's state.
type JobTracker struct {
	mu    sync.Mutex
	state JobState
}

// TryStart sets running and reports true, or reports false when it was already set.
func (jt *JobTracker) TryStart() bool {
	jt.mu.Lock()
	defer jt.mu.Unlock()
	if jt.state.Running {
		return false
	}
	jt.state.Running = true
	return true
}

// SetRunning updates the running flag.
func (jt *JobTracker) SetRunning(running bool) {
	jt.mu.Lock()
	defer jt.mu.Unlock()
	jt.state.Running = running
}

// SetStatus updates the last status and error.
func (jt *JobTracker) SetStatus(status, errMsg string) {
	jt.mu.Lock()
	defer jt.mu.Unlock()
	jt.state.LastStatus = status
	jt.state.LastError = errMsg
	jt.state.LastRun = time.Now()
}

// SetNextRun updates the next scheduled run time.
func (jt *JobTracker) SetNextRun(next time.Time) {
	jt.mu.Lock()
	defer jt.mu.Unlock()
	jt.state.NextRun = next
}

// Snapshot returns a copy of the current state.
func (jt *JobTracker) Snapshot() JobState {
	jt.mu.Lock()
	defer jt.mu.Unlock()
	return jt.state
}

// Job returns the syncer registered under name, nil when there is none.
func (s *Scheduler) Job(name string) Syncer {
	if s == nil {
		return nil
	}
	return s.jobs[name]
}

// Held names the library master holding job name, "" when it may run.
func (s *Scheduler) Held(name string) string {
	if s == nil {
		return ""
	}
	return s.heldBy(name)
}
