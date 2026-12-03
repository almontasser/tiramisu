package app

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"tiramisu/internal/config"
	"tiramisu/internal/health"
	"tiramisu/internal/library"
	"tiramisu/internal/metadb"
	"tiramisu/internal/syncer/engines"
)

var errLibraryNotReady = errors.New("the library is not ready")

// healthJob is the daily health job (P13b); nil until the scheduler is built.
var healthJob *health.Job

// newHealthJob builds the health job over the library manager (set later, at startup) and
// installs its verdicts where the syncs and the Usenet store read them.
func newHealthJob(logsDir string, lib *atomic.Pointer[library.Manager]) *health.Job {
	out := io.Writer(os.Stdout)
	if f, err := os.OpenFile(filepath.Join(logsDir, "health-sync.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644); err == nil {
		out = io.MultiWriter(os.Stdout, f)
	}
	var reader func(ctx context.Context, hash string, fileID int, off int64, p []byte) (int, error)
	if nativeBridge != nil {
		reader = nativeBridge.ReadRange
	}
	j := health.New(health.Deps{
		DB:     stateDB,
		Config: func() health.Config { return healthConfig(gc().Health, gc().ChangeBudget) },
		Library: func(kind string) ([]library.Item, error) {
			m := lib.Load()
			if m == nil {
				return nil, errLibraryNotReady
			}
			return m.List(kind)
		},
		Usenet:    usenetStore,
		ReadRange: reader,
		Playing:   ttffActiveByHash,
		Now:       time.Now,
		Out:       out,
	})
	engines.SetHealthSource(j.Source())
	engines.SetChangeBudget(j.Budget())
	usenetStore.SetHealth(j)
	return j
}

func healthConfig(c config.HealthConfig, b config.ChangeBudgetConfig) health.Config {
	return health.Config{
		DryRun:         c.DryRun,
		LowReadsPerRun: c.LowReadsPerRun,
		BadHashesFile:  c.BadHashesFile,
		Caps:           metadb.BudgetCaps(b),
	}
}
