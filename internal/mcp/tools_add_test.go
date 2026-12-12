package mcp

import (
	"context"
	"strings"
	"testing"
	"time"

	"tiramisu/internal/config"
	"tiramisu/internal/library"
	"tiramisu/internal/syncer/engines"
)

// addOnlyLibrary answers Add with a copy of resp; the other methods are not called.
type addOnlyLibrary struct {
	Library
	resp library.AddResponse
}

func (l addOnlyLibrary) Add(context.Context, library.AddRequest) (*library.AddResponse, error) {
	r := l.resp
	return &r, nil
}
func (l addOnlyLibrary) LocalChange(string, bool) error { return nil }

// add_release files the user's choice either way, and says so when its speed probe was slow.
func TestAddReleaseWarnsOfASlowProbe(t *testing.T) {
	var probed []string
	engines.SetCandidateProbe(func(_ context.Context, hash string, _ int, _ int64) (string, error) {
		probed = append(probed, hash)
		if hash == "slow" {
			return "reads waited 40% of the time", nil
		}
		return "", nil
	})
	t.Cleanup(func() { engines.SetCandidateProbe(nil) })

	for _, tc := range []struct {
		hash    string
		present bool
		warn    bool
		probes  int
	}{
		{"slow", false, true, 1},
		{"fast", false, false, 1},
		{"slow", true, false, 0}, // nothing new filed: no probe
	} {
		probed = nil
		lib := addOnlyLibrary{resp: library.AddResponse{Hash: tc.hash, Type: "movie", AlreadyPresent: tc.present,
			Files: []library.AddedFile{{FileIndex: 1, Size: 1 << 30}}}}
		s, _ := newServer(Deps{Library: lib, Config: func() *config.Config { return &config.Config{} }})
		res, started, err := s.addRelease(context.Background(), nil, AddInput{Hash: tc.hash, Type: "movie", Title: "Film", Year: 2020})
		if err != nil || res != nil {
			t.Fatalf("%s: %v %+v", tc.hash, err, res)
		}
		snap, err := s.jobs.Wait(context.Background(), started.JobID, 5*time.Second)
		if err != nil || snap.Err != nil {
			t.Fatalf("%s: %v %v", tc.hash, err, snap.Err)
		}
		r := snap.Result.(*library.AddResponse)
		if got := strings.Contains(r.Warning, "speed probe was slow"); got != tc.warn {
			t.Errorf("%s (present %v): warning %q", tc.hash, tc.present, r.Warning)
		}
		if len(probed) != tc.probes {
			t.Errorf("%s (present %v): probes %v", tc.hash, tc.present, probed)
		}
	}
}
