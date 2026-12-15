package usenet

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/textproto"
	"strings"
	"testing"
	"time"
)

// fakeServer is an NNTP server over a pipe that answers every BODY and STAT with answer:
// "430", "423", "500", "hang" (never answers) or "close" (drops the connection).
func fakeServer(answer string) *Server {
	s := &Server{Addr: "fake-" + answer, slots: make(chan struct{}, 2), idle: make(chan *conn, 2)}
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
				switch {
				case answer == "hang":
					time.Sleep(time.Hour)
				case answer == "close":
					return
				case strings.HasPrefix(line, "STAT") || strings.HasPrefix(line, "BODY"):
					fmt.Fprintf(srv, "%s answer\r\n", answer)
				}
			}
		}()
		return client, nil
	}
	return s
}

// An article counts as missing only when every server answered 430 or 423: a server that
// failed otherwise, or a read the context ended, says nothing about the article.
func TestPartMissingOnlyOnNoSuchArticle(t *testing.T) {
	ctx := context.Background()
	if _, err := (Servers{fakeServer("430"), fakeServer("423")}).Part(ctx, "a@x"); !errors.Is(err, ErrNoArticle) {
		t.Errorf("430 then 423: %v; want ErrNoArticle", err)
	}
	for _, other := range []string{"500", "close"} {
		_, err := (Servers{fakeServer("430"), fakeServer(other)}).Part(ctx, "a@x")
		if err == nil || errors.Is(err, ErrNoArticle) {
			t.Errorf("430 then %s: %v; want an error that is not ErrNoArticle", other, err)
		}
		_, err = (Servers{fakeServer(other), fakeServer("430")}).Part(ctx, "a@x")
		if err == nil || errors.Is(err, ErrNoArticle) {
			t.Errorf("%s then 430: %v; want an error that is not ErrNoArticle", other, err)
		}
	}
	tctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := (Servers{fakeServer("hang")}).Part(tctx, "a@x"); err == nil || errors.Is(err, ErrNoArticle) {
		t.Errorf("a timeout: %v; want an error that is not ErrNoArticle", err)
	}
	if ok, err := (Servers{fakeServer("423")}).Has(ctx, "a@x"); ok || err != nil {
		t.Errorf("STAT 423: %v %v; want missing without an error", ok, err)
	}
}

// Check refuses a release when a server cannot answer, but only names an article missing
// when every server said it has none.
func TestCheckTellsMissingFromUnchecked(t *testing.T) {
	r := &Release{Volumes: []Volume{{IDs: []string{"a@x", "b@x"}}}}
	err := r.Check(context.Background(), Servers{fakeServer("430"), fakeServer("423")}, 1, 0)
	if !errors.Is(err, ErrNoArticle) {
		t.Errorf("430 and 423: %v; want ErrNoArticle", err)
	}
	err = r.Check(context.Background(), Servers{fakeServer("430"), fakeServer("500")}, 1, 0)
	if err == nil || errors.Is(err, ErrNoArticle) || !strings.Contains(err.Error(), "could not check") {
		t.Errorf("a server answering 500: %v; want a refusal that is not ErrNoArticle", err)
	}
}

// bodyServer is an NNTP server over a pipe that answers every BODY with the yEnc body art.
func bodyServer(name string, art []byte) *Server {
	s := &Server{Addr: name, slots: make(chan struct{}, 2), idle: make(chan *conn, 2)}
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
				if strings.HasPrefix(line, "BODY") {
					fmt.Fprint(srv, "222 body\r\n")
					for _, l := range strings.Split(strings.TrimSuffix(string(art), "\n"), "\n") {
						if strings.HasPrefix(l, ".") {
							l = "." + l
						}
						fmt.Fprintf(srv, "%s\r\n", l)
					}
					fmt.Fprint(srv, ".\r\n")
				}
			}
		}()
		return client, nil
	}
	return s
}

// A server that serves another file's article under a release's message-ID (seen on
// Newshosting and Easynews, 2026-12-08) makes way for the next server, which has the posted
// one; the stray article is never cached. With every server stray, the read fails as a bad
// article, not a missing one.
func TestAStrayArticleMakesWayForTheNextServer(t *testing.T) {
	data := []byte("the posted article")
	stray := bodyServer("stray", yencPart("98bae8a2d4da31d2", []byte("another file's bytes"), 76023873, 152905792))
	good := bodyServer("good", yencPart("v.part01.rar", data, 1, int64(len(data))))
	r := &Release{Name: "v.mkv", Size: int64(len(data)),
		Volumes: []Volume{{Name: "v.part01.rar", Size: int64(len(data)), PartSize: int64(len(data)), IDs: []string{"a@x"}}},
		Extents: []Extent{{Volume: 0, Offset: 0, Length: int64(len(data))}}}
	cache := NewCache(1 << 20)
	var b strings.Builder
	if err := r.Copy(context.Background(), Servers{stray, good}, cache, 0, -1, &b); err != nil || b.String() != string(data) {
		t.Fatalf("read %q, %v; want %q", b.String(), err, data)
	}
	if p, _ := cache.wrap(nil)(context.Background(), "a@x"); p.Begin != 1 {
		t.Fatalf("cached a part from byte %d", p.Begin)
	}
	err := r.Copy(context.Background(), Servers{stray}, nil, 0, -1, &strings.Builder{})
	if err == nil || errors.Is(err, ErrNoArticle) || !errors.Is(err, ErrStrayArticle) || Reason(err) != "bad article" {
		t.Fatalf("every server stray: %v (%q); want a bad article", err, Reason(err))
	}
	// Filing: a first article that is not a file's first makes way too.
	if _, err := Build(context.Background(), Servers{stray, good}, []NZBFile{{IDs: []string{"a@x"}}}, []string{"v.mkv"}); err != nil && strings.Contains(err.Error(), "starts at byte") {
		t.Fatalf("build took the stray first article: %v", err)
	}
}

// A server that closed its idle connections closed them all: the retry opens a new one rather
// than taking the next dead one from the pool, and the cap on connections holds.
func TestRetryNeverTakesAPooledConnection(t *testing.T) {
	s := fakeServer("430")
	for range cap(s.idle) {
		client, srv := net.Pipe()
		srv.Close()
		s.slots <- struct{}{}
		s.idle <- &conn{nc: client, tp: textproto.NewConn(client)}
	}
	if ok, err := s.Stat(context.Background(), "a@x"); ok || err != nil {
		t.Fatalf("with every pooled connection dead: %v %v; want the server's answer", ok, err)
	}
	if n := len(s.slots); n > cap(s.slots) || n != len(s.idle) {
		t.Errorf("%d slots held for %d idle connections", n, len(s.idle))
	}
}
