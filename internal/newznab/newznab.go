// Package newznab searches a Newznab indexer (NZBGeek) and fetches its NZBs. An indexer names
// the releases posted under random names, which no text search of the posts finds; their
// articles are read from the user's own NNTP servers.
//
// Its pacing, paging and back-off are Sonarr's (github.com/Sonarr/Sonarr at 03f822c7, under
// src/NzbDrone.Core), the client NZBGeek is used with most: no indexer, nor Sonarr, Radarr,
// Prowlarr or NZBHydra2, publishes a limit to keep under, and NZBGeek sends no
// <newznab:apilimits>.
package newznab

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// apiURL is NZBGeek's API.
// ponytail: one indexer, from the environment; a list in the Control Panel if more are wanted.
const apiURL = "https://api.nzbgeek.info/api"

// userAgent names the client: NZBGeek's Cloudflare refuses some default agents (Python's).
const userAgent = "Tiramisu"

var (
	// minInterval spaces two requests to the indexer, searches and NZB fetches alike: Sonarr's
	// RateLimit (Indexers/HttpIndexerBase.cs#L33) and its grab spacing
	// (Download/DownloadService.cs#L136-L141), Prowlarr's default too.
	minInterval = 2 * time.Second
	// reqTimeout bounds one request: Sonarr sets none of its own for indexers, so its HTTP
	// client's 100 s applies (NzbDrone.Common/Http/Dispatchers/ManagedHttpDispatcher.cs#L63-L71);
	// Prowlarr's Query Timeout defaults to 100 s as well.
	reqTimeout = 100 * time.Second
	// backoff is how long the indexer rests at each failure level: Sonarr's EscalationBackOff
	// (ThingiProvider/Status/EscalationBackOff.cs), which Prowlarr shares.
	backoff = []time.Duration{0, time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute,
		time.Hour, 3 * time.Hour, 6 * time.Hour, 12 * time.Hour, 24 * time.Hour}
	// startupGrace: for this long after the start, failures do not climb the levels and a rest
	// is capped at backoff[2], so a network not yet up does not rest the indexer for hours
	// (Sonarr's MinimumTimeSinceStartup, ProviderStatusServiceBase.cs).
	startupGrace = 15 * time.Minute
	// limitRest is how long a search that hit the indexer's request limit rests it when the
	// indexer gives no Retry-After (Sonarr's minimumBackoff, HttpIndexerBase.cs#L133).
	limitRest = time.Hour
	// grabRetries and grabRetryBase: an NZB fetch answered 5xx or 408 is tried twice more,
	// 3 s then 6 s apart with jitter (Sonarr's Download/DownloadClientBase.cs#L30-L43).
	// Searches are not retried, as Sonarr does not.
	grabRetries   = 2
	grabRetryBase = 3 * time.Second
)

const (
	// pageSize is a page of results: the caps' <limits default>, which NZBGeek sets to 100,
	// its max (Sonarr reads it from the caps, Indexers/Newznab/Newznab.cs#L168-L180).
	pageSize = 100
	// maxResults ends paging (Sonarr's MaxNumResultsPerQuery, HttpIndexerBase.cs#L24).
	maxResults = 1000
)

// TVCategories and MovieCategories are the categories Prowlarr gives Sonarr and Radarr when it
// syncs an indexer to them (Prowlarr at 7f0f5c68, src/NzbDrone.Core/Applications/Sonarr/
// SonarrSettings.cs#L27-L28 and Applications/Radarr/RadarrSettings.cs#L28). Sonarr and Radarr
// name theirs in every query (Indexers/Newznab/NewznabRequestGenerator.cs#L628). TV takes the
// anime one too, as Sonarr's RSS query does (#L204): an anime show's releases are filed there.
var (
	TVCategories    = []int{5000, 5010, 5020, 5030, 5040, 5045, 5050, 5090, 5070}
	MovieCategories = []int{2000, 2010, 2020, 2030, 2040, 2045, 2050, 2060, 2070, 2080, 2090}
)

// ErrDisabled is a client resting after failures or a limit the indexer reported.
var ErrDisabled = errors.New("newznab: the indexer is resting after failures")

