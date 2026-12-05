package mediaserver

import (
	"context"
	"encoding/json"
	"net/http"
	"path"
	"strings"
)

// EpisodeGroupFolders returns the folders of the series Jellyfin shows in another order than
// TMDB's default seasons (a non-empty DisplayOrder: an episode group, absolute, DVD). Their
// stubs follow that order, so a search by TMDB's default season numbers files the wrong
// episodes; refile-dead.py left them alone for that reason. Private series are listed too.
func (r *Reporter) EpisodeGroupFolders(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	series, err := r.series(ctx)
	if err != nil {
		return nil, err
	}
	for _, it := range series {
		if it.DisplayOrder != "" && it.Path != "" {
			out[path.Base(strings.TrimRight(it.Path, "/"))] = true
		}
	}
	return out, nil
}

// SeriesLanguages returns each series' original language (TMDB's, which Jellyfin returns by
// default) by folder, private series included: the health job's undub pass reads an episode
// against it.
func (r *Reporter) SeriesLanguages(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	series, err := r.series(ctx)
	if err != nil {
		return nil, err
	}
	for _, it := range series {
		if it.OriginalLanguage != "" && it.Path != "" {
			out[path.Base(strings.TrimRight(it.Path, "/"))] = it.OriginalLanguage
		}
	}
	return out, nil
}

type seriesItem struct {
	Path             string `json:"Path"`
	DisplayOrder     string `json:"DisplayOrder"`
	OriginalLanguage string `json:"OriginalLanguage"`
}

// series lists every series, the private ones too (a plain listing hides them).
func (r *Reporter) series(ctx context.Context) ([]seriesItem, error) {
	if r == nil {
		return nil, nil
	}
	const q = "/Items?Recursive=true&IncludeItemTypes=Series&Fields=Path,DisplayOrder&enableImages=false&enableUserData=false"
	var out []seriesItem
	for _, extra := range []string{"", "&Tags=jf-private"} {
		resp, err := r.client.send(ctx, http.MethodGet, q+extra, nil)
		if err != nil {
			return nil, err
		}
		var body struct {
			Items []seriesItem `json:"Items"`
		}
		err = json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		out = append(out, body.Items...)
	}
	return out, nil
}
