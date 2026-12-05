package mediaserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

// AudioTrack is one audio stream Jellyfin probed: its language tag as stored ("eng", "en-US",
// "" when untagged) and its title.
type AudioTrack struct {
	Language string `json:"language,omitempty"`
	Title    string `json:"title,omitempty"`
}

// AudioInfo is what Jellyfin knows of a stub's audio: its tracks, a film's original language
// (TMDB's) and an episode's series.
type AudioInfo struct {
	Tracks           []AudioTrack `json:"tracks"`
	OriginalLanguage string       `json:"orig,omitempty"`
	SeriesID         string       `json:"series,omitempty"`
}

// AudioTracks returns the audio streams Jellyfin probed for each stub path it holds, for the
// health job's undub pass. Items are asked by id (ids=, which a plain listing would collapse
// into box sets or hide when private), in batches as VideoSizes asks. A path with no item, or
// no audio stream yet, is left out; an error means Jellyfin did not answer.
func (r *Reporter) AudioTracks(ctx context.Context, paths []string) (map[string]AudioInfo, error) {
	out := map[string]AudioInfo{}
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
				ID               string `json:"Id"`
				SeriesID         string `json:"SeriesId"`
				OriginalLanguage string `json:"OriginalLanguage"`
				MediaStreams     []struct {
					Type     string `json:"Type"`
					Language string `json:"Language"`
					Title    string `json:"Title"`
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
			info := AudioInfo{OriginalLanguage: it.OriginalLanguage, SeriesID: it.SeriesID}
			for _, s := range it.MediaStreams {
				if s.Type == "Audio" {
					info.Tracks = append(info.Tracks, AudioTrack{Language: s.Language, Title: s.Title})
				}
			}
			if len(info.Tracks) > 0 {
				out[p] = info
			}
		}
	}
	return out, nil
}