// ErrGone is an NZB the indexer no longer has (404 or 410): not held against the indexer.
var ErrGone = errors.New("newznab: the indexer no longer has this release")

// Client talks to one indexer. It spaces its requests, rests after failures as Sonarr does and
// keeps the API key out of every error it returns.
type Client struct {
	base, key string
	hc        *http.Client
	now       func() time.Time
	started   time.Time

	pace sync.Mutex // held while waiting for the next request slot
	last time.Time

	mu       sync.Mutex
	level    int // Sonarr's escalation level: backoff[level] is the current rest
	restTill time.Time
}

// FromEnv reads NZBGEEK_API_KEY; nil when it is unset.
func FromEnv() *Client {
	key := strings.TrimSpace(os.Getenv("NZBGEEK_API_KEY"))
	if key == "" {
		return nil
	}
	return New(apiURL, key, &http.Client{Timeout: reqTimeout})
}

// New is a client of the API at base.
func New(base, key string, hc *http.Client) *Client {
	return &Client{base: base, key: key, hc: hc, now: time.Now, started: time.Now()}
}

// Query is one search: Type "search" (Q), "tvsearch" (TVDB or Q, Season, Episode) or "movie"
// (IMDb or Q), in Cats. Offset pages through the results.
type Query struct {
	Type    string
	Cats    []int
	Q       string
	TVDB    int
	IMDb    string // with or without the tt
	Season  int
	Episode int
	Offset  int
}

func (q Query) values() url.Values {
	v := url.Values{"t": {q.Type}, "extended": {"1"}, "limit": {strconv.Itoa(pageSize)}}
	if len(q.Cats) > 0 {
		cats := make([]string, len(q.Cats))
		for i, c := range q.Cats {
			cats[i] = strconv.Itoa(c)
		}
		v.Set("cat", strings.Join(cats, ","))
	}
	if q.Q != "" {
		v.Set("q", q.Q)
	}
	if q.TVDB > 0 {
		v.Set("tvdbid", strconv.Itoa(q.TVDB))
	}
	if q.IMDb != "" {
		v.Set("imdbid", strings.TrimPrefix(q.IMDb, "tt"))
	}
	if q.Season > 0 {
		v.Set("season", strconv.Itoa(q.Season))
	}
	if q.Episode > 0 {
		v.Set("ep", strconv.Itoa(q.Episode))
	}
	if q.Offset > 0 {
		v.Set("offset", strconv.Itoa(q.Offset))
	}
	return v
}

// Result is one release the indexer lists.
type Result struct {
	GUID       string
	Title      string
	Size       int64
	Categories []int
	Posted     time.Time
}

// Page is one page of a search's results, and how many there are in all.
type Page struct {
	Results []Result
	Offset  int
	Total   int
}

// Search runs one query for one page. An answer that does not parse counts as a failure, and
// only a page read counts as a success (Sonarr parses inside its try, HttpIndexerBase.cs).
func (c *Client) Search(ctx context.Context, q Query) (Page, error) {
	body, err := c.get(ctx, q.values(), false)
	if err != nil {
		return Page{}, err
	}
	page, err := parseResults(body)
	if err != nil {
		c.failed(0, true)
		return Page{}, err
	}
	c.succeeded()
	return page, nil
}

// SearchAll runs a query page by page, as Sonarr does: until a page comes back short or
// maxResults are in (HttpIndexerBase.cs#L187-L195). The indexer's own total also ends it, which
// spares the empty page a full last one would call for. The count is the indexer's total.
func (c *Client) SearchAll(ctx context.Context, q Query) ([]Result, int, error) {
	var all []Result
	for q.Offset = 0; ; q.Offset += pageSize {
		page, err := c.Search(ctx, q)
		if err != nil {
			return all, len(all), err
		}
		all = append(all, page.Results...)
		if len(page.Results) < pageSize || len(all) >= maxResults || (page.Total > 0 && len(all) >= page.Total) {
			return all, max(page.Total, len(all)), nil
		}
	}
}

