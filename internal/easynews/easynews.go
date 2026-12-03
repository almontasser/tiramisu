// Package easynews files Easynews posts as library releases. A search hit gets a made-up
// 40-hex id, so the stubs, caches and blacklists that key on an info hash take it as is,
// and its bytes are HTTPS range reads instead of torrent pieces.
package easynews

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// membersURL is a variable so tests can point the searches at a local server.
var membersURL = "https://members.easynews.com"

// SetMembersURLForTest points the searches and reads at another host and returns the previous one.
func SetMembersURLForTest(u string) string {
	old := membersURL
	membersURL = u
	return old
}

// Item is one posted video file and where to download it, or (Kind "set") a RAR set read
// over NNTP: Hash is then its first volume's, Filename the release name until it is filed and
// the file inside after, and Size likewise.
type Item struct {
	Kind     string `json:"kind,omitempty"`
	Hash     string `json:"hash"`
	Filename string `json:"filename"` // without the extension
	Ext      string `json:"ext"`      // with the dot
	Size     int64  `json:"size"`
	DownURL  string `json:"down_url,omitempty"`
	Farm     string `json:"farm,omitempty"`
	Port     string `json:"port,omitempty"`
	Vols     []Vol  `json:"vols,omitempty"` // a set's volumes, first first
	// NZB is the indexer's GUID of a set an indexer's NZB lays out (Hash "nzbgeek-<GUID>",
	// Filename the indexer's release name). Filed, it reads like any set: an older build
	// that knows no indexer still serves it.
	NZB string `json:"nzb,omitempty"`
}

// Vol is one volume of a RAR set, as Easynews lists it.
type Vol struct {
	Hash     string `json:"hash"`
	Filename string `json:"filename"`
	Ext      string `json:"ext"`
	Sig      string `json:"sig,omitempty"`
	Size     int64  `json:"size"`
}

// KindSet is a RAR set read over NNTP.
const KindSet = "set"

// ID is the release id the library files the item under: hex like an info hash, and never
// one, because it hashes a name space a torrent's info dictionary cannot produce.
func (it Item) ID() string {
	ns := "easynews:"
	if it.Kind == KindSet {
		ns = "easynews-set:"
	}
	sum := sha1.Sum([]byte(ns + it.Hash))
	return hex.EncodeToString(sum[:])
}

// Name is the file's name as the poster gave it.
func (it Item) Name() string { return it.Filename + it.Ext }

func (it Item) url() string {
	base := strings.TrimRight(it.DownURL, "/")
	if base == "" {
		base = membersURL + "/dl"
	}
	return fmt.Sprintf("%s/%s/%s/%s%s/%s%s", base, it.Farm, it.Port, it.Hash, it.Ext, url.PathEscape(it.Filename), it.Ext)
}

// Client talks to the Easynews members API.
type Client struct {
	user, pass string
	hc         *http.Client
	links      sync.Map // Item.Hash -> the download server's link the members URL redirected to

	slotsOnce sync.Once
	slots     chan struct{} // searches in flight, at most searchSlots
}

