package main

import (
	"encoding/json"
	"os"
	"sort"
	"time"
)

// Outcomes of a post.
const (
	outConverted         = "converted"
	outConvertedProwlarr = "converted-via-prowlarr"
	outNotFound          = "not-found"
	outSizeMismatch      = "size-mismatch"
	outArticlesMissing   = "articles-missing"
	// outLayoutRefused is an NZB that holds no release readable in place: a compressed or
	// encrypted RAR set, a 7z, RAR volumes named at random, several videos.
	outLayoutRefused = "layout-refused"
	outError         = "error"
)

// terminal outcomes are not tried again by a later run unless --only names the post or
// --retry-failed is given; an error is.
func terminal(outcome string) bool {
	switch outcome {
	case outConverted, outConvertedProwlarr, outNotFound, outSizeMismatch, outArticlesMissing, outLayoutRefused:
		return true
	}
	return false
}

func converted(outcome string) bool {
	return outcome == outConverted || outcome == outConvertedProwlarr
}

// record is one post's outcome. It never holds a sig, a download link or a credential.
type record struct {
	ID         string    `json:"id"`
	Title      string    `json:"title,omitempty"`
	Kind       string    `json:"kind"`
	EpisodeKey string    `json:"episode_key,omitempty"`
	Name       string    `json:"name"`
	Size       int64     `json:"size"`
	Outcome    string    `json:"outcome"`
	Detail     string    `json:"detail,omitempty"`
	Match      string    `json:"match,omitempty"`  // how the Easynews search found it
	Posted     string    `json:"posted,omitempty"` // the post's date, as Easynews lists it
	Layout     string    `json:"layout,omitempty"`
	Articles   int       `json:"articles,omitempty"`
	Prowlarr   string    `json:"prowlarr,omitempty"` // what the fallback did
	Seconds    float64   `json:"seconds"`
	At         time.Time `json:"at"`
	Run        int       `json:"run"`
}

type run struct {
	Started   time.Time `json:"started"`
	Ended     time.Time `json:"ended"`
	Seconds   float64   `json:"seconds"`
	Processed int       `json:"processed"`
	Limit     int       `json:"limit,omitempty"`
	Only      []string  `json:"only,omitempty"`
	DryRun    bool      `json:"dry_run,omitempty"`
	Stopped   string    `json:"stopped"` // done, signal, or why the run stopped early
	PostsLeft int       `json:"posts_left"`
	// Pacing is each kind of Easynews request this run sent: spacing, requests, 429s, gaps.
	Pacing map[string]pacing `json:"pacing,omitempty"`
	// Searches counts the posts found by their show season's search and those searched alone.
	Searches *searchStats `json:"searches,omitempty"`
	DateBy   string       `json:"date_group,omitempty"`
	// ProwlarrLane is what the Prowlarr lane did; nil when it was off.
	ProwlarrLane *laneStats `json:"prowlarr_lane,omitempty"`
	Lanes        string     `json:"lanes,omitempty"`
	Notes        []string   `json:"notes,omitempty"`
}

type refile struct {
	ID         string `json:"id"`
	Title      string `json:"title,omitempty"`
	Kind       string `json:"kind"`
	EpisodeKey string `json:"episode_key,omitempty"`
	Name       string `json:"name"`
	Outcome    string `json:"outcome"`
}

// report is cumulative over every run on one STATE copy, rewritten after each post.
type report struct {
	State        string         `json:"state"`
	Runs         []run          `json:"runs"`
	Totals       map[string]int `json:"totals"`
	TotalSeconds float64        `json:"total_seconds"`
	PostsLeft    int            `json:"posts_left"`    // still parked in easynews.json
	NotConverted []refile       `json:"not_converted"` // for the re-file step: terminal failures
	Posts        []record       `json:"posts"`

	path  string
	index map[string]int
}

func loadReport(path, state string) (*report, error) {
	r := &report{State: state, path: path, index: map[string]int{}}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, r); err != nil {
		return nil, err
	}
	r.path, r.State = path, state
	r.index = map[string]int{}
	for i, p := range r.Posts {
		r.index[p.ID] = i
	}
	return r, nil
}

func (r *report) last(id string) (record, bool) {
	i, ok := r.index[id]
	if !ok {
		return record{}, false
	}
	return r.Posts[i], true
}

func (r *report) put(rec record) {
	if i, ok := r.index[rec.ID]; ok {
		r.Posts[i] = rec
		return
	}
	r.index[rec.ID] = len(r.Posts)
	r.Posts = append(r.Posts, rec)
}

// summarize recomputes the totals and the re-file list.
func (r *report) summarize(postsLeft int) {
	r.Totals = map[string]int{}
	r.NotConverted = nil
	for _, p := range r.Posts {
		r.Totals[p.Outcome]++
		if terminal(p.Outcome) && !converted(p.Outcome) {
			r.NotConverted = append(r.NotConverted, refile{ID: p.ID, Title: p.Title, Kind: p.Kind,
				EpisodeKey: p.EpisodeKey, Name: p.Name, Outcome: p.Outcome})
		}
	}
	sort.Slice(r.NotConverted, func(i, j int) bool { return r.NotConverted[i].Name < r.NotConverted[j].Name })
	r.TotalSeconds = 0
	for _, x := range r.Runs {
		r.TotalSeconds += x.Seconds
	}
	r.PostsLeft = postsLeft
}

func (r *report) marshal() ([]byte, error) {
	return json.MarshalIndent(r, "", "  ")
}

// save writes the report through a temp file, mode 600.
func (r *report) save() error {
	data, err := r.marshal()
	if err != nil {
		return err
	}
	if err := os.WriteFile(r.path+".tmp", data, 0o600); err != nil {
		return err
	}
	return os.Rename(r.path+".tmp", r.path)
}
