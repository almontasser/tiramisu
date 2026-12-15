// Package usenet reads files posted to Usenet: articles fetched over NNTP from the user's
// providers, decoded from yEnc, laid out by an NZB and, for a RAR set, mapped through the
// volumes' headers to the one file stored inside.
package usenet

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// ErrNoArticle is a 430 (or a 423): the server does not have the article (never posted there,
// expired or taken down). The next server may. Only this answer counts an article missing: a
// timeout, a refused connection or a part that fails its checks says nothing about it.
var ErrNoArticle = errors.New("usenet: no such article")

// cmdTimeout bounds one command and its answer, a whole article included.
const cmdTimeout = 60 * time.Second

// Server is one provider: an NNTPS address, its login and a cap on connections.
type Server struct {
	Addr       string // host:port
	user, pass string
	slots      chan struct{} // one per open connection, capacity = the cap
	idle       chan *conn
	dial       func(ctx context.Context) (net.Conn, error)
	stats      atomic.Pointer[Stats] // set by NewStats
	errs       atomic.Int64
}

type conn struct {
	nc net.Conn
	tp *textproto.Conn
}

// NewServer opens connections lazily, up to conns at once.
func NewServer(addr, user, pass string, conns int) *Server {
	conns = max(conns, 1)
	host, _, _ := net.SplitHostPort(addr)
	d := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 20 * time.Second}, Config: &tls.Config{ServerName: host}}
	return &Server{Addr: addr, user: user, pass: pass, slots: make(chan struct{}, conns), idle: make(chan *conn, conns),
		dial: func(ctx context.Context) (net.Conn, error) { return d.DialContext(ctx, "tcp", addr) }}
}

// Servers are the providers in the order they are asked.
type Servers []*Server

// ServersFromEnv reads USENET_SERVER_n (host:port, NNTPS), USENET_USER_n, USENET_PASS_n and
// USENET_CONNECTIONS_n (default 10) for n = 1..9, in that order.
func ServersFromEnv() Servers {
	var out Servers
	for n := 1; n <= 9; n++ {
		addr := os.Getenv(fmt.Sprintf("USENET_SERVER_%d", n))
		if addr == "" {
			continue
		}
		conns, err := strconv.Atoi(os.Getenv(fmt.Sprintf("USENET_CONNECTIONS_%d", n)))
		if err != nil || conns <= 0 {
			conns = 10
		}
		out = append(out, NewServer(addr, os.Getenv(fmt.Sprintf("USENET_USER_%d", n)), os.Getenv(fmt.Sprintf("USENET_PASS_%d", n)), conns))
	}
	return out
}

