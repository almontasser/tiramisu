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
	if r == nil {
		return out, nil
	}
	const q = "/Items?Recursive=true&IncludeItemTypes=Series&Fields=Path,DisplayOrder&enableImages=false&enableUserData=false"
	for _, extra := range []string{"", "&Tags=jf-private"} {
		resp, err := r.client.send(ctx, http.MethodGet, q+extra, nil)
		if err != nil {
			return nil, err
		}
		var body struct {
			Items []struct {
				Path         string `json:"Path"`
				DisplayOrder string `json:"DisplayOrder"`
			} `json:"Items"`
		}
		err = json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		for _, it := range body.Items {
			if it.DisplayOrder != "" && it.Path != "" {
				out[path.Base(strings.TrimRight(it.Path, "/"))] = true
			}
		}
	}
	return out, nil
}
