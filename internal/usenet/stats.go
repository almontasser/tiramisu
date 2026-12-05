package usenet

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
)

// readExpiry is how long a release stays listed as read after its last activity.
const readExpiry = 30 * time.Second

// failureRing is how many read failures Stats keeps.
const failureRing = 20

// maxErrorText bounds the raw error kept with a failure.
const maxErrorText = 120

// Stats counts what the servers send and the reads that ask for it, for the dashboard. The
// article path touches atomics only; the lock is taken once per read call and per snapshot.
type Stats struct {
	ss    Servers
	now   func() time.Time
	total atomic.Int64 // article body bytes the servers sent since start

	mu      sync.Mutex
	day     int64 // UTC day dayBase belongs to
	dayBase int64 // total at the start of day, as the first snapshot of the day saw it
	reads   map[string]*Read
	fails   [failureRing]Failure
	nfails  int // recorded since start
}

// Failure is a read that failed: when, the release's name, a short reason and the error.
type Failure struct {
	Time   time.Time
	Name   string
	Reason string
	Error  string
}

// Read is a release read through the stream path: what the servers sent for it in this
// burst, the connections its fetches hold and its last activity.
type Read struct {
	id, name string
	started  time.Time
	bytes    atomic.Int64
	conns    atomic.Int32
	reading  atomic.Int32 // read calls in progress
	last     atomic.Int64 // UnixNano
}

type readKey struct{}

// NewStats counts the traffic of ss; each server reports to it from then on.
func NewStats(ss Servers) *Stats { return newStats(ss, time.Now) }

func newStats(ss Servers, now func() time.Time) *Stats {
	st := &Stats{ss: ss, now: now, reads: map[string]*Read{}, day: utcDay(now())}
	for _, s := range ss {
		s.stats.Store(st)
	}
	return st
}

func utcDay(t time.Time) int64 { return t.UTC().Unix() / 86400 }

// addBytes counts an article body a server sent.
func (st *Stats) addBytes(n int) {
	if st != nil {
		st.total.Add(int64(n))
	}
}

// readOf is the read ctx belongs to, nil outside one.
func readOf(ctx context.Context) *Read {
	r, _ := ctx.Value(readKey{}).(*Read)
	return r
}

// Track wraps one read call of release id: the returned ctx carries it to the servers (its
// bytes and connections), writes through the returned writer stamp its activity, and done
// records the outcome. A cancelled read, or one whose consumer went away, is no failure.
func (st *Stats) Track(ctx context.Context, id, name string, w io.Writer) (context.Context, io.Writer, func(error)) {
	if st == nil {
		return ctx, w, func(error) {}
	}
	now := st.now()
	st.mu.Lock()
	r := st.reads[id]
	if r == nil || r.expired(now) {
		r = &Read{id: id, name: name, started: now}
		st.reads[id] = r
	}
	r.reading.Add(1)
	r.last.Store(now.UnixNano())
	st.mu.Unlock()
	return context.WithValue(ctx, readKey{}, r), &activeWriter{w: w, r: r, now: st.now}, func(err error) {
		r.last.Store(st.now().UnixNano())
		r.reading.Add(-1)
		if err == nil || ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, io.ErrClosedPipe) {
			return
		}
		st.Fail(name, Reason(err), err)
	}
}

func (r *Read) expired(now time.Time) bool {
	return r.reading.Load() == 0 && r.conns.Load() == 0 && now.Sub(time.Unix(0, r.last.Load())) > readExpiry
}

type activeWriter struct {
	w   io.Writer
	r   *Read
	now func() time.Time
}

func (a *activeWriter) Write(p []byte) (int, error) {
	n, err := a.w.Write(p)
	a.r.last.Store(a.now().UnixNano())
	return n, err
}

// Fail records a read failure under a short reason; the error is kept to its first 120 chars.
func (st *Stats) Fail(name, reason string, err error) {
	if st == nil {
		return
	}
	text := ""
	if err != nil {
		text = err.Error()
	}
	if utf8.RuneCountInString(text) > maxErrorText {
		text = string([]rune(text)[:maxErrorText])
	}
	f := Failure{Time: st.now(), Name: name, Reason: reason, Error: text}
	st.mu.Lock()
	st.fails[st.nfails%failureRing] = f
	st.nfails++
	st.mu.Unlock()
}