// NZB fetches the NZB of a release by its GUID.
func (c *Client) NZB(ctx context.Context, guid string) ([]byte, error) {
	body, err := c.get(ctx, url.Values{"t": {"get"}, "id": {guid}}, true)
	if err != nil {
		return nil, err
	}
	// An error answer in place of the NZB is the release's, not the indexer's: Sonarr holds
	// only failed requests against it (Download/UsenetClientBase.cs#L60-L84), and counts only
	// a grab handed on as a success (DownloadService.cs#L150-L154).
	if apiErr := parseError(body); apiErr != nil {
		return nil, apiErr
	}
	c.succeeded()
	return body, nil
}

// statusError is an HTTP status other than 200.
type statusError struct{ code int }

func (e *statusError) Error() string { return fmt.Sprintf("newznab: HTTP %d", e.code) }

// answer is one request's outcome, before it counts toward the rest.
type answer struct {
	body       []byte
	status     int
	retryAfter string
	err        error // the request's own, the key taken out
	connect    bool  // err is a name that does not resolve or a refused connection
}

// get runs a request and counts a failed one toward the rest; the caller counts a success once
// it has read the answer. grab is an NZB fetch: one answered
// 5xx or 408 is tried again first, and only the last answer counts (Sonarr's retry runs inside
// the request); a 404 or 410 there is the release gone, and a 429 rests only as long as
// Retry-After says (DownloadService.cs#L172-L183).
func (c *Client) get(ctx context.Context, v url.Values, grab bool) ([]byte, error) {
	if err := c.resting(); err != nil {
		return nil, err
	}
	var a answer
	for attempt := 0; ; attempt++ {
		a = c.once(ctx, v)
		if !grab || attempt == grabRetries || a.err != nil || (a.status < 500 && a.status != http.StatusRequestTimeout) {
			break
		}
		d := grabRetryBase << attempt
		d += rand.N(d / 2) // jitter
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case errors.Is(a.err, ErrDisabled):
		return nil, a.err
	case a.err != nil:
		// A name that does not resolve or a refused connection rests without climbing:
		// Sonarr's RecordConnectionFailure (HttpIndexerBase.cs#L224-L233).
		c.failed(0, !a.connect)
		return nil, a.err
	case a.status == http.StatusTooManyRequests:
		floor := retryAfter(a.retryAfter, c.now())
		if floor == 0 && !grab {
			floor = limitRest
		}
		c.failed(floor, true)
		return nil, &statusError{a.status}
	case grab && (a.status == http.StatusNotFound || a.status == http.StatusGone):
		return nil, ErrGone
	case a.status != http.StatusOK:
		c.failed(0, true)
		return nil, &statusError{a.status}
	}
	if !grab {
		var apiErr *APIError
		if errors.As(parseError(a.body), &apiErr) {
			// Sonarr matches the description exactly; NNTmux adds its counts after it.
			if strings.HasPrefix(apiErr.Description, "Request limit reached") {
				c.failed(limitRest, true)
			} else {
				c.failed(0, true)
			}
			return nil, apiErr
		}
	}
	return a.body, nil
}

// once sends one request in its turn, with the key.
func (c *Client) once(ctx context.Context, v url.Values) answer {
	if err := c.wait(ctx); err != nil {
		return answer{err: err}
	}
	// A failure while this one waited its turn rests the indexer for it too: requests queued
	// behind the pace would otherwise each fail and climb the levels, one outage for hours.
	if err := c.resting(); err != nil {
		return answer{err: err}
	}
	v.Set("apikey", c.key)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"?"+v.Encode(), nil)
	if err != nil {
		return answer{err: c.redact(err)}
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return answer{err: ctx.Err()}
		}
		var dns *net.DNSError
		var op *net.OpError
		return answer{err: c.redact(err), connect: errors.As(err, &dns) || (errors.As(err, &op) && op.Op == "dial")}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return answer{err: c.redact(err)}
	}
	return answer{body: body, status: resp.StatusCode, retryAfter: resp.Header.Get("Retry-After")}
}

// resting is ErrDisabled while the indexer rests.
func (c *Client) resting() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if till := c.restTill; c.now().Before(till) {
		return fmt.Errorf("%w until %s", ErrDisabled, till.Format(time.RFC3339))
	}
	return nil
}

