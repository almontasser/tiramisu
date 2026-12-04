package prowlarr

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// capsTTL is how long the indexers' search capabilities and tags are trusted: they change
// only when an indexer is added, removed, retagged or reconfigured in Prowlarr. capsTimeout
// bounds the fetch. A failed fetch is remembered for capsRetry, so a hung Prowlarr costs one
// capsTimeout per minute instead of one per search.
const (
	capsTTL     = time.Hour
	capsTimeout = 5 * time.Second
	capsRetry   = time.Minute
)

// statusTTL is how long Prowlarr's indexer status (its back-off) is trusted, a failed read
// included; a variable so tests can shorten it.
var statusTTL = time.Minute

// indexerInfo is one enabled indexer of Prowlarr, as a search plans its requests.
type indexerInfo struct {
	ID         int
	Name       string
	Usenet     bool
	Movie      map[string]bool // movie search params, lowercase; empty: no movie search
	TV         map[string]bool // TV search params, lowercase; empty: no TV search
	Categories []int           // top-level categories, for the basic search
	Tags       []int
}

// catalogue is what Prowlarr lists: its enabled indexers and its tags by label.
type catalogue struct {
	indexers []indexerInfo
	tags     map[string]int // lowercase label -> id
}

type indexerResource struct {
	ID           int    `json:"id"`
	Name         string `json:"name"`
	Enable       bool   `json:"enable"`
	Protocol     string `json:"protocol"`
	Tags         []int  `json:"tags"`
	Capabilities struct {
		MovieSearchParams []string `json:"movieSearchParams"`
		TvSearchParams    []string `json:"tvSearchParams"`
		Categories        []struct {
			ID int `json:"id"`
		} `json:"categories"`
	} `json:"capabilities"`
}

type tagResource struct {
	ID    int    `json:"id"`
	Label string `json:"label"`
}

func paramSet(params []string) map[string]bool {
	out := make(map[string]bool, len(params))
	for _, p := range params {
		out[strings.ToLower(p)] = true
	}
	return out
}

// shared is the state every client of one Prowlarr shares: clients are created per caller,
// and what was learned about the indexers must not be learned again per search.
type shared struct {
	capsMu     sync.Mutex
	caps       catalogue
	capsAt     time.Time
	capsFailAt time.Time
	capsErr    error

	idTextMu sync.Mutex
	idText   map[int]*idTextStat // per indexer: does the IMDb id as free text find anything

	statusMu     sync.Mutex
	statusAt     time.Time         // when the indexer status was last read; zero: never
	disabledTill map[int]time.Time // indexer -> end of its back-off in Prowlarr
	statusErr    error             // the last read failed: the status is unknown

	leftOutMu  sync.Mutex
	leftOutKey map[string]string    // what -> the left-out set last logged
	leftOutAt  map[string]time.Time // what -> when
}

var sharedStates sync.Map // URL + "\x00" + API key -> *shared

func sharedFor(cfg ConfigProwlarr) *shared {
	key := cfg.URL + "\x00" + cfg.APIKey
	if s, ok := sharedStates.Load(key); ok {
		return s.(*shared)
	}
	s, _ := sharedStates.LoadOrStore(key, &shared{})
	return s.(*shared)
}

// catalogue returns the cached indexers and tags, refreshing them past capsTTL. An error
// means nothing is known, and the search must not run: there is no fallback to every indexer.
func (c *Client) catalogue(ctx context.Context) (catalogue, error) {
	s := c.shared
	s.capsMu.Lock()
	defer s.capsMu.Unlock()
	if !s.capsAt.IsZero() && time.Since(s.capsAt) < capsTTL {
		return s.caps, nil
	}
	if !s.capsFailAt.IsZero() && time.Since(s.capsFailAt) < capsRetry {
		return catalogue{}, s.capsErr
	}
	caps, err := c.fetchCatalogue(ctx)
	if err != nil {
		s.capsFailAt, s.capsErr = time.Now(), fmt.Errorf("prowlarr: indexers unknown: %w", err)
		return catalogue{}, s.capsErr
	}
	s.caps, s.capsAt, s.capsFailAt = caps, time.Now(), time.Time{}
	// Indexers are probed again with the IMDb id as free text after every refresh.
	s.idTextMu.Lock()
	s.idText = nil
	s.idTextMu.Unlock()
	return caps, nil
}

