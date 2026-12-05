package usenet

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// articleServer is an NNTP server over a pipe that answers BODY <id> with articles[id] (430 for
// an unknown id). While hold is open, every BODY waits for it before answering.
func articleServer(addr string, conns int, articles map[string][]byte, hold <-chan struct{}) *Server {
	s := &Server{Addr: addr, slots: make(chan struct{}, conns), idle: make(chan *conn, conns)}
	s.dial = func(ctx context.Context) (net.Conn, error) {
		client, srv := net.Pipe()
		go func() {
			defer srv.Close()
			fmt.Fprint(srv, "200 ready\r\n")
			r := bufio.NewReader(srv)
			for {
				line, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if !strings.HasPrefix(line, "BODY <") {
					fmt.Fprint(srv, "500 what\r\n")
					continue
				}
				if hold != nil {
					<-hold
				}
				body, ok := articles[strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(line), "BODY <"), ">")]
				if !ok {
					fmt.Fprint(srv, "430 no such article\r\n")
					continue
				}
				fmt.Fprint(srv, "222 body follows\r\n")
				srv.Write(bytes.ReplaceAll(body, []byte("\n"), []byte("\r\n")))
				fmt.Fprint(srv, ".\r\n")
			}
		}()
		return client, nil
	}
	return s
}

// postRelease posts a file of n articles of part bytes as one video and returns its layout,
// articles and the bytes of all article bodies.
func postRelease(n, part int) (*Release, []byte, map[string][]byte, int64) {
	file := make([]byte, n*part)
	rand.New(rand.NewSource(1)).Read(file)
	v := Volume{Name: "film.mkv", Size: int64(len(file)), PartSize: int64(part)}
	arts := map[string][]byte{}
	var bodies int64
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("a%d@x", i)
		v.IDs = append(v.IDs, id)
		arts[id] = yencPart("film.mkv", file[i*part:(i+1)*part], int64(i*part+1), int64(len(file)))
		bodies += int64(len(arts[id]))
	}
	r := &Release{Name: "film.mkv", Size: int64(len(file)), Volumes: []Volume{v}, Extents: []Extent{{Volume: 0, Offset: 0, Length: int64(len(file))}}}
	return r, file, arts, bodies
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

// A read counts what the servers sent for it, total and per release, and leaves no
// connection marked in use.
func TestStatsCountWhatTheServersSent(t *testing.T) {
	rel, file, arts, bodies := postRelease(6, 3000)
	srv := articleServer("news.example.com:563", 4, arts, nil)
	st := NewStats(Servers{srv})
	ctx, w, done := st.Track(context.Background(), "rel1", "Film.2024.1080p", new(bytes.Buffer))
	err := rel.Copy(ctx, Servers{srv}, nil, 0, -1, w)
	done(err)
	if err != nil {
		t.Fatal(err)
	}
	if got := w.(*activeWriter).w.(*bytes.Buffer).Bytes(); !bytes.Equal(got, file) {
		t.Fatal("the read returned other bytes")
	}
	snap := st.Snapshot()
	if snap.Total != bodies || snap.Today != bodies {
		t.Errorf("total %d, today %d; want %d", snap.Total, snap.Today, bodies)
	}
	if len(snap.Reads) != 1 || snap.Reads[0].Bytes != bodies || snap.Reads[0].Name != "Film.2024.1080p" || snap.Reads[0].Conns != 0 {
		t.Errorf("reads %+v; want rel1 with %d bytes, no connections", snap.Reads, bodies)
	}
	want := ServerStat{Host: "news.example.com", InUse: 0, Limit: 4, Errors: 0}
	if len(snap.Servers) != 1 || snap.Servers[0] != want {
		t.Errorf("servers %+v; want %+v", snap.Servers, want)
	}
	if len(snap.Failures) != 0 {
		t.Errorf("failures %+v; want none", snap.Failures)
	}
}