// ClientFromEnv reads EASYNEWS_USERNAME and EASYNEWS_PASSWORD; nil when either is unset.
// ponytail: credentials from the environment; Control Panel fields if it ever ships upstream.
func ClientFromEnv() *Client {
	user, pass := os.Getenv("EASYNEWS_USERNAME"), os.Getenv("EASYNEWS_PASSWORD")
	if user == "" || pass == "" {
		return nil
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 20 * time.Second
	return &Client{user: user, pass: pass, hc: &http.Client{Transport: tr}}
}

// reSample matches a sample's name: it scores like the release it comes from.
var reSample = regexp.MustCompile(`(?i)(^|[.\-_ ])sample$`)

// searchTimeout bounds one search; reads are bounded by their caller's context.
const searchTimeout = 20 * time.Second

// Easynews publishes no search limit. searchSlots is the cap other clients of its 2.0 search
// hold an account to, searches in flight: AIOStreams (3bc4e87a77,
// packages/core/src/builtins/easynews-search/api.ts:27-35), debrid-media-manager (7f501ffc02,
// src/services/easynews.ts:16) and streamnzb (a8c6e326d4, pkg/indexer/easynews/client.go:45).
// Past it Easynews answers with an empty body, which AIOStreams asks again once,
// emptyRetryAfter later (api.ts:222-226).
const (
	searchSlots     = 2
	emptyRetryAfter = 500 * time.Millisecond
)

// searchSlot waits for one of the account's search slots; release frees it.
func (c *Client) searchSlot(ctx context.Context) (release func(), err error) {
	c.slotsOnce.Do(func() { c.slots = make(chan struct{}, searchSlots) })
	select {
	case c.slots <- struct{}{}:
		return func() { <-c.slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Search returns the playable video posts matching query: .mkv and .mp4 only, nothing
// passworded or flagged as a virus.
func (c *Client) Search(ctx context.Context, query string) ([]Item, error) {
	pg, err := c.solr(ctx, query, url.Values{"fty[]": {"VIDEO"}, "pby": {"250"}})
	if err != nil {
		return nil, err
	}
	return videoItems(pg), nil
}

// searchRow is one search hit, the fields this package reads.
type searchRow struct {
	Hash     string `json:"0"`
	Filename string `json:"10"`
	Ext      string `json:"11"`
	RawSize  int64  `json:"rawSize"`
	Runtime  int    `json:"runtime"` // seconds
	Type     string `json:"type"`
	Passwd   bool   `json:"passwd"`
	Virus    bool   `json:"virus"`
	Sig      string `json:"sig"`
}

type searchPage struct {
	DownURL, Farm, Port string
	Rows                []searchRow
}

// solrSyntax is query syntax to Easynews' search engine: "Dune: Part Two" reads as a field
// query and the search answers with an empty body. Release names keep their dots and dashes.
var solrSyntax = strings.NewReplacer(":", " ", `"`, " ", "(", " ", ")", " ", "[", " ", "]", " ", "{", " ", "}", " ",
	"^", " ", "~", " ", "*", " ", "?", " ", `\`, " ", "!", " ", "+", " ", "&", " ", "|", " ", "/", " ")

// solr runs one search page with the parameters every search shares, plus extra, in one of
// the account's search slots. An empty answer is asked again once.
func (c *Client) solr(ctx context.Context, query string, extra url.Values) (*searchPage, error) {
	release, err := c.searchSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	for attempt := 0; ; attempt++ {
		body, err := c.solrOnce(ctx, query, extra)
		if err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(body)) > 0 || attempt == 1 {
			return decodePage(bytes.NewReader(body))
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(emptyRetryAfter):
		}
	}
}

// solrOnce sends one search and returns its body.
func (c *Client) solrOnce(ctx context.Context, query string, extra url.Values) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()
	query = strings.Join(strings.Fields(solrSyntax.Replace(query)), " ")
	q := url.Values{
		"fly": {"2"}, "sb": {"1"}, "pno": {"1"}, "u": {"1"}, "chxu": {"1"}, "chxgx": {"1"},
		"st": {"basic"}, "gps": {query}, "vv": {"1"}, "safeO": {"0"}, "s1": {"relevance"}, "s1d": {"-"},
	}
	for k, v := range extra {
		q[k] = v
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, membersURL+"/2.0/search/solr-search/?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(c.user, c.pass)
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("easynews search: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("easynews search: %s", resp.Status)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("easynews search: %w", err)
	}
	return body, nil
}

func decodePage(r io.Reader) (*searchPage, error) {
	var body struct {
		DownURL string            `json:"downURL"`
		Farm    string            `json:"dlFarm"`
		Port    json.RawMessage   `json:"dlPort"` // a number, sometimes a string
		Data    []json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(r).Decode(&body); err != nil {
		return nil, fmt.Errorf("easynews search: %w", err)
	}
	pg := &searchPage{DownURL: body.DownURL, Farm: body.Farm, Port: strings.Trim(string(body.Port), `"`)}
	for _, raw := range body.Data {
		var row searchRow
		if json.Unmarshal(raw, &row) != nil || row.Hash == "" || row.Filename == "" {
			continue
		}
		row.Ext = strings.ToLower(row.Ext)
		if row.Ext != "" && row.Ext[0] != '.' {
			row.Ext = "." + row.Ext
		}
		pg.Rows = append(pg.Rows, row)
	}
	return pg, nil
}

func parseSearch(r io.Reader) ([]Item, error) {
	pg, err := decodePage(r)
	if err != nil {
		return nil, err
	}
	return videoItems(pg), nil
}

func videoItems(pg *searchPage) []Item {
	var out []Item
	seen := map[string]bool{}
	for _, row := range pg.Rows {
		if row.RawSize <= 0 || row.Passwd || row.Virus || (row.Type != "" && row.Type != "VIDEO") ||
			(row.Ext != ".mkv" && row.Ext != ".mp4") || seen[row.Hash] ||
			reSample.MatchString(row.Filename) || (row.Runtime > 0 && row.Runtime < 90) {
			continue
		}
		seen[row.Hash] = true
		out = append(out, Item{Hash: row.Hash, Filename: row.Filename, Ext: row.Ext, Size: row.RawSize,
			DownURL: pg.DownURL, Farm: pg.Farm, Port: pg.Port})
	}
	return out
}

// Copy writes bytes [off, off+length) of the item into w, length -1 meaning to the end. It
// fails rather than write bytes from anywhere else: a server that ignores the range gets no
// second chance.
//
// The members URL answers with a redirect to a download server, which serves ranges without
// the login and keeps serving the same link. Reusing that link saves the redirect on every
// read after the first (measured through the VPN: 0.5 s a read with it, 5.6 s the first
// time). A reused link that fails before writing a byte is dropped and the read starts over
// from the members URL.
// ponytail: one HTTPS stream per read, 15 MB/s measured; parallel ranges if 4K remuxes stall.
func (c *Client) Copy(ctx context.Context, it Item, off, length int64, w io.Writer) error {
	if off < 0 {
		return fmt.Errorf("easynews: negative offset %d", off)
	}
	end := it.Size - 1
	if length >= 0 && off+length-1 < end {
		end = off + length - 1
	}
	if off > end {
		return nil // at or past the end of the file, or an empty range
	}
	if link, ok := c.links.Load(it.Hash); ok {
		n, err := c.copyFrom(ctx, link.(string), false, it, off, end, w)
		if err == nil || n > 0 || ctx.Err() != nil {
			return err
		}
		c.links.Delete(it.Hash)
	}
	_, err := c.copyFrom(ctx, it.url(), true, it, off, end, w)
	return err
}

func (c *Client) copyFrom(ctx context.Context, link string, login bool, it Item, off, end int64, w io.Writer) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return 0, err
	}
	if login {
		req.SetBasicAuth(c.user, c.pass)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, end))
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, fmt.Errorf("easynews: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusPartialContent:
		// The total is checked too: a file that is not the size the stub says breaks every
		// read near its end, the seek index first.
		if start, total, ok := contentRange(resp.Header.Get("Content-Range")); !ok || start != off || total != it.Size {
			return 0, fmt.Errorf("easynews: asked for byte %d of %s (%d bytes), got %q", off, it.Name(), it.Size, resp.Header.Get("Content-Range"))
		}
	case resp.StatusCode == http.StatusOK && off == 0:
	default:
		return 0, fmt.Errorf("easynews: %s for bytes %d-%d of %s", resp.Status, off, end, it.Name())
	}
	if login && resp.Request.URL.String() != link {
		c.links.Store(it.Hash, resp.Request.URL.String())
	}
	n, err := io.CopyBuffer(w, io.LimitReader(resp.Body, end-off+1), make([]byte, 256<<10))
	if err == nil && n < end-off+1 {
		err = fmt.Errorf("easynews: %s ended at byte %d of %d", it.Name(), off+n, end+1)
	}
	return n, err
}

// contentRange reads the first byte and the total of a "bytes first-last/total" Content-Range.
func contentRange(h string) (start, total int64, ok bool) {
	rest, ok := strings.CutPrefix(h, "bytes ")
	if !ok {
		return 0, 0, false
	}
	span, size, ok := strings.Cut(rest, "/")
	first, _, ok2 := strings.Cut(span, "-")
	if !ok || !ok2 {
		return 0, 0, false
	}
	start, err1 := strconv.ParseInt(strings.TrimSpace(first), 10, 64)
	total, err2 := strconv.ParseInt(strings.TrimSpace(size), 10, 64)
	return start, total, err1 == nil && err2 == nil
}

// warmTail and warmHead are what Check reads of a post before it is filed. The download
// server answers a region it has not served lately after up to 13 s, and the media server's
// first probe reads the tail (the seek index) and the head: read once here, they are warm.
// warmTail is the SSD tail warmup's size, which keeps them from then on.
const (
	warmTail = 16 << 20
	warmHead = 4 << 20
)

// Check files nothing: it reads the post's tail, whose range answer must carry the size the
// search reported, then its head.
func (c *Client) Check(ctx context.Context, it Item) error {
	if it.Size < 2 {
		return fmt.Errorf("easynews: %s is %d bytes", it.Name(), it.Size)
	}
	if err := c.Copy(ctx, it, max(1, it.Size-warmTail), warmTail, io.Discard); err != nil {
		return err
	}
	return c.Copy(ctx, it, 0, warmHead, io.Discard)
}

// ErrNoCredentials is a read or search of a filed item while Easynews is not configured.
var ErrNoCredentials = errors.New("easynews: EASYNEWS_USERNAME and EASYNEWS_PASSWORD are not set")
