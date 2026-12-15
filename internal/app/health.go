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
	var probe probeFunc
	if reader != nil {
		probe = oneAtATime(speedProbe(reader, sleepCtx, time.Now))
	}
	j := health.New(health.Deps{
		DB: stateDB,
		Config: func() health.Config {
			c := gc()
			return healthConfig(c.Health, c.ChangeBudget, c.TV, c.Movies)
		},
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
	// The filing gate: a torrent candidate of the syncs, the TV feed, Find missing or the health
	// job's passes is filed once a speed probe found it fast enough to play; add_release files
	// the user's choice and warns when its probe is slow (health.filing_probes).
	if probe != nil {
		since := func() time.Time {
			if lr, ok := j.Last(); ok {
				return lr.Started
			}
			return time.Now() // no run known: no probe is recent enough to answer for a torrent
		}
		on := func() bool { return gc().Health.FilingProbes }
		engines.SetCandidateProbe(candidateProbe(probe, stateDB, on, since, usenetStore.Listed, time.Now))
	}
	engines.SetHealthSource(j.Source())
	// Without a state DB there is no budget to keep: the syncs change as upstream does.
	if stateDB != nil {
		engines.SetChangeBudget(j.Budget())
	}
	usenetStore.SetHealth(j)
	return j
}

// healthConfig is the job's configuration. Its caps on replacements of releases slow in their
// speed probes alone are the syncs' caps on replacing a release that still plays in one run.
func healthConfig(c config.HealthConfig, b config.ChangeBudgetConfig, tv, movies config.SyncUpgradeConfig) health.Config {
	return health.Config{
		DryRun:               c.DryRun,
		LowReadsPerRun:       c.LowReadsPerRun,
		BadHashesFile:        c.BadHashesFile,
		Caps:                 metadb.BudgetCaps(b),
		ReplaceMinutes:       c.ReplaceMinutes,
		UpgradeSeasonsPerRun: c.UpgradeSeasonsPerRun,
		ProbesPerRun:         c.ProbesPerRun,
		ProbeEpisodesPerRun:  tv.MaxUpgradesPerRun,
		ProbeFilmsPerRun:     movies.MaxUpgradesPerRun,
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
