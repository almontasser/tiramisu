package usenet

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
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
