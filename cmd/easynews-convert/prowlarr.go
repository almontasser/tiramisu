package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"tiramisu/internal/prowlarr"
)

// prowlarrSearch finds Usenet releases by name through Prowlarr's tagged Usenet indexers.
// internal/prowlarr's free-text search asks torrent indexers only, so the converter sends its
// own requests: the same /api/v1/tag, /api/v1/indexer and /api/v1/search calls, the API key
// in the X-Api-Key header, never in a URL.
type prowlarrSearch struct {
	base, key, tag string
	hc             *http.Client
	pace           *pacer
	fetch          func(ctx context.Context, url string) ([]byte, error) // prowlarr.FetchNZB
	indexers       []int
}

// prowlarrTimeout bounds one Prowlarr request: a search waits on the indexers.
const prowlarrTimeout = 90 * time.Second

func (p *prowlarrSearch) get(ctx context.Context, path string, q url.Values, out any) error {
	ctx, cancel := context.WithTimeout(ctx, prowlarrTimeout)
	defer cancel()
	u := p.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Api-Key", p.key)
	req.Header.Set("Accept", "application/json")
	resp, err := p.hc.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("prowlarr %s: %v", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("prowlarr %s: HTTP %d", path, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// load finds the enabled Usenet indexers carrying the tag. None is an error.
func (p *prowlarrSearch) load(ctx context.Context) ([]string, error) {
	var tags []struct {
		ID    int    `json:"id"`
		Label string `json:"label"`
	}
	if err := p.get(ctx, "/api/v1/tag", nil, &tags); err != nil {
		return nil, err
	}
	tagID := -1
	for _, t := range tags {
		if strings.EqualFold(strings.TrimSpace(t.Label), p.tag) {
			tagID = t.ID
		}
	}
	if tagID < 0 {
		return nil, fmt.Errorf("prowlarr: no tag %q", p.tag)
	}
	var list []struct {
		ID       int    `json:"id"`
		Name     string `json:"name"`
		Enable   bool   `json:"enable"`
		Protocol string `json:"protocol"`
		Tags     []int  `json:"tags"`
	}
	if err := p.get(ctx, "/api/v1/indexer", nil, &list); err != nil {
		return nil, err
	}
	var names []string
	p.indexers = nil
	for _, ix := range list {
		if ix.Enable && strings.EqualFold(ix.Protocol, "usenet") && containsInt(ix.Tags, tagID) {
			p.indexers = append(p.indexers, ix.ID)
			names = append(names, ix.Name)
		}
	}
	if len(p.indexers) == 0 {
		return nil, fmt.Errorf("prowlarr: no enabled Usenet indexer carries the tag %q", p.tag)
	}
	return names, nil
}

func containsInt(xs []int, x int) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// search runs one free-text search on the tagged Usenet indexers, paced.
func (p *prowlarrSearch) search(ctx context.Context, query string) ([]prowlarr.ProwlarrResult, error) {
	if err := p.pace.wait(ctx); err != nil {
		return nil, err
	}
	q := url.Values{"type": {"search"}, "query": {query}, "limit": {"100"}}
	for _, id := range p.indexers {
		q.Add("indexerIds", strconv.Itoa(id))
	}
	var out []prowlarr.ProwlarrResult
	if err := p.get(ctx, "/api/v1/search", q, &out); err != nil {
		return nil, err
	}
	return out, nil
}

var reNonAlnum = regexp.MustCompile(`[^a-z0-9]+`)

// sameName compares release names with case and separators ignored: indexers list a scene
// name with dots where the post may have spaces.
func sameName(a, b string) bool {
	norm := func(s string) string { return strings.Trim(reNonAlnum.ReplaceAllString(strings.ToLower(s), " "), " ") }
	return norm(a) == norm(b)
}

// candidates are the Usenet results named as the post, nearest in size first. An NZB's size
// counts every file it posts (repair files too) in yEnc, so it is at least the video's; one
// under nine tenths of it holds another file.
func candidates(results []prowlarr.ProwlarrResult, name string, size int64) []prowlarr.ProwlarrResult {
	var out []prowlarr.ProwlarrResult
	seen := map[string]bool{}
	for _, r := range results {
		if !r.IsUsenet() || r.DownloadUrl == "" || !sameName(r.Title, name) || seen[r.Guid] {
			continue
		}
		if r.Size > 0 && r.Size < size/10*9 {
			continue
		}
		seen[r.Guid] = true
		out = append(out, r)
	}
	dist := func(r prowlarr.ProwlarrResult) int64 {
		if r.Size <= 0 {
			return 1 << 62
		}
		if d := r.Size - size; d >= 0 {
			return d
		}
		return size - r.Size
	}
	sort.SliceStable(out, func(i, j int) bool { return dist(out[i]) < dist(out[j]) })
	return out
}
