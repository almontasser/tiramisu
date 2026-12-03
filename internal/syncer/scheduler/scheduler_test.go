package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"
)

// blockingSyncer runs until it is stopped.
type blockingSyncer struct{ name string }

func (b blockingSyncer) Name() string { return b.name }

func (b blockingSyncer) Run(ctx context.Context) error {
	<-ctx.Done()
	return nil
}

func newTestScheduler(t *testing.T, cfg SchedulerConfig, names ...string) *Scheduler {
	t.Helper()
	jobs := map[string]Syncer{}
	for _, n := range names {
		jobs[n] = blockingSyncer{n}
	}
	// No JobStore: the state stays in memory.
	return New(func() SchedulerConfig { return cfg }, jobs, nil, nil)
}

// stop stops a job once its run has registered, and waits for the run to end.
func stop(t *testing.T, s *Scheduler, name string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for s.StopJob(name) != nil {
		if time.Now().After(deadline) {
			t.Errorf("%s never started", name)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	for s.Status()[name].Running || s.Status()[name].LastStatus == "" {
		if time.Now().After(deadline) {
			t.Errorf("%s never stopped", name)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestIntervalJobRunsWhenDue(t *testing.T) {
	cfg := SchedulerConfig{Enabled: true, TVSync: DailyJobConfig{Enabled: true, IntervalHours: 1}}
	if !shouldRun(cfg, "tv", JobState{}) {
		t.Error("a job that never ran should be due")
	}
	if shouldRun(cfg, "tv", JobState{LastRun: time.Now().Add(-30 * time.Minute)}) {
		t.Error("a job that ran 30 minutes ago should not be due")
	}
	if !shouldRun(cfg, "tv", JobState{LastRun: time.Now().Add(-61 * time.Minute)}) {
		t.Error("a job that ran 61 minutes ago should be due")
	}
}

// The control panel used to refuse two jobs on one weekday. The scheduler never did.
func TestDailyJobsShareADay(t *testing.T) {
	job := DailyJobConfig{Enabled: true, DaysOfWeek: []int{int(time.Now().Weekday())}}
	cfg := SchedulerConfig{Enabled: true, MoviesSync: job, TVSync: job, AnimeSync: job}
	for _, name := range []string{"movies", "tv", "anime"} {
		if !shouldRun(cfg, name, JobState{}) {
			t.Errorf("%s should be due today", name)
		}
	}
}

// The TV and anime jobs are one engine over two trees; a run's cleanup would
// delete what the other run just filed.
func TestTVAndAnimeNeverOverlap(t *testing.T) {
	s := newTestScheduler(t, SchedulerConfig{}, "tv", "anime", "movies")

	if err := s.TriggerRun("tv"); err != nil {
		t.Fatal(err)
	}
	if err := s.TriggerRun("anime"); !errors.Is(err, ErrBusy) {
		t.Errorf("anime started beside tv: %v", err)
	}
	if err := s.TriggerRun("movies"); err != nil {
		t.Errorf("movies should run beside tv: %v", err)
	}
	stop(t, s, "tv")
	stop(t, s, "movies")
}

func TestTickDefersTheOverlappingJob(t *testing.T) {
	due := DailyJobConfig{Enabled: true, IntervalHours: 1}
	s := newTestScheduler(t, SchedulerConfig{Enabled: true, TVSync: due, AnimeSync: due}, "tv", "anime")

	s.tick()
	status := s.Status()
	if status["tv"].Running == status["anime"].Running {
		t.Errorf("exactly one of tv and anime should be running: %+v", status)
	}
	for name, st := range status {
		if st.Running {
			stop(t, s, name)
		}
	}
}

func TestDisabledSchedulerStartsNothing(t *testing.T) {
	due := DailyJobConfig{Enabled: true, IntervalHours: 1}
	s := newTestScheduler(t, SchedulerConfig{Enabled: false, MoviesSync: due}, "movies")

	s.tick()
	if s.Status()["movies"].Running {
		stop(t, s, "movies")
		t.Error("a disabled scheduler started a job")
	}
}

// A daily job that comes due while a job it must not overlap is running used to
// have its NextRun moved to tomorrow by the same tick, so it lost the day.
func TestBlockedDailyJobRunsOnceTheBlockerEnds(t *testing.T) {
	slot := time.Now().Truncate(time.Minute)
	anime := DailyJobConfig{Enabled: true, DaysOfWeek: []int{0, 1, 2, 3, 4, 5, 6}, Hour: slot.Hour(), Minute: slot.Minute()}
	s := newTestScheduler(t, SchedulerConfig{Enabled: true, AnimeSync: anime}, "tv", "anime")
	// As the tick before the slot left it.
	s.state.Tracker("anime").SetNextRun(slot)

	if err := s.TriggerRun("tv"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		s.tick()
		if st := s.Status()["anime"]; st.Running || !st.NextRun.Equal(slot) {
			t.Fatalf("tick %d: blocked anime should wait and stay due: %+v", i, st)
		}
	}
	stop(t, s, "tv")

	s.tick()
	if !s.Status()["anime"].Running {
		t.Fatal("anime did not start once tv ended")
	}
	stop(t, s, "anime")

	s.tick()
	if st := s.Status()["anime"]; st.Running || !st.NextRun.After(time.Now()) {
		t.Errorf("anime should run once and its NextRun advance: %+v", st)
	}
}

// interval_minutes runs a job every that many minutes (the TV feed's 15), winning over
// interval_hours; the feed's own job reads it.
func TestIntervalMinutes(t *testing.T) {
	feed := DailyJobConfig{Enabled: true, IntervalMinutes: 15, IntervalHours: 6}
	cfg := SchedulerConfig{TVFeed: feed}
	if !shouldRun(cfg, "tv_feed", JobState{}) {
		t.Error("a feed that never ran is not due")
	}
	if shouldRun(cfg, "tv_feed", JobState{LastRun: time.Now().Add(-14 * time.Minute)}) {
		t.Error("due after 14 minutes")
	}
	if !shouldRun(cfg, "tv_feed", JobState{LastRun: time.Now().Add(-15 * time.Minute)}) {
		t.Error("not due after 15 minutes")
	}
	hourly := DailyJobConfig{Enabled: true, IntervalHours: 1}
	if shouldRun(SchedulerConfig{TVSync: hourly}, "tv", JobState{LastRun: time.Now().Add(-59 * time.Minute)}) {
		t.Error("interval_hours broke")
	}
}
