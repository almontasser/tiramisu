package engines

import (
	"strings"
	"sync"
)

// DeadReleaseFailures and DeadReleaseSpan are upstream's failure threshold (movie_go.go), which
// the health job (P13b) reads as dead too.
const (
	DeadReleaseFailures = deadReleaseFailures
	DeadReleaseSpan     = deadReleaseSpan
)

// ChangeBudget is the day's change budget (P13b section 6, change_budget): the health job, the
// sync reaper, the syncs' in-run upgrades and a Library search's replace mode reserve from it
// before they replace, drop or upgrade anything, so a bug or bad data cannot swap the library.
// Filling an absent episode costs nothing. It also says which releases the health job took
// today: the syncs' reaper leaves those alone.
type ChangeBudget interface {
	// Reserve takes one change of a kind (metadb.Budget*); false when the day's cap is spent.
	Reserve(kind string) bool
	// Refund gives back a reserved change that did not happen.
	Refund(kind string)
	// Owned reports a release the health job took today.
	Owned(hash string) bool
	// ReplacedFrom reports a release an episode ("ep:<key>") or film ("film:<imdb>") was
	// replaced from: it is never filed again for it.
	ReplacedFrom(key, hash string) bool
}

var changeBudget struct {
	sync.RWMutex
	b ChangeBudget
}

// SetChangeBudget installs the day's change budget; nil removes it (no limit, as upstream).
func SetChangeBudget(b ChangeBudget) {
	changeBudget.Lock()
	changeBudget.b = b
	changeBudget.Unlock()
}

func installedBudget() ChangeBudget {
	changeBudget.RLock()
	defer changeBudget.RUnlock()
	return changeBudget.b
}

// reserveChange takes one change of kind; true without a budget.
func reserveChange(kind string) bool {
	if b := installedBudget(); b != nil {
		return b.Reserve(kind)
	}
	return true
}

// refundChange gives back one change of kind; nothing for "".
func refundChange(kind string) {
	if b := installedBudget(); b != nil && kind != "" {
		b.Refund(kind)
	}
}

// ownedByHealth reports a release the health job took today.
func ownedByHealth(hash string) bool {
	if b := installedBudget(); b != nil {
		return b.Owned(strings.ToLower(hash))
	}
	return false
}

// GapRetryAfter and GapGroupsPerRun are upstream's gap pacing (tv_reaper.go), which the health
// job's pass over the holes of shows off the air keeps.
const (
	GapRetryAfter   = gapRetryAfter
	GapGroupsPerRun = gapGroupsPerRun
)

// replacedFrom reports a release key was replaced from (ChangeBudget.ReplacedFrom).
func replacedFrom(key, hash string) bool {
	if b := installedBudget(); b != nil && hash != "" {
		return b.ReplacedFrom(key, strings.ToLower(hash))
	}
	return false
}
