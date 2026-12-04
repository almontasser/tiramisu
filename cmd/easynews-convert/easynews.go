package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// errInconclusive is an Easynews answer that says nothing about the post: an empty search
// body, a timeout, a 5xx. The post is left for the next run, never reported as gone.
var errInconclusive = errors.New("inconclusive Easynews answer")

// errAbort stops the run: the account was refused (401, 403) or Easynews kept answering 429.
var errAbort = errors.New("run stopped")

// pacer spaces requests of one kind at least every apart, across every caller, and keeps
// what the report shows of them: when each went out and how many were answered 429.
type pacer struct {
	name  string
	start time.Duration // every as the run began
	slot  sync.Mutex    // held from one request's wait to its departure, so gaps are never short
	last  time.Time
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error

	mu    sync.Mutex // every and the stats below
	every time.Duration
	sent  []time.Time
	n429  int
	first int // 1-based number of the request first answered 429; 0 for none
}

func newPacer(name string, every time.Duration) *pacer {
	return &pacer{name: name, every: every, start: every, now: time.Now, sleep: sleepCtx}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// wait returns when the next request may go: every after the last one went.
func (p *pacer) wait(ctx context.Context) error {
	if err := p.acquire(ctx); err != nil {
		return err
	}
	p.release(p.now())
	return nil
}

// acquire waits until every after the last request; on success the caller holds the pacer
// until release, which notes when the request went.
func (p *pacer) acquire(ctx context.Context) error {
	p.slot.Lock()
	p.mu.Lock()
	every := p.every
	p.mu.Unlock()
	if !p.last.IsZero() {
		if err := p.sleep(ctx, p.last.Add(every).Sub(p.now())); err != nil {
			p.slot.Unlock()
			return err
		}
	}
	return nil
}

func (p *pacer) release(sent time.Time) {
	p.last = sent
	p.mu.Lock()
	p.sent = append(p.sent, sent)
	p.mu.Unlock()
	p.slot.Unlock()
}

// got429 counts a 429 answer to the last request.
func (p *pacer) got429() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.n429++
	if p.first == 0 {
		p.first = len(p.sent)
	}
}

// slowTo raises the spacing to d for the rest of the run; it never lowers it.
func (p *pacer) slowTo(d time.Duration) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.every >= d {
		return false
	}
	p.every = d
	return true
}

// pacing is what the report shows of one kind of request in one run.
type pacing struct {
	Spacing   float64 `json:"spacing_s"`       // the spacing the run began with
	Final     float64 `json:"final_spacing_s"` // after any 429
	Requests  int     `json:"requests"`
	Got429    int     `json:"answers_429"`
	First429  int     `json:"first_429_at,omitempty"` // the request number
	MinGap    float64 `json:"min_gap_s,omitempty"`    // achieved gaps between requests
	MedianGap float64 `json:"median_gap_s,omitempty"`
	Seconds   float64 `json:"seconds"` // from the first request to the last
}

func (p *pacer) stats() pacing {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := pacing{Spacing: p.start.Seconds(), Final: p.every.Seconds(), Requests: len(p.sent), Got429: p.n429, First429: p.first}
	if len(p.sent) < 2 {
		return out
	}
	gaps := make([]float64, 0, len(p.sent)-1)
	for i := 1; i < len(p.sent); i++ {
		gaps = append(gaps, p.sent[i].Sub(p.sent[i-1]).Seconds())
	}
	sort.Float64s(gaps)
	round := func(x float64) float64 { return math.Round(x*1000) / 1000 }
	out.MinGap, out.MedianGap = round(gaps[0]), round(gaps[len(gaps)/2])
	out.Seconds = round(p.sent[len(p.sent)-1].Sub(p.sent[0]).Seconds())
	return out
}

// row is one search hit, the fields the converter reads. Sig is what dl-nzb needs: never
// print it.
type row struct {
	Hash     string
	Filename string
	Ext      string // lowercase, with the dot
	Size     int64
	Posted   string
	Type     string
	Passwd   bool
	Virus    bool
	Sig      string
}

