package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"tiramisu/internal/syncer/engines"
)

type fakeFilms struct {
	check  error
	result *engines.FilmReplaced
	ctx    chan context.Context
}

func (f *fakeFilms) Check(string) (bool, error) { return true, f.check }
func (f *fakeFilms) Replace(ctx context.Context, _ string) (*engines.FilmReplaced, error) {
	f.ctx <- ctx
	return f.result, nil
}

// The Library page's Replace release: the route starts a job with no deadline of its own (it may
// wait for a whole movie sync), and the job's film says what happened.
func TestReplaceFilmRoute(t *testing.T) {
	films := &fakeFilms{result: &engines.FilmReplaced{Title: "Film", Reason: "No other release"}, ctx: make(chan context.Context, 1)}
	s := &server{deps: Deps{Library: addOnlyLibrary{}, Films: films}, jobs: NewJobs(2, time.Minute, time.Minute)}
	mux := http.NewServeMux()
	s.mountREST(mux)
	call := func(method, path, body string) (int, map[string]any) {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		out := map[string]any{}
		json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	code, started := call("POST", "/api/library/replace-film", `{"path":"movies/Film.mkv"}`)
	if code != http.StatusAccepted || started["waiting"] != true {
		t.Fatalf("start: %d %v", code, started)
	}
	if _, limited := (<-films.ctx).Deadline(); limited {
		t.Error("the job has a deadline: a replace queued behind a sync would fail")
	}
	code, job := call("GET", "/api/library/jobs/"+started["job_id"].(string)+"?wait=5", "")
	film, _ := job["film"].(map[string]any)
	if code != http.StatusOK || job["status"] != StatusDone || film["replaced"] != false || film["reason"] != "No other release" {
		t.Errorf("job: %d %v", code, job)
	}

	films.check = errors.New("no such film")
	if code, out := call("POST", "/api/library/replace-film", `{"path":"x"}`); code != http.StatusBadRequest || out["error"] != "no such film" {
		t.Errorf("a refused path: %d %v", code, out)
	}
	s.deps.Films = nil
	if code, _ := call("POST", "/api/library/replace-film", `{"path":"x"}`); code != http.StatusBadRequest {
		t.Errorf("without a replacer: %d", code)
	}
}
