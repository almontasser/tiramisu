package mcp

import (
	"context"
	"testing"
	"time"
)

func finish(t *testing.T, j *Jobs, kind string) string {
	t.Helper()
	job, err := j.Start(kind, func(context.Context) (any, error) { return kind, nil })
	if err != nil {
		t.Fatal(err)
	}
	<-job.done
	return job.ID
}

// Filing from a search starts one add job per release and reads the search each time: past
// the cap, the adds that nobody reads again go first and the search stays.
func TestEvictionKeepsTheSearchAddsReadFrom(t *testing.T) {
	j := NewJobs(5, time.Hour, time.Minute)
	search := finish(t, j, "search")
	for i := 0; i < 30; i++ {
		if _, err := j.Wait(context.Background(), search, 0); err != nil {
			t.Fatalf("add %d: the search is gone: %v", i, err)
		}
		finish(t, j, "add")
	}
	if len(j.jobs) > 5 {
		t.Errorf("%d jobs kept; the cap is 5", len(j.jobs))
	}
}

// A search nobody reads any more is the one dropped, even if it finished last.
func TestEvictionDropsTheJobReadLeastRecently(t *testing.T) {
	j := NewJobs(3, time.Hour, time.Minute)
	a := finish(t, j, "search")
	b := finish(t, j, "search")
	c := finish(t, j, "search")
	time.Sleep(2 * time.Millisecond)
	j.Wait(context.Background(), a, 0)
	j.Wait(context.Background(), b, 0)
	finish(t, j, "search")
	if _, ok := j.jobs[c]; ok {
		t.Error("the search read least recently was kept")
	}
	for _, id := range []string{a, b} {
		if _, ok := j.jobs[id]; !ok {
			t.Errorf("job %s, read recently, was dropped", id)
		}
	}
}

// A finished job expires ttl after its last read, not after it finished.
func TestExpiryCountsFromTheLastRead(t *testing.T) {
	j := NewJobs(10, 50*time.Millisecond, time.Minute)
	id := finish(t, j, "search")
	for i := 0; i < 4; i++ {
		time.Sleep(30 * time.Millisecond)
		if _, err := j.Wait(context.Background(), id, 0); err != nil {
			t.Fatalf("read %d: expired while in use: %v", i, err)
		}
	}
	time.Sleep(80 * time.Millisecond)
	if _, err := j.Wait(context.Background(), id, 0); err == nil {
		t.Error("a job nobody read for longer than the ttl is still there")
	}
}