func (c *Client) getJSON(ctx context.Context, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, capsTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", c.cfg.URL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Api-Key", c.cfg.APIKey)
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: status %d", path, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) fetchCatalogue(ctx context.Context) (catalogue, error) {
	var tags []tagResource
	if err := c.getJSON(ctx, "/api/v1/tag", &tags); err != nil {
		return catalogue{}, err
	}
	var list []indexerResource
	if err := c.getJSON(ctx, "/api/v1/indexer", &list); err != nil {
		return catalogue{}, err
	}
	caps := catalogue{tags: map[string]int{}}
	for _, t := range tags {
		caps.tags[strings.ToLower(strings.TrimSpace(t.Label))] = t.ID
	}
	for _, ix := range list {
		if !ix.Enable {
			continue
		}
		usenet := strings.EqualFold(ix.Protocol, "usenet")
		if !usenet && !strings.EqualFold(ix.Protocol, "torrent") {
			continue
		}
		info := indexerInfo{ID: ix.ID, Name: ix.Name, Usenet: usenet, Tags: ix.Tags,
			Movie: paramSet(ix.Capabilities.MovieSearchParams), TV: paramSet(ix.Capabilities.TvSearchParams)}
		for _, cat := range ix.Capabilities.Categories {
			if cat.ID > 0 && cat.ID < 100000 && cat.ID%1000 == 0 { // the top-level ones; custom ones are 100000 up
				info.Categories = append(info.Categories, cat.ID)
			}
		}
		caps.indexers = append(caps.indexers, info)
	}
	return caps, nil
}

// target is an indexer a search asks, and whether only an extra tag of this search let it in.
type target struct {
	indexerInfo
	extra bool
}