// While a fetch waits on the server, the read and the server both show its connection.
func TestStatsShowConnectionsInUse(t *testing.T) {
	rel, _, arts, _ := postRelease(1, 3000)
	hold := make(chan struct{})
	srv := articleServer("news.example.com:563", 3, arts, hold)
	st := NewStats(Servers{srv})
	ctx, w, done := st.Track(context.Background(), "rel1", "Film", io.Discard)
	errc := make(chan error, 1)
	go func() { errc <- rel.Copy(ctx, Servers{srv}, nil, 0, -1, w) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		snap := st.Snapshot()
		if len(snap.Reads) == 1 && snap.Reads[0].Conns == 1 && snap.Servers[0].InUse == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no connection shown: %+v", snap)
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(hold)
	err := <-errc
	done(err)
	if err != nil {
		t.Fatal(err)
	}
	snap := st.Snapshot()
	if snap.Reads[0].Conns != 0 || snap.Servers[0].InUse != 0 {
		t.Errorf("after the read: %+v; want no connection in use", snap)
	}
}

// The day's count restarts at 00:00 UTC; the total does not.
func TestStatsTodayRestartsAtUTCMidnight(t *testing.T) {
	clk := &clock{t: time.Date(2026, 12, 5, 23, 59, 0, 0, time.UTC)}
	st := newStats(nil, clk.now)
	st.addBytes(1000)
	if s := st.Snapshot(); s.Today != 1000 || s.Total != 1000 {
		t.Fatalf("before midnight: today %d total %d", s.Today, s.Total)
	}
	clk.add(2 * time.Minute)
	if s := st.Snapshot(); s.Today != 0 || s.Total != 1000 {
		t.Fatalf("after midnight: today %d total %d; want 0 and 1000", s.Today, s.Total)
	}
	st.addBytes(300)
	if s := st.Snapshot(); s.Today != 300 || s.Total != 1300 {
		t.Fatalf("next day: today %d total %d; want 300 and 1300", s.Today, s.Total)
	}
	// Local midnight elsewhere is not UTC midnight.
	clk.t = time.Date(2026, 12, 6, 23, 30, 0, 0, time.FixedZone("Libya", 2*3600)) // 21:30 UTC, same UTC day
	if s := st.Snapshot(); s.Today != 300 {
		t.Fatalf("same UTC day: today %d; want 300", s.Today)
	}
}

// A read stays listed 30 s after its last activity; the next read then starts a new burst.
func TestStatsReadExpiresAfter30s(t *testing.T) {
	clk := &clock{t: time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)}
	st := newStats(nil, clk.now)
	_, w, done := st.Track(context.Background(), "rel1", "Film", io.Discard)
	clk.add(10 * time.Second)
	w.Write([]byte("x")) // activity: a write
	done(nil)
	first := st.Snapshot().Reads[0].Started

	clk.add(30 * time.Second)
	if s := st.Snapshot(); len(s.Reads) != 1 {
		t.Fatalf("30 s after: %d reads; want still listed", len(s.Reads))
	}
	clk.add(time.Second)
	if s := st.Snapshot(); len(s.Reads) != 0 {
		t.Fatalf("31 s after: %d reads; want none", len(s.Reads))
	}
	_, _, done = st.Track(context.Background(), "rel1", "Film", io.Discard)
	defer done(nil)
	if s := st.Snapshot(); len(s.Reads) != 1 || !s.Reads[0].Started.After(first) {
		t.Fatalf("a new read: %+v; want a new burst", s.Reads)
	}
}

// A read in progress never expires, however long it waits.
func TestStatsReadInProgressStays(t *testing.T) {
	clk := &clock{t: time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)}
	st := newStats(nil, clk.now)
	_, _, done := st.Track(context.Background(), "rel1", "Film", io.Discard)
	clk.add(5 * time.Minute)
	if s := st.Snapshot(); len(s.Reads) != 1 {
		t.Fatalf("a read in progress for 5 min: %d reads; want 1", len(s.Reads))
	}
	done(nil)
}

// The ring keeps the last 20 failures, newest first, each error cut to 120 chars.
func TestStatsFailureRing(t *testing.T) {
	clk := &clock{t: time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)}
	st := newStats(nil, clk.now)
	for i := 0; i < 25; i++ {
		clk.add(time.Second)
		st.Fail(fmt.Sprintf("r%d", i), "article missing", errors.New(strings.Repeat("é", 200)))
	}
	f := st.Snapshot().Failures
	if len(f) != 20 {
		t.Fatalf("%d failures; want 20", len(f))
	}
	if f[0].Name != "r24" || f[19].Name != "r5" || !f[0].Time.After(f[1].Time) {
		t.Errorf("order: first %s, last %s; want r24 .. r5", f[0].Name, f[19].Name)
	}
	if n := len([]rune(f[0].Error)); n != 120 {
		t.Errorf("error kept %d chars; want 120", n)
	}
}

