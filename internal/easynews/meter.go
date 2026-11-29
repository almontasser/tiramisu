package easynews

import (
	"io"
	"net"
	"sort"
	"sync"
	"time"
)

// rateSeconds is the window a rate is measured over: the last full seconds, so a read that
// just started or just stopped shows what moved, not a spike or a zero.
const rateSeconds = 3

// activeFor is how long a release stays on the dashboard after its last byte.
const activeFor = 15 * time.Second

// rate counts bytes in one-second buckets.
type rate struct {
	sec [rateSeconds + 1]int64
	at  [rateSeconds + 1]int64
}

func (r *rate) add(now int64, n int64) {
	i := now % int64(len(r.sec))
	if r.at[i] != now {
		r.at[i], r.sec[i] = now, 0
	}
	r.sec[i] += n
}

// perSec averages the last rateSeconds full seconds.
func (r *rate) perSec(now int64) float64 {
	var sum int64
	for i := range r.sec {
		if d := now - r.at[i]; d >= 1 && d <= rateSeconds {
			sum += r.sec[i]
		}
	}
	return float64(sum) / rateSeconds
}

// relMeter is what one release read: bytes served to its readers, and bytes each source sent.
type relMeter struct {
	served rate
	total  int64
	last   time.Time
	srcs   map[string]*rate
}

// meter counts the bytes the filed releases read, for the dashboard.
type meter struct {
	mu   sync.Mutex
	rels map[string]*relMeter
}

func (m *meter) rel(id string) *relMeter {
	if m.rels == nil {
		m.rels = map[string]*relMeter{}
	}
	r := m.rels[id]
	if r == nil {
		r = &relMeter{srcs: map[string]*rate{}}
		m.rels[id] = r
	}
	return r
}

// served counts n bytes a reader of id received.
func (m *meter) served(id string, n int) {
	now := time.Now()
	m.mu.Lock()
	r := m.rel(id)
	r.served.add(now.Unix(), int64(n))
	r.total += int64(n)
	r.last = now
	m.mu.Unlock()
}

// fetched counts n bytes source sent for id.
func (m *meter) fetched(id, source string, n int) {
	now := time.Now()
	m.mu.Lock()
	r := m.rel(id)
	s := r.srcs[source]
	if s == nil {
		s = &rate{}
		r.srcs[source] = s
	}
	s.add(now.Unix(), int64(n))
	r.last = now
	m.mu.Unlock()
}

// countingWriter counts what passes through it.
type countingWriter struct {
	w     io.Writer
	count func(n int)
}

func (c countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if n > 0 {
		c.count(n)
	}
	return n, err
}

// Activity is a release read in the last few seconds.
type Activity struct {
	ID          string
	Title       string
	Size        int64
	BytesRead   int64   // served to its readers since start
	BytesPerSec float64 // served to its readers, a read-ahead fill and the pump both counted
	Sources     []SourceRate
}

// SourceRate is one source of a release: an NNTP server, or Easynews' download server.
type SourceRate struct {
	Host        string
	Kind        string // "nntp" or "https"
	BytesPerSec float64
}

// Activity lists the releases read in the last activeFor, busiest first.
func (s *Service) Activity() []Activity {
	if s == nil {
		return nil
	}
	now := time.Now()
	sec := now.Unix()
	s.meter.mu.Lock()
	var out []Activity
	for id, r := range s.meter.rels {
		if now.Sub(r.last) > activeFor {
			delete(s.meter.rels, id)
			continue
		}
		a := Activity{ID: id, BytesRead: r.total, BytesPerSec: r.served.perSec(sec)}
		for src, rt := range r.srcs {
			kind := "nntp"
			if src == easynewsSource {
				kind = "https"
			}
			host, _, err := net.SplitHostPort(src)
			if err != nil {
				host = src
			}
			a.Sources = append(a.Sources, SourceRate{Host: host, Kind: kind, BytesPerSec: rt.perSec(sec)})
		}
		sort.Slice(a.Sources, func(i, j int) bool { return a.Sources[i].BytesPerSec > a.Sources[j].BytesPerSec })
		out = append(out, a)
	}
	s.meter.mu.Unlock()
	for i := range out {
		if it, ok := s.Item(out[i].ID); ok {
			out[i].Title, out[i].Size = it.Filename+it.Ext, it.Size
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].BytesPerSec > out[j].BytesPerSec })
	return out
}

// easynewsSource names Easynews' HTTPS download servers as one source.
const easynewsSource = "members.easynews.com"
