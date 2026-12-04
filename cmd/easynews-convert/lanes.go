package main

import (
	"context"
	"fmt"
	"sync"
	"time"

	"tiramisu/internal/prowlarr"
	"tiramisu/internal/usenetstore"
)

// Two lanes convert the run's posts at once. The Easynews lane takes groups from the start of
// the queue, the Prowlarr lane from the end, so they meet in the middle; each group is claimed
// once, under one lock, and never worked on by both. Posts the Prowlarr lane cannot file go
// back to the queue for the Easynews lane alone.

const (
	unitFree     = iota // claimable by either lane
	unitTaken           // a lane has it
	unitReturned        // the Prowlarr lane gave it back: the Easynews lane's alone
)

// unit is a group of posts claimed as one.
type unit struct {
	query string
	posts []usenetstore.Post
	state int
	notes map[string]string // a returned unit: what the Prowlarr lane found, by post id
}

// claims is the run's queue of groups.
type claims struct {
	mu      sync.Mutex
	cond    *sync.Cond
	units   []*unit
	front   int // units before it are all taken
	back    int // units from it on are not free
	pActive int // Prowlarr lane workers still claiming: returns may still come
	closed  bool
}

func newClaims(groups []group, prowlarrWorkers int) *claims {
	cl := &claims{pActive: prowlarrWorkers}
	cl.cond = sync.NewCond(&cl.mu)
	for _, g := range groups {
		cl.units = append(cl.units, &unit{query: g.query, posts: g.posts})
	}
	cl.back = len(cl.units)
	return cl
}

// takeFront claims the first free or returned unit for the Easynews lane. With none left it
// waits while the Prowlarr lane may still give units back; nil when nothing is left or the
// run stopped.
func (cl *claims) takeFront() *unit {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	for {
		if cl.closed {
			return nil
		}
		for cl.front < len(cl.units) && cl.units[cl.front].state == unitTaken {
			cl.front++
		}
		for i := cl.front; i < len(cl.units); i++ {
			if u := cl.units[i]; u.state != unitTaken {
				u.state = unitTaken
				return u
			}
		}
		if cl.pActive == 0 {
			return nil
		}
		cl.cond.Wait()
	}
}

// takeBack claims the last free unit for the Prowlarr lane; nil when none is left.
func (cl *claims) takeBack() *unit {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	if cl.closed {
		return nil
	}
	for cl.back > 0 {
		cl.back--
		if u := cl.units[cl.back]; u.state == unitFree {
			u.state = unitTaken
			return u
		}
	}
	return nil
}

// giveBack queues posts the Prowlarr lane could not file, for the Easynews lane.
func (cl *claims) giveBack(query string, posts []usenetstore.Post, notes map[string]string) {
	if len(posts) == 0 {
		return
	}
	if len(posts) == 1 {
		query = "" // searched alone, as any post alone in its group
	}
	cl.mu.Lock()
	defer cl.mu.Unlock()
	cl.units = append(cl.units, &unit{query: query, posts: posts, state: unitReturned, notes: notes})
	cl.cond.Broadcast()
}

// laneDone is one Prowlarr lane worker done claiming.
func (cl *claims) laneDone() {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	cl.pActive--
	cl.cond.Broadcast()
}

// close ends the claiming: the run stops.
func (cl *claims) close() {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	cl.closed = true
	cl.cond.Broadcast()
}

// laneStats is what the Prowlarr lane did this run.
type laneStats struct {
	mu            sync.Mutex
	Posts         int `json:"posts"` // claimed
	Converted     int `json:"converted"`
	HandedBack    int `json:"handed_back"` // left for the Easynews lane
	GroupSearches int `json:"group_searches"`
	GroupHits     int `json:"group_hits"` // converted from their group's search
	NameSearches  int `json:"name_searches"`
	Failed        int `json:"searches_failed,omitempty"`
}

func (s *laneStats) add(f func(s *laneStats)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

// prowlarrUnit runs one claimed group through Prowlarr: one search for the group when it has
// a query, else (and for a post the group's search names nothing for) one by the post's name.
// A post is filed only from an NZB whose video holds exactly its size; the rest go back to
// the queue. Requests use httpCtx (cut short on a stop), NNTP and the store ctx. A post cut
// short by a stop is neither recorded nor given back: the run is ending.
func (c *converter) prowlarrUnit(httpCtx, ctx context.Context, u *unit, newRec func(usenetstore.Post) record,
	st *laneStats, done func(*job), cl *claims) {
	st.add(func(s *laneStats) { s.Posts += len(u.posts) })
	var group []prowlarr.ProwlarrResult
	listed := false
	if u.query != "" {
		res, err := c.pr.search(httpCtx, u.query)
		if httpCtx.Err() != nil {
			return
		}
		st.add(func(s *laneStats) {
			s.GroupSearches++
			if err != nil {
				s.Failed++
			}
		})
		if err != nil {
			c.logf("[prowlarr] %q: %v; searching each post by name", u.query, err)
		} else {
			listed = true
			group = res
		}
	}
	var left []usenetstore.Post
	notes := map[string]string{}
	for _, p := range u.posts {
		if httpCtx.Err() != nil {
			return
		}
		j := &job{p: p, rec: newRec(p), t0: time.Now()}
		var cands []prowlarr.ProwlarrResult
		how, note := "", ""
		if listed {
			cands = candidates(group, p.Filename, p.Size)
			how, note = "prowlarr group", fmt.Sprintf("group %q: %d results, %d named as the post", u.query, len(group), len(cands))
		}
		if len(cands) == 0 {
			var err error
			var byName string
			cands, byName, err = c.prowlarrByName(httpCtx, p)
			if httpCtx.Err() != nil {
				return
			}
			st.add(func(s *laneStats) {
				s.NameSearches++
				if err != nil {
					s.Failed++
				}
			})
			how = "prowlarr name"
			note = joinNote(note, byName)
		}
		ok := false
		if len(cands) > 0 {
			var more string
			ok, more = c.tryProwlarr(httpCtx, ctx, p, cands, &j.rec)
			note += more
		}
		if ok {
			j.rec.Outcome, j.rec.Match, j.rec.Prowlarr = outConvertedProwlarr, how, note
			st.add(func(s *laneStats) {
				s.Converted++
				if how == "prowlarr group" {
					s.GroupHits++
				}
			})
			done(j)
			continue
		}
		if httpCtx.Err() != nil || ctx.Err() != nil {
			return
		}
		left = append(left, p)
		notes[p.ID] = note
	}
	st.add(func(s *laneStats) { s.HandedBack += len(left) })
	if len(left) > 0 {
		c.logf("[prowlarr] %s: %d of %d posts handed to the Easynews lane", unitName(u), len(left), len(u.posts))
	}
	cl.giveBack(u.query, left, notes)
}

func unitName(u *unit) string {
	if u.query != "" {
		return fmt.Sprintf("%q", u.query)
	}
	return u.posts[0].ID
}

func joinNote(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}
