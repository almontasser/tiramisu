package collector

import (
	"sync"
	"time"

	"tiramisu/internal/usenet"
)

// usenetRateWindow is the span the Usenet rates are measured over; a sample up to
// usenetRateSlack short of it still counts, so a tick that lands a little early does not
// stretch the window by a whole tick.
const (
	usenetRateWindow = 5 * time.Second
	usenetRateSlack  = 500 * time.Millisecond
)

// UsenetStatus is the /api/usenet answer: the NNTP servers, the traffic and the releases read
// now. Rates and sizes are bytes per second and bytes; it never carries a login.
type UsenetStatus struct {
	Enabled        bool            `json:"enabled"`
	Servers        []UsenetServer  `json:"servers"`
	RateBps        int64           `json:"rate_bps"`
	TodayBytes     int64           `json:"today_bytes"`
	TotalBytes     int64           `json:"total_bytes"`
	ReleasesFiled  *int            `json:"releases_filed,omitempty"`
	ReleasesParked *int            `json:"releases_parked,omitempty"`
	Active         []UsenetRead    `json:"active"`
	Failures       []UsenetFailure `json:"failures"`
}

// UsenetServer is one NNTP server: connections in use, its cap and the errors since start.
type UsenetServer struct {
	Host   string `json:"host"`
	InUse  int    `json:"in_use"`
	Limit  int    `json:"limit"`
	Errors int64  `json:"errors"`
}

// UsenetRead is a release read now or in the last 30 s.
type UsenetRead struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	RateBps     int64     `json:"rate_bps"`
	Connections int       `json:"connections"`
	Started     time.Time `json:"started"`
	Last        time.Time `json:"last"`
}

// UsenetFailure is a read that failed.
type UsenetFailure struct {
	Time   time.Time `json:"time"`
	Name   string    `json:"name"`
	Reason string    `json:"reason"`
	Error  string    `json:"error"`
}

type usenetSample struct {
	t     time.Time
	total int64
	reads map[string]usenet.ReadStat
}

type usenetState struct {
	mu      sync.RWMutex
	stats   *usenet.Stats
	counts  func() (filed, parked int)
	samples []usenetSample // oldest first, the last usenetRateWindow and one more
	status  UsenetStatus
}

// SetUsenet has the collector sample the Usenet counters; counts, if set, returns the releases
// filed and parked. It takes a first sample at once.
func (c *Collector) SetUsenet(st *usenet.Stats, counts func() (filed, parked int)) {
	c.usenet.mu.Lock()
	c.usenet.stats, c.usenet.counts = st, counts
	c.usenet.samples = nil
	c.usenet.mu.Unlock()
	c.sampleUsenet()
}

// Usenet returns the latest Usenet status.
func (c *Collector) Usenet() UsenetStatus {
	c.usenet.mu.RLock()
	defer c.usenet.mu.RUnlock()
	s := c.usenet.status
	s.Servers = append([]UsenetServer{}, s.Servers...)
	s.Active = append([]UsenetRead{}, s.Active...)
	s.Failures = append([]UsenetFailure{}, s.Failures...)
	return s
}

// sampleUsenet snapshots the counters and measures the rates against the newest sample at
// least usenetRateWindow old (the oldest while there is none).
func (c *Collector) sampleUsenet() {
	u := &c.usenet
	u.mu.RLock()
	st, counts := u.stats, u.counts
	u.mu.RUnlock()
	if st == nil {
		return
	}
	c.applyUsenet(st.Snapshot(), counts)
}

// applyUsenet turns a snapshot into the status, its rates measured against the samples kept.
func (c *Collector) applyUsenet(snap usenet.Snapshot, counts func() (filed, parked int)) {
	u := &c.usenet
	status := UsenetStatus{Enabled: len(snap.Servers) > 0, TodayBytes: snap.Today, TotalBytes: snap.Total,
		Servers: []UsenetServer{}, Active: []UsenetRead{}, Failures: []UsenetFailure{}}
	if counts != nil {
		filed, parked := counts()
		status.ReleasesFiled, status.ReleasesParked = &filed, &parked
	}
	for _, s := range snap.Servers {
		status.Servers = append(status.Servers, UsenetServer{Host: s.Host, InUse: s.InUse, Limit: s.Limit, Errors: s.Errors})
	}
	for _, f := range snap.Failures {
		status.Failures = append(status.Failures, UsenetFailure{Time: f.Time, Name: f.Name, Reason: f.Reason, Error: f.Error})
	}
	cur := usenetSample{t: snap.Time, total: snap.Total, reads: make(map[string]usenet.ReadStat, len(snap.Reads))}
	for _, r := range snap.Reads {
		cur.reads[r.ID] = r
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	var base *usenetSample
	for i := range u.samples {
		if !u.samples[i].t.After(cur.t.Add(-usenetRateWindow + usenetRateSlack)) {
			base = &u.samples[i]
		}
	}
	if base == nil && len(u.samples) > 0 {
		base = &u.samples[0]
	}
	rate := func(now, then int64, dt time.Duration) int64 {
		if dt <= 0 || now <= then {
			return 0
		}
		return int64(float64(now-then) / dt.Seconds())
	}
	for _, r := range snap.Reads {
		ar := UsenetRead{ID: r.ID, Name: r.Name, Connections: r.Conns, Started: r.Started, Last: r.Last}
		if base != nil {
			var then int64
			if old, ok := base.reads[r.ID]; ok && old.Started.Equal(r.Started) {
				then = old.Bytes // the same burst: a new one counts from 0
			}
			ar.RateBps = rate(r.Bytes, then, cur.t.Sub(base.t))
		}
		status.Active = append(status.Active, ar)
	}
	if base != nil {
		status.RateBps = rate(cur.total, base.total, cur.t.Sub(base.t))
	}
	// Keep the samples the next window needs: the newest one at least a window old, and after.
	keep := 0
	for i := range u.samples {
		if !u.samples[i].t.After(cur.t.Add(-usenetRateWindow + usenetRateSlack)) {
			keep = i
		}
	}
	u.samples = append(u.samples[keep:], cur)
	u.status = status
}