// easynews talks to the members API: the solr search and dl-nzb, each kind on its own pacer.
type easynews struct {
	base       string
	user, pass string
	hc         *http.Client
	searchPace *pacer
	nzbPace    *pacer
	// shared spaces every request of either kind: Easynews limits them together.
	shared *pacer
	// safe is the one spacing known to draw no 429 (4 s, measured on searches on 2026-12-03):
	// a 429 on either kind sets that kind's pacer back to it for the rest of the run.
	safe     time.Duration
	backoffs []time.Duration // at escalation level n a 429 waits backoffs[n-1] (the last one past the end), or Retry-After when longer
	max429   int             // the escalation level that stops the run
	logf     func(format string, args ...any)

	mu sync.Mutex
	// run429 is the escalation level, kept as Sonarr keeps an indexer's: a 429 of either kind
	// raises it by one and every answered request lowers it by one, down to 0
	// (ProviderStatusServiceBase RecordFailure and RecordSuccess, Sonarr/Sonarr develop).
	// Counting the run's 429s without the decrease made a 429 an hour after the last wait 15
	// and then 30 minutes.
	run429 int
}

// requestTimeout bounds one Easynews request: the sample's searches took up to 8.6 s and its
// NZBs up to 3.4 s.
const requestTimeout = 60 * time.Second

// sonarrBackoffs is Sonarr's escalation for an indexer that keeps failing, without its
// leading 0: 1, 5, 15 and 30 minutes, then 1, 3, 6, 12 and 24 hours
// (Sonarr/Sonarr develop, src/NzbDrone.Core/ThingiProvider/Status/EscalationBackOff.cs).
// Easynews publishes no figure of its own.
var sonarrBackoffs = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute,
	time.Hour, 3 * time.Hour, 6 * time.Hour, 12 * time.Hour, 24 * time.Hour}

// do sends one request built by build, on pace and on the shared pacer, and returns the body
// of a 200. A 429 waits the e.backoffs step of the escalation level (or Retry-After when that
// is longer), sets pace back to e.safe for the rest of the run and asks again; the run stops
// once the level passes e.max429. Each 200 lowers the level by one. A timeout or a network error is asked once
// more. 401 and 403 stop the run.
func (e *easynews) do(ctx context.Context, what string, pace *pacer, build func(ctx context.Context) (*http.Request, error)) ([]byte, error) {
	netErrs := 0
	for {
		if err := pace.acquire(ctx); err != nil {
			return nil, err
		}
		if e.shared != nil {
			if err := e.shared.wait(ctx); err != nil {
				pace.slot.Unlock()
				return nil, err
			}
		}
		pace.release(pace.now())
		body, status, retryAfter, err := e.once(ctx, build)
		switch {
		case err != nil && ctx.Err() != nil:
			return nil, ctx.Err()
		case err != nil:
			if netErrs++; netErrs < 2 {
				continue
			}
			return nil, fmt.Errorf("easynews %s: %v: %w", what, err, errInconclusive)
		case status == http.StatusOK:
			e.mu.Lock()
			if e.run429 > 0 {
				e.run429--
			}
			e.mu.Unlock()
			return body, nil
		case status == http.StatusTooManyRequests:
			pace.got429()
			if e.shared != nil {
				e.shared.got429()
			}
			e.mu.Lock()
			e.run429++
			n429 := e.run429
			e.mu.Unlock()
			if n429 > e.max429 {
				return nil, fmt.Errorf("easynews %s: 429 escalation level %d: %w", what, n429, errAbort)
			}
			wait := max(e.backoffs[min(n429, len(e.backoffs))-1], retryAfter)
			e.logf("[easynews] %s: 429, waiting %s before asking again", what, wait)
			if err := sleepCtx(ctx, wait); err != nil {
				return nil, err
			}
			if pace.slowTo(e.safe) {
				e.logf("[easynews] %s: spacing set back to %s for the rest of the run", pace.name, e.safe)
			}
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			return nil, fmt.Errorf("easynews %s: HTTP %d: %w", what, status, errAbort)
		default:
			return nil, fmt.Errorf("easynews %s: HTTP %d: %w", what, status, errInconclusive)
		}
	}
}