// done records a failed read under its name and reason, but not a cancelled one or one whose
// consumer went away.
func TestStatsTrackRecordsRealFailuresOnly(t *testing.T) {
	st := NewStats(nil)
	_, _, done := st.Track(context.Background(), "a", "Film A", io.Discard)
	done(fmt.Errorf("article <x>: %w", ErrNoArticle))
	_, _, done = st.Track(context.Background(), "b", "Film B", io.Discard)
	done(io.ErrClosedPipe)
	ctx, cancel := context.WithCancel(context.Background())
	_, _, done = st.Track(ctx, "c", "Film C", io.Discard)
	cancel()
	done(errors.New("usenet x: read: use of closed connection"))
	_, _, done = st.Track(context.Background(), "d", "Film D", io.Discard)
	done(context.Canceled)
	f := st.Snapshot().Failures
	if len(f) != 1 || f[0].Name != "Film A" || f[0].Reason != "article missing" || !strings.Contains(f[0].Error, "no such article") {
		t.Fatalf("failures %+v; want only Film A, article missing", f)
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestReason(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("article <a>: %w", ErrNoArticle), "article missing"},
		{fmt.Errorf("usenet h: %w", os.ErrDeadlineExceeded), "server timeout"},
		{fmt.Errorf("usenet h: %w", &net.OpError{Op: "read", Err: timeoutErr{}}), "server timeout"},
		{context.DeadlineExceeded, "server timeout"},
		{fmt.Errorf("usenet h: %w", fmt.Errorf("%w: 481 bad %v", errLogin, nil)), "login refused"},
		{fmt.Errorf("usenet: the layout of x: %w", os.ErrNotExist), "layout missing"},
		{fmt.Errorf("usenet: no NNTP server is set (USENET_SERVER_1): %w", syscall.EIO), "no server set"},
		{errors.New("article <a>: yenc: crc32 mismatch"), "bad article"},
		{errors.New("usenet: article 3 of f.rar holds bytes 1-2 of 3, not from 7"), "bad article"},
		{fmt.Errorf("usenet h: %w", io.EOF), "connection error"},
		{fmt.Errorf("usenet h: %w", syscall.ECONNRESET), "connection error"},
		{fmt.Errorf("usenet h: %w", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}), "connection error"},
		{errors.New("usenet h: greeting 502 go away: <nil>"), "connection error"},
		{errors.New("usenet h: BODY: 500 what"), "server error"},
		{errors.New("something else"), "read error"},
	} {
		if got := Reason(c.err); got != c.want {
			t.Errorf("Reason(%v) = %q; want %q", c.err, got, c.want)
		}
	}
}

// A server counts the commands that failed: not a missing article, not a cancelled one.
func TestServerErrors(t *testing.T) {
	ctx := context.Background()
	s500, s430 := fakeServer("500"), fakeServer("430")
	(Servers{s500}).Part(ctx, "a@x")
	(Servers{s430}).Part(ctx, "a@x")
	if s500.Errors() != 1 || s430.Errors() != 0 {
		t.Errorf("500: %d errors, 430: %d; want 1 and 0", s500.Errors(), s430.Errors())
	}
	hang := fakeServer("hang")
	tctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	(Servers{hang}).Part(tctx, "a@x")
	if hang.Errors() != 0 {
		t.Errorf("a cancelled command: %d errors; want 0", hang.Errors())
	}
	_, _, arts, _ := postRelease(1, 100)
	arts["a0@x"] = bytes.Replace(arts["a0@x"], []byte("pcrc32="), []byte("pcrc32=zz"), 1)
	bad := articleServer("bad:563", 1, arts, nil)
	if _, err := (Servers{bad}).Part(ctx, "a0@x"); err == nil || bad.Errors() != 1 {
		t.Errorf("a garbled part: %v, %d errors; want an error and 1", err, bad.Errors())
	}
}

// Reads, snapshots and failures from many goroutines at once (run with -race).
func TestStatsConcurrent(t *testing.T) {
	rel, _, arts, bodies := postRelease(8, 2000)
	srv := articleServer("news.example.com:563", 4, arts, nil)
	ss := Servers{srv}
	st := NewStats(ss)
	cache := NewCache(1 << 20)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				st.Snapshot()
			}
		}
	}()
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := fmt.Sprintf("rel%d", i%3)
			ctx, w, done := st.Track(context.Background(), id, id, io.Discard)
			err := rel.Copy(ctx, ss, cache, int64(i*100), 5000, w)
			done(err)
			if err != nil {
				t.Error(err)
			}
			st.Fail(id, "read error", errors.New("x"))
		}()
	}
	wg.Wait()
	close(stop)
	snap := st.Snapshot()
	if snap.Total < bodies/8 || snap.Servers[0].InUse != 0 {
		t.Errorf("total %d, in use %d", snap.Total, snap.Servers[0].InUse)
	}
}

// A refused login's answer reaches logs and the dashboard without the login in it.
func TestLoginRefusalHidesTheLogin(t *testing.T) {
	s := NewServer("news.example.com:563", "alice-user", "s3cret-pass", 1)
	s.dial = func(ctx context.Context) (net.Conn, error) {
		client, srv := net.Pipe()
		go func() {
			defer srv.Close()
			fmt.Fprint(srv, "200 ready\r\n")
			r := bufio.NewReader(srv)
			r.ReadString('\n')
			fmt.Fprint(srv, "381 password please\r\n")
			r.ReadString('\n')
			fmt.Fprint(srv, "481 alice-user: s3cret-pass is wrong\r\n")
			r.ReadString('\n')
		}()
		return client, nil
	}
	_, err := (Servers{s}).Part(context.Background(), "a@x")
	if err == nil || Reason(err) != "login refused" {
		t.Fatalf("%v; want a refused login", err)
	}
	if strings.Contains(err.Error(), "alice-user") || strings.Contains(err.Error(), "s3cret-pass") {
		t.Errorf("the error carries the login: %v", err)
	}
}
