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
	"tiramisu/internal/libraryview"
	"tiramisu/internal/metadb"
	"tiramisu/internal/syncer/engines"
)

var errLibraryNotReady = errors.New("the library is not ready")

// healthJob is the daily health job (P13b); nil until the scheduler is built.
var healthJob *health.Job

// newHealthJob builds the health job over the library manager (set later, at startup) and
// installs its verdicts where the syncs and the Usenet store read them.
func newHealthJob(logsDir string, lib *atomic.Pointer[library.Manager], tv *engines.HealthTV, movies *engines.HealthMovies) *health.Job {
	out := io.Writer(os.Stdout)
	if f, err := os.OpenFile(filepath.Join(logsDir, "health-sync.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644); err == nil {
		out = io.MultiWriter(os.Stdout, f)
	}
	var reader func(ctx context.Context, hash string, fileID int, off int64, p []byte) (int, error)
	if nativeBridge != nil {
		reader = nativeBridge.ReadRange
	}
	var probe func(ctx context.Context, hash string, fileID int, size int64) (health.ProbeResult, error)
	if reader != nil {
		probe = speedProbe(reader, sleepCtx, time.Now)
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
		Usenet:     usenetStore,
		ReadRange:  reader,
		ProbeSpeed: probe,
		Playing:    ttffActiveByHash,
		Now:        time.Now,
		Out:        out,
		TV:         tv,
		Movies:     movies,
	})
	if jellyfinReporter != nil {
		j.SetVideoSizes(jellyfinReporter.VideoSizes)
		// Audio tracks and the series' original languages, for the undub pass.
		j.SetAudio(jellyfinReporter.AudioTracks, jellyfinReporter.SeriesLanguages)
		// Shows in an episode group's order: never replaced, dropped or upgraded by TMDB's
		// seasons, by the job or a Library replace.
		engines.SetEpisodeGroups(jellyfinReporter.EpisodeGroupFolders)
		// A film whose release name states no resolution is scored at its video's (the movie
		// sync and the film upgrades).
		engines.SetVideoSizes(jellyfinReporter.VideoSizes)
	}
	engines.SetHealthSource(j.Source())
	// Without a state DB there is no budget to keep: the syncs change as upstream does.
	if stateDB != nil {
		engines.SetChangeBudget(j.Budget())
	}
	usenetStore.SetHealth(j)
	return j
}

func healthConfig(c config.HealthConfig, b config.ChangeBudgetConfig) health.Config {
	return health.Config{
		DryRun:               c.DryRun,
		LowReadsPerRun:       c.LowReadsPerRun,
		BadHashesFile:        c.BadHashesFile,
		Caps:                 metadb.BudgetCaps(b),
		UpgradeSeasonsPerRun: c.UpgradeSeasonsPerRun,
		ProbesPerRun:         c.ProbesPerRun,
	}
}

// holeShows is the library view's list of shows with holes, as the health job reads it.
func holeShows(lv *libraryview.View) func() ([]health.HoleShow, error) {
	return func() ([]health.HoleShow, error) {
		shows, err := lv.HoleShows()
		if err != nil {
			return nil, err
		}
		out := make([]health.HoleShow, len(shows))
		for i, s := range shows {
			out[i] = health.HoleShow(s)
		}
		return out, nil
	}
}
