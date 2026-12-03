// Package health is the daily health job (P13b): it measures every filed release (tracker
// scrapes for torrents, a tail read for Usenet releases, slow playback, upstream's failure
// counter), replaces the dead, thin and slow ones through the sync engines, and upgrades the
// worst seasons and films. It replaces the stack's swarm-health.py and refile-dead.py.
package health

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"strconv"
	"sync"
	"time"

	"tiramisu/internal/metadb"
)

// Tracker is a UDP tracker the scrape asks.
type Tracker struct {
	Host string
	Port int
}

func (t Tracker) String() string { return net.JoinHostPort(t.Host, strconv.Itoa(t.Port)) }

// DefaultTrackers are swarm-health.py's TRACKERS.
var DefaultTrackers = []Tracker{
	{"tracker.opentrackr.org", 1337},
	{"open.stealth.si", 80},
	{"tracker.torrent.eu.org", 451},
	{"open.demonii.com", 1337},
}

// Scrape constants, from swarm-health.py: 70 hashes a request (the highest count of the
// trackers that answer), each request tried twice with a 6 s wait for its answer.
const (
	scrapeBatch   = 70
	scrapeTries   = 2
	scrapeTimeout = 6 * time.Second
)

// BEP 15 framing.
const (
	bep15Magic   = 0x41727101980
	actionConn   = 0
	actionScrape = 2
)

var errNotOurs = errors.New("not an answer to our request")

func connectRequest(tid uint32) []byte {
	b := make([]byte, 16)
	binary.BigEndian.PutUint64(b, bep15Magic)
	binary.BigEndian.PutUint32(b[8:], actionConn)
	binary.BigEndian.PutUint32(b[12:], tid)
	return b
}

// parseConnect returns the connection id of a connect answer to tid.
func parseConnect(d []byte, tid uint32) (uint64, error) {
	if len(d) < 16 || binary.BigEndian.Uint32(d) != actionConn || binary.BigEndian.Uint32(d[4:]) != tid {
		return 0, errNotOurs
	}
	return binary.BigEndian.Uint64(d[8:]), nil
}

func scrapeRequest(cid uint64, tid uint32, hashes [][20]byte) []byte {
	b := make([]byte, 16, 16+20*len(hashes))
	binary.BigEndian.PutUint64(b, cid)
	binary.BigEndian.PutUint32(b[8:], actionScrape)
	binary.BigEndian.PutUint32(b[12:], tid)
	for _, h := range hashes {
		b = append(b, h[:]...)
	}
	return b
}

// parseScrape reads a scrape answer to tid for n hashes: seeders, completed, leechers each.
func parseScrape(d []byte, tid uint32, n int) ([]metadb.ScrapeCount, error) {
	if len(d) < 8 || binary.BigEndian.Uint32(d) != actionScrape || binary.BigEndian.Uint32(d[4:]) != tid || len(d) < 8+12*n {
		return nil, errNotOurs
	}
	out := make([]metadb.ScrapeCount, n)
	for i := range out {
		o := 8 + 12*i
		out[i] = metadb.ScrapeCount{
			Seeders:  int(binary.BigEndian.Uint32(d[o:])),
			Leechers: int(binary.BigEndian.Uint32(d[o+8:])),
		}
	}
	return out, nil
}

// scrapeOnce asks one tracker for one batch; false when it does not answer.
func scrapeOnce(ctx context.Context, addr *net.UDPAddr, batch [][20]byte, timeout time.Duration) ([]metadb.ScrapeCount, bool) {
	conn, err := net.DialUDP("udp", nil, addr)
	if err != nil {
		return nil, false
	}
	defer conn.Close()
	buf := make([]byte, 65536)
	roundTrip := func(req []byte) ([]byte, error) {
		if _, err := conn.Write(req); err != nil {
			return nil, err
		}
		_ = conn.SetReadDeadline(time.Now().Add(timeout))
		n, err := conn.Read(buf)
		return buf[:n], err
	}
	for range scrapeTries {
		if ctx.Err() != nil {
			return nil, false
		}
		tid := rand.Uint32()
		d, err := roundTrip(connectRequest(tid))
		if err != nil {
			continue
		}
		cid, err := parseConnect(d, tid)
		if err != nil {
			continue
		}
		tid = rand.Uint32()
		d, err = roundTrip(scrapeRequest(cid, tid, batch))
		if err != nil {
			continue
		}
		if got, err := parseScrape(d, tid, len(batch)); err == nil {
			return got, true
		}
	}
	return nil, false
}

// scrape asks every tracker for every hash, 70 a request, and keeps the highest count any
// tracker gave (swarm-health.py's rule). A hash no tracker answered for is left out: an
// unanswered batch gives no verdict.
func scrape(ctx context.Context, trackers []Tracker, hashes []string, timeout time.Duration, logf func(string, ...any)) map[string]metadb.ScrapeCount {
	var mu sync.Mutex
	best := map[string]metadb.ScrapeCount{}
	batches := (len(hashes) + scrapeBatch - 1) / scrapeBatch
	var wg sync.WaitGroup
	for _, tr := range trackers {
		wg.Add(1)
		go func(tr Tracker) {
			defer wg.Done()
			ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", tr.Host)
			if err != nil || len(ips) == 0 {
				logf("  %s: does not resolve: %v", tr.Host, err)
				return
			}
			addr := &net.UDPAddr{IP: ips[0], Port: tr.Port}
			answered := 0
			for i := 0; i < len(hashes); i += scrapeBatch {
				batch := hashes[i:min(i+scrapeBatch, len(hashes))]
				raw := make([][20]byte, len(batch))
				for j, h := range batch {
					if b, err := hex.DecodeString(h); err == nil && len(b) == 20 {
						copy(raw[j][:], b)
					}
				}
				got, ok := scrapeOnce(ctx, addr, raw, timeout)
				if !ok {
					continue
				}
				answered++
				mu.Lock()
				for j, h := range batch {
					c, seen := best[h]
					if !seen || got[j].Seeders > c.Seeders {
						c.Seeders = got[j].Seeders
					}
					c.Leechers = max(c.Leechers, got[j].Leechers)
					best[h] = c
				}
				mu.Unlock()
			}
			logf("  %s: %d of %d batches answered", tr.Host, answered, batches)
		}(tr)
	}
	wg.Wait()
	return best
}

// errString keeps a log line short.
func errString(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if len(s) > 120 {
		s = s[:120]
	}
	return fmt.Sprint(s)
}
