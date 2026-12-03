package health

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Source is the job's verdicts as the sync engines read them (engines.HealthSource): the
// episodes of a season whose release is dead, thin or slow. It is set by every run and, after
// a restart, rebuilt from the stored measurements on first use.
type Source struct {
	job *Job

	mu       sync.Mutex
	built    time.Time
	findings map[string]Finding
	episodes map[string][]string // "<show key>_sNN" -> episode keys
}

// sourceTTL is how long verdicts rebuilt from the tables are kept: playback and failures change
// them between runs.
const sourceTTL = time.Hour

// Source returns the job's verdict source, to install with engines.SetHealthSource.
func (j *Job) Source() *Source { return j.source }

// set installs a run's findings.
func (s *Source) set(m *measured) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.install(m.findings)
}

func (s *Source) invalidate() {
	s.mu.Lock()
	s.built = time.Time{}
	s.mu.Unlock()
}

// install indexes findings by season; the caller holds mu.
func (s *Source) install(findings map[string]Finding) {
	s.findings = findings
	s.episodes = map[string][]string{}
	s.built = s.job.d.Now()
	db := s.job.d.DB
	if db == nil {
		return
	}
	rows, err := db.AllEpisodes()
	if err != nil {
		return
	}
	for _, r := range rows {
		if !findings[strings.ToLower(r.Hash)].Verdict.unhealthy() {
			continue
		}
		if i := strings.LastIndex(r.EpisodeKey, "e"); i > 0 {
			season := r.EpisodeKey[:i] // "<show key>_sNN"
			s.episodes[season] = append(s.episodes[season], r.EpisodeKey)
		}
	}
	for k := range s.episodes {
		sort.Strings(s.episodes[k])
	}
}

// fresh rebuilds the findings from the tables when they are older than sourceTTL; the caller
// holds mu.
func (s *Source) fresh() {
	if !s.built.IsZero() && s.job.d.Now().Sub(s.built) < sourceTTL {
		return
	}
	j := s.job
	if j.d.DB == nil || j.d.Library == nil {
		return
	}
	rows, err := j.rows()
	if err != nil {
		return
	}
	in, err := j.inputs(j.d.Now())
	if err != nil {
		return
	}
	findings := map[string]Finding{}
	for _, r := range rows {
		if r.Hash == "" {
			continue
		}
		if _, done := findings[r.Hash]; done {
			continue
		}
		if f := judge(r.Hash, in.verdictInputs); f.Verdict != "" {
			findings[r.Hash] = f
		}
	}
	s.install(findings)
}

// UnhealthyEpisodes implements engines.HealthSource.
func (s *Source) UnhealthyEpisodes(showKey string, season int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fresh()
	return append([]string(nil), s.episodes[seasonPrefix(showKey, season)]...)
}

// Findings returns the current verdicts of every filed release.
func (s *Source) Findings() map[string]Finding {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fresh()
	out := make(map[string]Finding, len(s.findings))
	for h, f := range s.findings {
		out[h] = f
	}
	return out
}

// Verdict returns a release's verdict, "" when healthy or unknown.
func (s *Source) Verdict(hash string) Verdict {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fresh()
	return s.findings[strings.ToLower(hash)].Verdict
}

func seasonPrefix(showKey string, season int) string {
	return fmt.Sprintf("%s_s%02d", showKey, season)
}
