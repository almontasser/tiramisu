package mediaserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

// sizesBatch is how many items one request asks Jellyfin for.
const sizesBatch = 100

// VideoSizes returns the width and height of the video Jellyfin probed for each stub path it
// holds, for the health job's backfill (P13b): a release named with no resolution is scored by
// the video it plays. A path Jellyfin holds no item for, or no video stream of, is left out;
// an error means Jellyfin did not answer, and nothing should be concluded.
func (r *Reporter) VideoSizes(ctx context.Context, paths []string) (map[string][2]int, error) {
	out := map[string][2]int{}
	if r == nil || len(paths) == 0 {
		return out, nil
	}
	libs, err := r.client.libraries(ctx)
	if err != nil {
		return nil, err
	}
	byID := map[string]string{}
	var ids []string
	for _, p := range paths {
		got, _ := jellyfinIDs(libs, r.root, p)
		if len(got) == 0 {
			continue
		}
		byID[got[0]] = p // the deepest item: the episode or the movie
		ids = append(ids, got[0])
	}
	for i := 0; i < len(ids); i += sizesBatch {
		batch := ids[i:min(i+sizesBatch, len(ids))]
		resp, err := r.client.send(ctx, http.MethodGet, "/Items?enableImages=false&enableUserData=false&fields=MediaStreams&ids="+
			url.QueryEscape(strings.Join(batch, ",")), nil)
		if err != nil {
			return nil, err
		}
		var body struct {
			Items []struct {
				ID           string `json:"Id"`
				MediaStreams []struct {
					Type   string `json:"Type"`
					Width  int    `json:"Width"`
					Height int    `json:"Height"`
				} `json:"MediaStreams"`
			} `json:"Items"`
		}
		err = json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		for _, it := range body.Items {
			p, ok := byID[strings.ReplaceAll(strings.ToLower(it.ID), "-", "")]
			if !ok {
				continue
			}
			for _, s := range it.MediaStreams {
				if s.Type == "Video" && (s.Width > 0 || s.Height > 0) {
					out[p] = [2]int{s.Width, s.Height}
					break
				}
			}
		}
	}
	return out, nil
}
