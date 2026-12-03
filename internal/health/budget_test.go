package health

import (
	"testing"
	"time"

	"tiramisu/internal/metadb"
)

// The job's budget is change_budget per local day: the cap holds across callers, a new day
// starts afresh, a refund gives a change back, and a cap of 0 allows nothing.
func TestBudgetPerDay(t *testing.T) {
	db := testDB(t)
	c := &clock{now: time.Date(2026, 12, 5, 9, 0, 0, 0, time.Local)}
	caps := metadb.BudgetCaps{Episodes: 2, Films: 0}
	j := New(Deps{DB: db, Config: func() Config { return Config{Caps: caps} }, Now: c.Now})
	b := j.Budget()
	if !b.Reserve(metadb.BudgetEpisodes) || !b.Reserve(metadb.BudgetEpisodes) || b.Reserve(metadb.BudgetEpisodes) {
		t.Fatal("the cap of 2 did not hold")
	}
	b.Refund(metadb.BudgetEpisodes)
	if !b.Reserve(metadb.BudgetEpisodes) {
		t.Fatal("a refund was not given back")
	}
	if b.Reserve(metadb.BudgetFilms) {
		t.Fatal("a cap of 0 allowed a change")
	}
	if b.left(metadb.BudgetEpisodes) != 0 {
		t.Errorf("left %d", b.left(metadb.BudgetEpisodes))
	}
	c.add(24 * time.Hour)
	if !b.Reserve(metadb.BudgetEpisodes) {
		t.Fatal("the next day did not start afresh")
	}
	if err := db.OwnReleases(dayOf(c.Now()), []string{"ABC"}); err != nil {
		t.Fatal(err)
	}
	if !b.Owned("abc") {
		t.Error("a release taken today is not owned")
	}
	c.add(24 * time.Hour)
	if b.Owned("abc") {
		t.Error("yesterday's release is still owned")
	}
}
