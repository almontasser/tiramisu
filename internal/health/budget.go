package health

import (
	"time"
)

// Budget is change_budget as the engines reserve from it (engines.ChangeBudget): per local day,
// replacements and drops of episodes and films, and upgrades of each, within the configured caps.
// A cap of 0 allows no change of its kind. A database error refuses the change: the cap is a
// guard, and a guard that cannot be read must not let everything through.
type Budget struct{ job *Job }

// Budget returns the job's change budget, to install with engines.SetChangeBudget.
func (j *Job) Budget() *Budget { return &Budget{job: j} }

func (b *Budget) today() string { return dayOf(b.job.d.Now()) }

func dayOf(t time.Time) string { return t.Format("2006-01-02") }

// Reserve implements engines.ChangeBudget.
func (b *Budget) Reserve(kind string) bool {
	j := b.job
	if j.d.DB == nil {
		return false
	}
	ok, err := j.d.DB.ReserveChange(b.today(), kind, 1, j.d.Config().Caps.Cap(kind))
	if err != nil {
		j.logf("WARNING: change_budget %s: %v", kind, err)
		return false
	}
	return ok
}

// Refund implements engines.ChangeBudget.
func (b *Budget) Refund(kind string) {
	if db := b.job.d.DB; db != nil {
		_ = db.RefundChange(b.today(), kind, 1)
	}
}

// Owned implements engines.ChangeBudget: the health job took the release today.
func (b *Budget) Owned(hash string) bool {
	db := b.job.d.DB
	return db != nil && db.OwnedOn(b.today(), hash)
}

// ReplacedFrom implements engines.ChangeBudget: key was replaced from hash before.
func (b *Budget) ReplacedFrom(key, hash string) bool {
	db := b.job.d.DB
	return db != nil && db.WasReplaced(key, hash)
}

// Used is what the day has spent, by kind.
func (b *Budget) Used() map[string]int {
	if db := b.job.d.DB; db != nil {
		if m, err := db.ChangesUsed(b.today()); err == nil {
			return m
		}
	}
	return map[string]int{}
}

// left is what is left of a kind's budget today.
func (b *Budget) left(kind string) int {
	return max(0, b.job.d.Config().Caps.Cap(kind)-b.Used()[kind])
}