// wait holds a request until minInterval has passed since the last one started.
func (c *Client) wait(ctx context.Context) error {
	c.pace.Lock()
	defer c.pace.Unlock()
	if d := c.last.Add(minInterval).Sub(c.now()); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	c.last = c.now()
	return nil
}

// succeeded steps the rest down one level and lifts it (Sonarr's RecordSuccess).
func (c *Client) succeeded() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.level > 0 {
		c.level--
		c.restTill = time.Time{}
	}
}

// failed rests the indexer as Sonarr's RecordFailure does (ProviderStatusServiceBase.cs): the
// first failure rests it a minute, each later one climbs a level unless the start was under
// startupGrace ago, and floor, a rest the indexer asked for, raises the level until it is
// covered.
func (c *Client) failed(floor time.Duration, escalate bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	top := len(backoff) - 1
	if c.level == 0 {
		c.level, escalate = 1, false
	}
	starting := now.Before(c.started.Add(startupGrace))
	if escalate && !starting {
		c.level = min(top, c.level+1)
	}
	for floor > 0 && c.level < top && backoff[c.level] < floor {
		c.level++
	}
	c.restTill = now.Add(backoff[c.level])
	if most := now.Add(backoff[2]); starting && floor == 0 && c.restTill.After(most) {
		c.restTill = most
	}
}

// retryAfter reads a Retry-After header, seconds or an HTTP date; 0 for none.
func retryAfter(h string, now time.Time) time.Duration {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0
	}
	if n, err := strconv.Atoi(h); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(h); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

// redact keeps the key out of an error: Go's url.Error carries the whole URL.
func (c *Client) redact(err error) error {
	return errors.New(strings.ReplaceAll(err.Error(), c.key, "<key>"))
}

// APIError is an error the indexer answered with.
type APIError struct {
	Code        int
	Description string
}

func (e *APIError) Error() string { return fmt.Sprintf("newznab: error %d: %s", e.Code, e.Description) }

// parseError reads an <error code="" description=""/> answer; nil for anything else.
func parseError(body []byte) error {
	var e struct {
		XMLName     xml.Name `xml:"error"`
		Code        int      `xml:"code,attr"`
		Description string   `xml:"description,attr"`
	}
	if xml.Unmarshal(body, &e) != nil {
		return nil
	}
	return &APIError{e.Code, e.Description}
}

func parseResults(body []byte) (Page, error) {
	var doc struct {
		Channel struct {
			Response struct {
				Offset int `xml:"offset,attr"`
				Total  int `xml:"total,attr"`
			} `xml:"http://www.newznab.com/DTD/2010/feeds/attributes/ response"`
			Items []struct {
				Title     string `xml:"title"`
				PubDate   string `xml:"pubDate"`
				Enclosure struct {
					Length int64 `xml:"length,attr"`
				} `xml:"enclosure"`
				Attrs []struct {
					Name  string `xml:"name,attr"`
					Value string `xml:"value,attr"`
				} `xml:"http://www.newznab.com/DTD/2010/feeds/attributes/ attr"`
			} `xml:"item"`
		} `xml:"channel"`
	}
	if err := xml.Unmarshal(body, &doc); err != nil {
		return Page{}, fmt.Errorf("newznab: %w", err)
	}
	page := Page{Offset: doc.Channel.Response.Offset, Total: doc.Channel.Response.Total}
	for _, it := range doc.Channel.Items {
		r := Result{Title: strings.TrimSpace(it.Title), Size: it.Enclosure.Length}
		r.Posted, _ = time.Parse(time.RFC1123Z, strings.TrimSpace(it.PubDate))
		for _, a := range it.Attrs {
			switch a.Name {
			case "guid":
				r.GUID = a.Value
			case "size":
				if n, err := strconv.ParseInt(a.Value, 10, 64); err == nil {
					r.Size = n
				}
			case "category":
				if n, err := strconv.Atoi(a.Value); err == nil {
					r.Categories = append(r.Categories, n)
				}
			case "usenetdate":
				if t, err := time.Parse(time.RFC1123Z, a.Value); err == nil {
					r.Posted = t
				}
			}
		}
		if r.GUID != "" && r.Title != "" {
			page.Results = append(page.Results, r)
		}
	}
	return page, nil
}