// errLogin is a server that refused the login.
var errLogin = errors.New("login refused")

// Reason names why a read failed, in a few words.
func Reason(err error) string {
	var ne net.Error
	msg := err.Error()
	switch {
	case errors.Is(err, ErrNoArticle):
		return "article missing"
	case errors.Is(err, os.ErrDeadlineExceeded), errors.Is(err, context.DeadlineExceeded),
		errors.As(err, &ne) && ne.Timeout():
		return "server timeout"
	case errors.Is(err, errLogin):
		return "login refused"
	case errors.Is(err, os.ErrNotExist):
		return "layout missing"
	case strings.Contains(msg, "no NNTP server"):
		return "no server set"
	case strings.Contains(msg, "yenc:"), strings.Contains(msg, " holds bytes "):
		return "bad article"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, syscall.ECONNRESET),
		errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.EPIPE), errors.As(err, new(*net.OpError)),
		strings.Contains(msg, "greeting"):
		return "connection error"
	case strings.Contains(msg, "BODY: "), strings.Contains(msg, "STAT: "):
		return "server error"
	}
	return "read error"
}

// ServerStat is one server as the dashboard shows it; never its login.
type ServerStat struct {
	Host   string
	InUse  int
	Limit  int
	Errors int64
}

// ReadStat is one release read now or in the last 30 s.
type ReadStat struct {
	ID, Name string
	Bytes    int64 // what the servers sent for it since Started
	Conns    int
	Started  time.Time
	Last     time.Time
}

// Snapshot is the counters at one moment.
type Snapshot struct {
	Time     time.Time
	Servers  []ServerStat
	Total    int64
	Today    int64 // since 00:00 UTC
	Reads    []ReadStat
	Failures []Failure // newest first
}

// Snapshot reads the counters and drops the reads idle for 30 s. The day's count restarts at
// the first snapshot after 00:00 UTC: the dashboard takes one every 2.5 s.
func (st *Stats) Snapshot() Snapshot {
	if st == nil {
		return Snapshot{}
	}
	now := st.now()
	out := Snapshot{Time: now, Total: st.total.Load()}
	for _, s := range st.ss {
		out.Servers = append(out.Servers, ServerStat{Host: s.Host(), InUse: s.InUse(), Limit: s.Limit(), Errors: s.Errors()})
	}
	st.mu.Lock()
	if d := utcDay(now); d != st.day {
		st.day, st.dayBase = d, out.Total
	}
	out.Today = out.Total - st.dayBase
	for id, r := range st.reads {
		if r.expired(now) {
			delete(st.reads, id)
			continue
		}
		out.Reads = append(out.Reads, ReadStat{ID: r.id, Name: r.name, Bytes: r.bytes.Load(), Conns: int(r.conns.Load()),
			Started: r.started, Last: time.Unix(0, r.last.Load())})
	}
	for i := 1; i <= min(st.nfails, failureRing); i++ {
		out.Failures = append(out.Failures, st.fails[(st.nfails-i)%failureRing])
	}
	st.mu.Unlock()
	sort.Slice(out.Reads, func(i, j int) bool { return out.Reads[i].Started.Before(out.Reads[j].Started) })
	return out
}

// Host is the server's host name.
func (s *Server) Host() string {
	if host, _, err := net.SplitHostPort(s.Addr); err == nil {
		return host
	}
	return s.Addr
}

// InUse counts the connections a command holds now: open ones not idle in the pool.
func (s *Server) InUse() int { return max(len(s.slots)-len(s.idle), 0) }

// Limit is the cap on connections (USENET_CONNECTIONS_n).
func (s *Server) Limit() int { return cap(s.slots) }

// Errors counts the commands that failed since start: not a missing article, not a read
// the caller cancelled, not a stale pooled connection retried.
func (s *Server) Errors() int64 { return s.errs.Load() }