// tagIDs maps labels to tag ids; a label Prowlarr does not know is an error.
func (cat catalogue) tagIDs(labels []string) ([]int, error) {
	var ids []int
	for _, l := range labels {
		id, ok := cat.tags[strings.ToLower(strings.TrimSpace(l))]
		if !ok {
			return nil, fmt.Errorf("prowlarr: no tag %q in Prowlarr", l)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func carriesAny(tags, want []int) bool {
	for _, t := range tags {
		if slices.Contains(want, t) {
			return true
		}
	}
	return false
}

// targets are the enabled indexers carrying one of tags, then those carrying one of extra
// and none of tags. Usenet indexers are left out unless usenet. It fails closed: no tag, a
// tag Prowlarr does not know, or no enabled indexer carrying one is an error, never every
// indexer.
func (cat catalogue) targets(tags, extra []string, usenet bool) ([]target, error) {
	if len(tags) == 0 {
		return nil, fmt.Errorf("prowlarr: no indexer tag is configured (prowlarr.indexer_tags)")
	}
	base, err := cat.tagIDs(tags)
	if err != nil {
		return nil, err
	}
	more, err := cat.tagIDs(extra)
	if err != nil {
		return nil, err
	}
	var out []target
	tagged := 0
	for _, ix := range cat.indexers {
		var t target
		switch {
		case carriesAny(ix.Tags, base):
			t = target{indexerInfo: ix}
		case carriesAny(ix.Tags, more):
			t = target{indexerInfo: ix, extra: true}
		default:
			continue
		}
		tagged++
		if ix.Usenet && !usenet {
			continue
		}
		out = append(out, t)
	}
	if tagged == 0 {
		return nil, fmt.Errorf("prowlarr: no enabled indexer carries the tag %s", strings.Join(append(slices.Clone(tags), extra...), " or "))
	}
	return out, nil
}

// idTextMissLimit is how many searches in which an indexer finds the title by name but
// nothing by its IMDb id it takes to stop sending it the id as free text. Most indexers
// never match an id written in the query (on ours only The Pirate Bay does), and each
// useless query is one more request through the indexer, FlareSolverr included.
const idTextMissLimit = 3

type idTextStat struct{ hits, misses int }

// idTextWorth reports whether the indexer is still worth the IMDb id as free text.
func (s *shared) idTextWorth(id int) bool {
	s.idTextMu.Lock()
	defer s.idTextMu.Unlock()
	st := s.idText[id]
	return st == nil || st.hits > 0 || st.misses < idTextMissLimit
}

// recordIDText scores each indexer's free-text id request: a hit when it returned
// releases, a miss when it answered with none while its title queries in the same search
// found some. A failed request, or an indexer that found nothing either way, says
// nothing about the id search.
func (s *shared) recordIDText(reqs []request, outs []requestOutcome) {
	titleFound := map[int]bool{}
	for i, r := range reqs {
		if !r.idText && !r.byID && len(outs[i].items) > 0 {
			titleFound[r.indexer] = true
		}
	}
	s.idTextMu.Lock()
	defer s.idTextMu.Unlock()
	for i, r := range reqs {
		if !r.idText || !outs[i].answered {
			continue
		}
		hit := len(outs[i].items) > 0
		if !hit && !titleFound[r.indexer] {
			continue
		}
		if s.idText == nil {
			s.idText = map[int]*idTextStat{}
		}
		st := s.idText[r.indexer]
		if st == nil {
			st = &idTextStat{}
			s.idText[r.indexer] = st
		}
		if hit {
			st.hits++
		} else {
			st.misses++
		}
	}
}

// backedOff returns when each indexer Prowlarr lists in its back-off leaves it
// (IndexerStatus.DisabledTill, GET /api/v1/indexerstatus). Prowlarr answers a search sent to
// such an indexer with HTTP 400 (ReleaseSearchService.Dispatch searches only
// IndexerFactory.Enabled(), which drops the blocked ones, and throws when none is left), so a
// search leaves them out, as Sonarr's IndexerFactory.FilterBlockedIndexers does. The answer,
// a failure included, is kept for statusTTL. An error means the status is unknown: nothing is
// left out.
func (c *Client) backedOff(ctx context.Context) (map[int]time.Time, error) {
	s := c.shared
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	if !s.statusAt.IsZero() && time.Since(s.statusAt) < statusTTL {
		return s.disabledTill, s.statusErr
	}
	var list []struct {
		IndexerID    int        `json:"indexerId"`
		DisabledTill *time.Time `json:"disabledTill"`
	}
	if err := c.getJSON(ctx, "/api/v1/indexerstatus", &list); err != nil {
		if ctx.Err() != nil {
			return nil, err // the caller gave up: that says nothing of Prowlarr
		}
		s.statusAt, s.disabledTill, s.statusErr = time.Now(), nil, err
		return nil, err
	}
	till := map[int]time.Time{}
	for _, st := range list {
		if st.DisabledTill != nil {
			till[st.IndexerID] = *st.DisabledTill
		}
	}
	s.statusAt, s.disabledTill, s.statusErr = time.Now(), till, nil
	return till, nil
}

// inBackOff reports whether Prowlarr has indexer id in its back-off at now, and until when
// (Sonarr's ProviderStatusBase.IsDisabled: DisabledTill in the future).
func inBackOff(till map[int]time.Time, id int, now time.Time) (time.Time, bool) {
	t, ok := till[id]
	return t, ok && t.After(now)
}

// leftOutLogEvery is how often the same set of left-out indexers is logged again.
const leftOutLogEvery = time.Minute

// logLeftOut logs the indexers a search or the feed left out because Prowlarr has them in its
// back-off: once per minute for the same set, at once when the set changes.
func (s *shared) logLeftOut(what string, ixs []indexerInfo, till map[int]time.Time) {
	if len(ixs) == 0 {
		return
	}
	ixs = slices.Clone(ixs)
	slices.SortFunc(ixs, func(a, b indexerInfo) int { return a.ID - b.ID })
	parts := make([]string, len(ixs))
	for i, ix := range ixs {
		parts[i] = fmt.Sprintf("%d (%s) until %s", ix.ID, ix.Name, till[ix.ID].UTC().Format(time.RFC3339))
	}
	line := strings.Join(parts, ", ")
	s.leftOutMu.Lock()
	if s.leftOutKey[what] == line && time.Since(s.leftOutAt[what]) < leftOutLogEvery {
		s.leftOutMu.Unlock()
		return
	}
	if s.leftOutKey == nil {
		s.leftOutKey, s.leftOutAt = map[string]string{}, map[string]time.Time{}
	}
	s.leftOutKey[what], s.leftOutAt[what] = line, time.Now()
	s.leftOutMu.Unlock()
	log.Printf("[Prowlarr] left out of %s, in Prowlarr's back-off: %s", what, line)
}

// errAllBackedOff is a search none of whose indexers was asked: Prowlarr has every one in its
// back-off. Nothing was asked, so the search did not complete.
func errAllBackedOff(ixs []indexerInfo, till map[int]time.Time) error {
	parts := make([]string, len(ixs))
	for i, ix := range ixs {
		parts[i] = fmt.Sprintf("%d until %s", ix.ID, till[ix.ID].UTC().Format(time.RFC3339))
	}
	return fmt.Errorf("prowlarr: every indexer this search would ask is in Prowlarr's back-off (%s)", strings.Join(parts, ", "))
}