func (s *Server) get(ctx context.Context) (*conn, error) {
	select {
	case c := <-s.idle:
		return c, nil
	default:
	}
	select {
	case c := <-s.idle:
		return c, nil
	case s.slots <- struct{}{}:
		c, err := s.connect(ctx)
		if err != nil {
			<-s.slots
			return nil, err
		}
		return c, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// fresh opens a new connection, never a pooled one: a server that closed one idle connection
// has usually closed the others too. At the cap it closes an idle one to make room.
func (s *Server) fresh(ctx context.Context) (*conn, error) {
	for {
		select {
		case s.slots <- struct{}{}:
			c, err := s.connect(ctx)
			if err != nil {
				<-s.slots
				return nil, err
			}
			return c, nil
		default:
		}
		select {
		case c := <-s.idle:
			s.drop(c)
		case s.slots <- struct{}{}:
			<-s.slots // a slot came free: the loop takes it
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (s *Server) put(c *conn) {
	select {
	case s.idle <- c:
	default:
		s.drop(c)
	}
}

func (s *Server) drop(c *conn) {
	c.nc.Close()
	<-s.slots
}

func (s *Server) connect(ctx context.Context) (*conn, error) {
	nc, err := s.dial(ctx)
	if err != nil {
		return nil, fmt.Errorf("usenet %s: %w", s.Addr, err)
	}
	nc.SetDeadline(time.Now().Add(cmdTimeout))
	c := &conn{nc: nc, tp: textproto.NewConn(nc)}
	fail := func(err error) (*conn, error) {
		nc.Close()
		return nil, fmt.Errorf("usenet %s: %w", s.Addr, err)
	}
	if code, msg, err := c.tp.ReadCodeLine(0); err != nil || (code != 200 && code != 201) {
		return fail(fmt.Errorf("greeting %d %s: %v", code, msg, err))
	}
	if s.user != "" {
		code, msg, err := c.cmd("AUTHINFO USER %s", s.user)
		if err == nil && code == 381 {
			code, msg, err = c.cmd("AUTHINFO PASS %s", s.pass)
		}
		if err != nil || code != 281 {
			// The answer goes to logs and the dashboard: never with the login in it.
			msg = strings.ReplaceAll(msg, s.user, "[user]")
			if s.pass != "" {
				msg = strings.ReplaceAll(msg, s.pass, "[pass]")
			}
			return fail(fmt.Errorf("%w: %d %s %v", errLogin, code, msg, err))
		}
	}
	nc.SetDeadline(time.Time{})
	return c, nil
}

func (c *conn) cmd(format string, args ...any) (int, string, error) {
	if err := c.tp.PrintfLine(format, args...); err != nil {
		return 0, "", err
	}
	return c.tp.ReadCodeLine(0)
}

// do runs one command on a pooled connection. A connection that failed, or that the context
// interrupted, is closed rather than pooled: it may be mid-answer. The command gets one retry,
// always on a new connection, since the server may have closed the pooled ones while idle.
func (s *Server) do(ctx context.Context, f func(c *conn) error) error {
	for attempt := 0; ; attempt++ {
		open := s.get
		if attempt > 0 {
			open = s.fresh
		}
		c, err := open(ctx)
		if err != nil {
			if ctx.Err() == nil {
				s.errs.Add(1)
			}
			return err
		}
		c.nc.SetDeadline(time.Now().Add(cmdTimeout))
		stop := context.AfterFunc(ctx, func() { c.nc.SetDeadline(time.Unix(1, 0)) })
		r := readOf(ctx)
		if r != nil {
			r.conns.Add(1)
		}
		err = f(c)
		if r != nil {
			r.conns.Add(-1)
		}
		interrupted := !stop()
		switch {
		case interrupted:
			s.drop(c)
			return ctx.Err()
		case err == nil || errors.Is(err, ErrNoArticle):
			c.nc.SetDeadline(time.Time{})
			s.put(c)
			return err
		}
		s.drop(c)
		if attempt > 0 || ctx.Err() != nil {
			if ctx.Err() == nil {
				s.errs.Add(1)
			}
			return fmt.Errorf("usenet %s: %w", s.Addr, err)
		}
	}
}

// Body returns an article's body, dot-unstuffed, lines ending in \n.
func (s *Server) Body(ctx context.Context, id string) ([]byte, error) {
	var body []byte
	err := s.do(ctx, func(c *conn) error {
		code, msg, err := c.cmd("BODY <%s>", id)
		switch {
		case err != nil:
			return err
		case code == 430 || code == 423:
			return ErrNoArticle
		case code != 222:
			return fmt.Errorf("BODY: %d %s", code, msg)
		}
		body, err = io.ReadAll(c.tp.DotReader())
		return err
	})
	return body, err
}

// Stat reports whether the server has the article.
func (s *Server) Stat(ctx context.Context, id string) (bool, error) {
	var have bool
	err := s.do(ctx, func(c *conn) error {
		code, msg, err := c.cmd("STAT <%s>", id)
		switch {
		case err != nil:
			return err
		case code == 223:
			have = true
		case code != 430 && code != 423:
			return fmt.Errorf("STAT: %d %s", code, msg)
		}
		return nil
	})
	return have, err
}

type meterKey struct{}

type wantKey struct{}

type parallelKey struct{}

// Parallel is how many articles filing asks the servers for at once (first articles, volume
// tails and the article sample): half the first server's connection cap, so filing leaves the
// other half to playback, and never fewer than 8 (the earlier fixed count).
func (ss Servers) Parallel() int {
	if len(ss) == 0 {
		return 8
	}
	return max(8, cap(ss[0].slots)/2)
}

// Background is how many articles a background check (the health job's, which runs for hours)
// asks for at once: half the first server's connections, so playback keeps the other half.
// Parallel's floor of 8 is for filing, which holds them for seconds.
func (ss Servers) Background() int {
	if len(ss) == 0 {
		return 4
	}
	return max(1, cap(ss[0].slots)/2)
}

// WithParallel has the article checks within ctx ask the servers for n articles at once.
func WithParallel(ctx context.Context, n int) context.Context { return withParallel(ctx, n) }

// withParallel has filing, within ctx, ask the servers for n articles at once.
func withParallel(ctx context.Context, n int) context.Context {
	return context.WithValue(ctx, parallelKey{}, n)
}

// parallelOf is withParallel's n, 8 when unset (tests, a fetcher without servers).
func parallelOf(ctx context.Context) int {
	if n, ok := ctx.Value(parallelKey{}).(int); ok && n > 0 {
		return n
	}
	return 8
}

// withWant has Servers.Part, within ctx, check each server's decoded article with want: one
// that fails it makes way for the next server, as a part that fails to decode does. Servers
// have been seen to serve another file's article under a release's message-ID (one server
// answering with the stray article, another with the posted one), so where a part must sit
// is checked per server, not once after the first answer.
func withWant(ctx context.Context, want func(Part) error) context.Context {
	return context.WithValue(ctx, wantKey{}, want)
}

// WithMeter has the servers report, within ctx, the article bytes each one serves: the
// dashboard draws a release's servers as its peers.
func WithMeter(ctx context.Context, count func(server string, n int)) context.Context {
	return context.WithValue(ctx, meterKey{}, count)
}

// Part fetches and decodes an article from the first server that has it whole: a server that
// lacks it or sends a part that fails its checks (yEnc's, or the caller's: withWant) makes way
// for the next one. The error wraps
// ErrNoArticle only when every server answered that it has no such article.
func (ss Servers) Part(ctx context.Context, id string) (Part, error) {
	err := error(ErrNoArticle)
	missing := true
	for _, s := range ss {
		body, ferr := s.Body(ctx, id)
		if ferr == nil {
			s.stats.Load().addBytes(len(body))
			if r := readOf(ctx); r != nil {
				r.bytes.Add(int64(len(body)))
			}
			var p Part
			p, ferr = decodeYEnc(body)
			if ferr == nil {
				if want, ok := ctx.Value(wantKey{}).(func(Part) error); ok {
					if ferr = want(p); ferr != nil {
						// Another file's article under this ID: the server is fine, the
						// next one may hold the posted article.
						if ctx.Err() != nil {
							return Part{}, ctx.Err()
						}
						missing, err = false, ferr
						continue
					}
				}
			}
			if ferr == nil {
				if count, ok := ctx.Value(meterKey{}).(func(string, int)); ok {
					count(s.Addr, len(body))
				}
				return p, nil
			}
			s.errs.Add(1) // a part that fails its checks
		}
		if ctx.Err() != nil {
			return Part{}, ctx.Err()
		}
		if !errors.Is(ferr, ErrNoArticle) {
			missing, err = false, ferr
		} else if missing {
			err = ferr
		}
	}
	return Part{}, fmt.Errorf("article <%s>: %w", id, err)
}

// Has reports whether any server has the article.
func (ss Servers) Has(ctx context.Context, id string) (bool, error) {
	var last error
	for _, s := range ss {
		ok, err := s.Stat(ctx, id)
		if ok {
			return true, nil
		}
		if err != nil {
			last = err
		}
	}
	return false, last
}

// String names the servers, for logs.
func (ss Servers) String() string {
	names := make([]string, len(ss))
	for i, s := range ss {
		names[i] = s.Addr
	}
	return strings.Join(names, ", ")
}