func (e *easynews) once(ctx context.Context, build func(ctx context.Context) (*http.Request, error)) ([]byte, int, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := build(ctx)
	if err != nil {
		return nil, 0, 0, err
	}
	req.SetBasicAuth(e.user, e.pass)
	resp, err := e.hc.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // never print the URL
		}
		return nil, 0, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil, resp.StatusCode, retryAfter(resp.Header.Get("Retry-After")), nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, 0, 0, err
	}
	return body, resp.StatusCode, 0, nil
}

// retryAfter reads a Retry-After header in seconds or as a date; 0 for none.
func retryAfter(h string) time.Duration {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0
	}
	if n, err := strconv.Atoi(h); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(h); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// search runs the fork's search (internal/easynews solrOnce on nzbgeek-indexer): video posts,
// 250 a page, by relevance. An empty body, which Easynews sends when it is throttling, is
// asked once more and is then inconclusive.
func (e *easynews) search(ctx context.Context, query string) ([]row, error) {
	q := url.Values{
		"fly": {"2"}, "sb": {"1"}, "pno": {"1"}, "u": {"1"}, "chxu": {"1"}, "chxgx": {"1"},
		"st": {"basic"}, "gps": {solrClean(query)}, "vv": {"1"}, "safeO": {"0"}, "s1": {"relevance"}, "s1d": {"-"},
		"fty[]": {"VIDEO"}, "pby": {"250"},
	}
	for attempt := 0; ; attempt++ {
		body, err := e.do(ctx, "search", e.searchPace, func(ctx context.Context) (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodGet, e.base+"/2.0/search/solr-search/?"+q.Encode(), nil)
		})
		if err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(body)) > 0 {
			return decodeRows(body)
		}
		if attempt == 1 {
			return nil, fmt.Errorf("easynews search: empty answer twice: %w", errInconclusive)
		}
	}
}

// decodeRows reads a search page's rows.
func decodeRows(body []byte) ([]row, error) {
	var page struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, fmt.Errorf("easynews search: %v: %w", err, errInconclusive)
	}
	var out []row
	for _, raw := range page.Data {
		var r struct {
			Hash     string `json:"0"`
			Posted   string `json:"5"`
			Filename string `json:"10"`
			Ext      string `json:"11"`
			RawSize  int64  `json:"rawSize"`
			Type     string `json:"type"`
			Passwd   bool   `json:"passwd"`
			Virus    bool   `json:"virus"`
			Sig      string `json:"sig"`
		}
		if json.Unmarshal(raw, &r) != nil || r.Hash == "" || r.Filename == "" {
			continue
		}
		ext := strings.ToLower(r.Ext)
		if ext != "" && ext[0] != '.' {
			ext = "." + ext
		}
		out = append(out, row{Hash: r.Hash, Filename: r.Filename, Ext: ext, Size: r.RawSize, Posted: r.Posted,
			Type: r.Type, Passwd: r.Passwd, Virus: r.Virus, Sig: r.Sig})
	}
	return out, nil
}

// nzb asks dl-nzb for one post's NZB, as the fork asks for a set's volumes (internal/easynews
// nzb on nzbgeek-indexer): the post's hash, its name and extension (base64, unpadded) under
// the key "0&sig=<sig>". Without the sig the NZB comes back empty.
func (e *easynews) nzb(ctx context.Context, r row) ([]byte, error) {
	form := nzbForm(r)
	return e.do(ctx, "dl-nzb", e.nzbPace, func(ctx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.base+"/2.0/api/dl-nzb", strings.NewReader(form))
		if err == nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		return req, err
	})
}

func nzbForm(r row) string {
	b64 := func(s string) string { return strings.TrimRight(base64.StdEncoding.EncodeToString([]byte(s)), "=") }
	key := "0"
	if r.Sig != "" {
		key += "&sig=" + r.Sig
	}
	return "autoNZB=1&" + url.QueryEscape(key) + "=" + url.QueryEscape(r.Hash+"|"+b64(r.Filename)+":"+b64(r.Ext)) +
		"&nameZipQ0=" + url.QueryEscape(r.Filename)
}

// logfOrDiscard is log.Printf, or nothing for a nil logger.
func logfOrDiscard(l *log.Logger) func(string, ...any) {
	if l == nil {
		return func(string, ...any) {}
	}
	return l.Printf
}
