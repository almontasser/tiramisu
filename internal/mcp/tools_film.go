package mcp

import (
	"context"
	"errors"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"tiramisu/internal/syncer/engines"
)

// FilmReplacer replaces the release of one film of the library (*engines.FilmReplacer).
type FilmReplacer interface {
	Check(path string) (waiting bool, err error)
	Replace(ctx context.Context, path string) (*engines.FilmReplaced, error)
}

type FilmInput struct {
	Path string `json:"path" jsonschema:"the film's fuse_path or path, as list_library prints it"`
}

type FilmReplaceStarted struct {
	JobID string `json:"job_id"`
	// Waiting: the movie sync or the health job is at work, and the search starts when it ends.
	Waiting bool `json:"waiting"`
}

func (s *server) registerFilm(srv *sdk.Server) {
	sdk.AddTool(srv, &sdk.Tool{
		Name: "replace_movie_release",
		Description: "Search one film of the library for another release, by the movie sync's own rules, and swap it. Nothing is removed first: " +
			"the current release stays until a new one is filed, then it is removed and blacklisted (by hash: the film stays wanted). " +
			"Returns a job_id; the job's film says replaced, or why the current release was kept. waiting=true: it starts when the movie sync in progress ends.",
	}, s.replaceFilm)
}

func (s *server) replaceFilm(_ context.Context, _ *sdk.CallToolRequest, in FilmInput) (*sdk.CallToolResult, FilmReplaceStarted, error) {
	films := s.deps.Films
	if films == nil {
		return errResult(errors.New("replacing a film's release is not available on this node")), FilmReplaceStarted{}, nil
	}
	if err := s.deps.Library.LocalChange("movie", false); err != nil {
		return errResult(err), FilmReplaceStarted{}, nil
	}
	waiting, err := films.Check(in.Path)
	if err != nil {
		return errResult(err), FilmReplaceStarted{}, nil
	}
	// No deadline of the job's own: it may wait for a whole movie sync, and Replace bounds its search.
	job, err := s.jobs.start("replace_film", 0, func(ctx context.Context) (any, error) {
		return films.Replace(ctx, in.Path)
	})
	if err != nil {
		return errResult(err), FilmReplaceStarted{}, nil
	}
	return nil, FilmReplaceStarted{JobID: job.ID, Waiting: waiting}, nil
}
