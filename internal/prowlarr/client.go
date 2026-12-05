package prowlarr

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"tiramisu/internal/catalog"
	"tiramisu/internal/catalog/fetchcache"
	"tiramisu/internal/library"
)

const (
	// requestTimeout bounds one request to one indexer (one page of it). Each request has its
	// own: one deadline over a whole parallel search let a queue of slow requests fail as a
	// timeout of the search. Measured: 3-7s idle, more under sync load.
	defaultRequestTimeout = 45 * time.Second
	// resolveHashTimeout bounds one 301->magnet lookup through Prowlarr's download proxy.
	resolveHashTimeout = 20 * time.Second
	// pageSize and maxResults page a request as Sonarr does (HttpIndexerBase: IsFullPage,
	// MaxNumResultsPerQuery): while a page is full, the next offset, up to 1,000 results.
	pageSize   = 100
	maxResults = 1000
)

// requestTimeout is defaultRequestTimeout; a variable so tests can shorten it.
var requestTimeout = defaultRequestTimeout

// Client queries the Prowlarr API and returns results in Stremio/Torrentio format.
// Thread-safe: all methods are safe for concurrent use.
type Client struct {
	cfg        ConfigProwlarr
	httpClient *http.Client
	searchURL  string
	shared     *shared // the indexers and what they showed, shared by every client of this Prowlarr
}

// NewClient creates a Prowlarr client from the given configuration.
// Returns nil if Prowlarr is not enabled.
func NewClient(cfg ConfigProwlarr) *Client {
	if !cfg.Enabled {
		return nil
	}
	return &Client{
		cfg: cfg,
		httpClient: &http.Client{
			// Slightly above requestTimeout: the per-request deadline must fire first, or
			// every slow search would be retried up to three times by catalog.Do.
			Timeout: defaultRequestTimeout + 5*time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        32,
				MaxIdleConnsPerHost: 32, // one request per indexer and query, in parallel
				IdleConnTimeout:     90 * time.Second,
			},
		},
		searchURL: cfg.URL + "/api/v1/search",
		shared:    sharedFor(cfg),
	}
}

// Status is what a search established. Complete keeps upstream's meaning: every logical
// query (the id searches, each title query) was answered by at least one of its indexers.
// Strict is true only when every request the search sent answered HTTP 200 on every page,
// Prowlarr's indexer status was read, and the Usenet budget skipped none: a drop without
// replacement needs it. An indexer Prowlarr has in its back-off is left out of the search,
// as Sonarr leaves it out (IndexerFactory.FilterBlockedIndexers): it is no failure and
// changes neither flag, unless it leaves no torrent indexer or no indexer at all.
type Status struct {
	Complete bool
	Strict   bool
}

// FetchTorrents queries Prowlarr and returns Stremio-format streams.
// contentType is "movie" or "series". title is the show/movie name.
// year is the release year and is only used as a keyword-search qualifier for movies
// (a series' year reflects season 1's air date, not later seasons, so it isn't used there).
// seasons is optional and used for series keyword search (e.g. "title s01").
//
// An error means the search itself did not complete - every query failed or timed out.
// That is not the same as a search that ran and found nothing, and callers must not cache
// it as "no releases exist": a slow Prowlarr would otherwise blacklist the title for a day.
func (c *Client) FetchTorrents(ctx context.Context, imdbID, contentType, title string, year int, seasons ...int) ([]Stream, error) {
	if c == nil {
		return []Stream{}, nil
	}
	return c.FetchTorrentsFiltered(ctx, imdbID, contentType, title, year, nil, seasons...)
}

// FetchTorrentsFiltered is FetchTorrents with a gate applied before the info hashes are
// resolved. Callers that already know which releases they will discard should pass it:
// each resolution is a serialised round trip through Prowlarr, so gating afterwards
// pays for candidates that are thrown away moments later. A nil keep behaves exactly
// like FetchTorrents.
func (c *Client) FetchTorrentsFiltered(ctx context.Context, imdbID, contentType, title string, year int, keep func(Stream) bool, seasons ...int) ([]Stream, error) {
	streams, _, err := c.FetchTorrentsStatus(ctx, imdbID, contentType, title, year, keep, seasons...)
	return streams, err
}

// FetchTorrentsStatus is FetchTorrentsFiltered with the search's own health reported
// back: complete is false when some queries failed while others answered. The streams
// are still usable, but "nothing found" cannot be read as "nothing exists".
func (c *Client) FetchTorrentsStatus(ctx context.Context, imdbID, contentType, title string, year int, keep func(Stream) bool, seasons ...int) ([]Stream, bool, error) {
	streams, st, err := c.fetchStatus(ctx, legacyQuery(imdbID, contentType, title, year, seasons), keep, true)
	return streams, st.Complete, err
}

// FetchCandidates is FetchTorrentsStatus without resolving any hash: a release the
// indexer listed without one comes back with an empty InfoHash and its DownloadURL,
// and the caller resolves it only if it picks it (FetchTorrent). Resolving is a round
// trip per release, so resolving them all paid for every candidate to use one.
func (c *Client) FetchCandidates(ctx context.Context, imdbID, contentType, title string, year int, keep func(Stream) bool, seasons ...int) ([]Stream, bool, error) {
	streams, st, err := c.fetchStatus(ctx, legacyQuery(imdbID, contentType, title, year, seasons), keep, false)
	return streams, st.Complete, err
}

// FetchQuery is FetchCandidates for a full Query (TVDB id, daily dates, extra tags), with
// both completeness flags.
func (c *Client) FetchQuery(ctx context.Context, q Query, keep func(Stream) bool) ([]Stream, Status, error) {
	return c.fetchStatus(ctx, q, keep, false)
}

func legacyQuery(imdbID, contentType, title string, year int, seasons []int) Query {
	q := Query{Type: contentType, IMDb: imdbID, Title: title, Seasons: seasons}
	if contentType != "series" {
		q.Type, q.Year = "movie", year
	}
	return q
}

// answer is what one search returned, as fetchcache keeps it.
type answer struct {
	results []ProwlarrResult
	strict  bool
}

func (c *Client) fetchStatus(ctx context.Context, q Query, keep func(Stream) bool, resolve bool) ([]Stream, Status, error) {
	if c == nil {
		return []Stream{}, Status{Complete: true}, nil
	}
	key := q.cacheKey() + "\x00" + c.cfg.Key()
	// Two Library searches of one title (the profile's and the kept-out releases) share one query.
	ans, whole, err := fetchcache.Do(ctx, key, func() (answer, bool, error) {
		r, p, strict, err := c.search(ctx, q)
		return answer{r, strict}, !p, err
	})
	if err != nil {
		return []Stream{}, Status{}, err
	}
	partial := !whole
	results := slices.Clone(ans.results) // the cached slice is shared
	streams, unresolved := c.mapStreams(ctx, results, keep, resolve)
	// A release whose hash never resolved was dropped in silence, and a search that
	// produced nothing BECAUSE of that is an indexer or proxy failure, not proof the
	// title is dead: the caller must not condemn a stub on it. One unresolvable result
	// among usable ones is not enough to invalidate the search, though - an indexer
	// that never resolves would otherwise switch the reaper off for good. Only torrents
	// count: a Usenet result never makes a search complete (design Q2, rule 2).
	torrents := 0
	for _, s := range streams {
		if !s.IsUsenet() {
			torrents++
		}
	}
	complete := !partial && (torrents > 0 || unresolved == 0)
	return streams, Status{Complete: complete, Strict: complete && ans.strict}, nil
}

// requestOutcome is what one request (every page of it) returned.
type requestOutcome struct {
	items    []ProwlarrResult
	answered bool // its first page answered HTTP 200
	whole    bool // every page it asked for answered
	skipped  bool // the Usenet budget sent no request at all
	cut      bool // the Usenet budget stopped its paging
}

// search plans the query per indexer and runs it, the indexers in parallel and each one's
// requests in turn, every request with its own deadline. partial means a logical query failed while another answered; strict, see Status.
// An error means no search ran: the indexers are unknown, none carries the tags, none can
// search this, or every query failed.
func (c *Client) search(ctx context.Context, q Query) (results []ProwlarrResult, partial, strict bool, err error) {
	cat, err := c.catalogue(ctx)
	if err != nil {
		return nil, false, false, err
	}
	targets, err := cat.targets(c.cfg.Tags(), q.ExtraTags, c.cfg.Usenet && !q.NoUsenet)
	if err != nil {
		return nil, false, false, err
	}
	all := plan(q, targets, c.shared.idTextWorth)
	if len(all) == 0 {
		return nil, false, false, fmt.Errorf("prowlarr: no tagged indexer can search this %s", q.Type)
	}

	// Leave out the indexers Prowlarr has in its back-off: it answers HTTP 400 for them.
	till, statusErr := c.backedOff(ctx)
	reqs, leftOut, torrentsAllOut := withoutBackedOff(all, targets, till, time.Now())
	c.shared.logLeftOut("searches", leftOut, till)
	if len(reqs) == 0 {
		return nil, false, false, errAllBackedOff(leftOut, till)
	}

	// The indexers in parallel, each one's requests one after another: Sonarr searches a
	// series season after season (SeriesSearchService), each season going to every indexer at
	// once (ReleaseSearchService). Prowlarr runs one indexer's requests in turn under its rate
	// limit, so 25 seasons sent at once queued there past the request deadline and left the
	// search partial (Doctor Who, 2026-12-05). After a request the indexer did not answer, its
	// other requests are not sent, as Sonarr leaves a failing indexer out, rather than each
	// waiting out its own deadline; they count as failed, as their timeouts would have. A
	// shared cap would still let a stalled indexer starve the others.
	outs := make([]requestOutcome, len(reqs))
	byIndexer := map[int][]int{}
	for i, r := range reqs {
		byIndexer[r.indexer] = append(byIndexer[r.indexer], i)
	}
	var wg sync.WaitGroup
	for _, idx := range byIndexer {
		wg.Add(1)
		go func() {
			defer wg.Done()
			failed := false
			for _, i := range idx {
				if failed {
					// Counted as failed, as its own timeout would have been: not as a request
					// that never ran, or a search could end complete without asking for it.
					outs[i] = requestOutcome{}
					continue
				}
				outs[i] = c.runRequest(ctx, reqs[i])
				failed = !outs[i].answered && !outs[i].skipped
			}
		}()
	}
	wg.Wait()

	c.shared.recordIDText(reqs, outs)

	// A logical query fails only when none of its indexers answered, as when Prowlarr fanned
	// it out and skipped the failing ones: one indexer that is always down must not make
	// every search partial and keep the reaper off for good. A request the budget skipped
	// is in no query: it never ran. Usenet requests are queries of their own: a Usenet answer
	// never makes a torrent query answered (design Q2, rule 2), and a Usenet failure leaves
	// the search partial only when it asked nothing else.
	answered := map[string]bool{}
	usenetAnswered := map[string]bool{}
	strict = statusErr == nil
	var lastErr error
	for i, r := range reqs {
		o := outs[i]
		if o.skipped || o.cut || !o.whole {
			strict = false
		}
		if o.skipped {
			continue
		}
		if r.usenet {
			usenetAnswered[r.group] = usenetAnswered[r.group] || o.answered
		} else {
			answered[r.group] = answered[r.group] || o.answered
		}
		if !o.answered {
			lastErr = fmt.Errorf("indexer %d, query %q failed", r.indexer, r.query())
		}
	}
	if statusErr != nil {
		log.Printf("[Prowlarr] indexer status unknown (%v): the search is not strict", statusErr)
	}
	failures, usenetFailures := 0, 0
	for _, ok := range answered {
		if !ok {
			failures++
		}
	}
	for _, ok := range usenetAnswered {
		if !ok {
			usenetFailures++
		}
	}
	if len(answered)+len(usenetAnswered) == 0 {
		return nil, false, false, fmt.Errorf("prowlarr: the Usenet query budget (usenet.daily_query_budget) is spent and no other indexer was asked")
	}
	if failures+usenetFailures == len(answered)+len(usenetAnswered) {
		return nil, false, false, fmt.Errorf("all %d Prowlarr queries failed: %w", failures+usenetFailures, lastErr)
	}
	if len(answered) == 0 {
		failures = usenetFailures // a Usenet-only search: its own queries decide
	}
	if torrentsAllOut {
		// Back-off left only Usenet indexers: a Usenet answer never makes a search complete
		// (design Q2, rule 2), as when those torrent indexers failed.
		failures++
	}

	// Merge, keeping the first copy of each release: by info hash, by the Usenet id, else by
	// guid for a torrent listed without a hash (resolved later from its download link). A
	// release any id search returned is marked so, whichever copy is kept.
	seen := map[string]int{}
	for i, o := range outs {
		for _, r := range o.items {
			r.FoundByID = reqs[i].byID
			key, ok := releaseKey(&r)
			if !ok {
				continue
			}
			if at, dup := seen[key]; dup {
				results[at].FoundByID = results[at].FoundByID || r.FoundByID
				// The ids another indexer tagged the release with decide whose it is: kept too.
				k := &results[at]
				k.ImdbID, k.TmdbID, k.TvdbID = cmp.Or(k.ImdbID, r.ImdbID), cmp.Or(k.TmdbID, r.TmdbID), cmp.Or(k.TvdbID, r.TvdbID)
				continue
			}
			seen[key] = len(results)
			results = append(results, r)
		}
	}
	return results, failures > 0, strict && failures == 0, nil
}

// withoutBackedOff drops the requests to indexers Prowlarr has in its back-off at now and
// lists those indexers. torrentsAllOut is true when the plan had torrent requests and every
// one of them was dropped.
func withoutBackedOff(reqs []request, targets []target, till map[int]time.Time, now time.Time) (kept []request, leftOut []indexerInfo, torrentsAllOut bool) {
	info := make(map[int]indexerInfo, len(targets))
	for _, t := range targets {
		info[t.ID] = t.indexerInfo
	}
	seen := map[int]bool{}
	torrents, keptTorrents := 0, 0
	for _, r := range reqs {
		if !r.usenet {
			torrents++
		}
		if _, out := inBackOff(till, r.indexer, now); out {
			if !seen[r.indexer] {
				seen[r.indexer] = true
				leftOut = append(leftOut, info[r.indexer])
			}
			continue
		}
		if !r.usenet {
			keptTorrents++
		}
		kept = append(kept, r)
	}
	return kept, leftOut, torrents > 0 && keptTorrents == 0
}

// releaseKey normalises r for the merge and returns what identifies it: the info hash, the
// Usenet id, else the guid of a torrent listed without a hash (resolved later from its download
// link). A malformed hash is treated as missing; some indexers give only the magnet. ok is
// false for a result nothing can file.
func releaseKey(r *ProwlarrResult) (key string, ok bool) {
	if r.IsUsenet() {
		if r.Guid == "" || r.DownloadUrl == "" {
			return "", false
		}
		key, _ = UsenetID(r.Guid, r.Indexer)
		r.InfoHash, r.MagnetUrl = "", ""
		return key, true
	}
	r.InfoHash = HexHash(r.InfoHash)
	if r.InfoHash == "" {
		r.InfoHash = HexHash(library.HashFromMagnet(r.MagnetUrl))
	}
	switch {
	case r.InfoHash != "":
		return strings.ToLower(r.InfoHash), true
	case r.DownloadUrl != "":
		return r.Guid, true
	}
	return "", false
}

// UsenetOn reports whether searches may reach the Usenet indexers (prowlarr.usenet).
func (c *Client) UsenetOn() bool { return c != nil && c.cfg.Usenet }

// runRequest sends one request, paging while a page comes back full, up to maxResults. Each
// page has its own deadline. A request to a Usenet indexer counts against the daily budget,
// every page of it.
func (c *Client) runRequest(ctx context.Context, r request) requestOutcome {
	var out requestOutcome
	seen := map[string]bool{}
	for offset := 0; offset < maxResults; offset += pageSize {
		if r.usenet && !budget.take() {
			if offset == 0 {
				out.skipped = true
				log.Printf("[Prowlarr] Usenet query budget spent: indexer %d not asked for %q", r.indexer, r.query())
			} else {
				out.cut = true
			}
			return out
		}
		p := cloneValues(r.params)
		p.Set("limit", strconv.Itoa(pageSize))
		p.Set("offset", strconv.Itoa(offset))
		page, err := c.page(ctx, p)
		if err != nil {
			return out
		}
		if offset == 0 {
			out.answered = true
		}
		fresh := 0
		for _, it := range page {
			k := it.Guid
			if k == "" {
				k = it.InfoHash + "\x00" + it.Title
			}
			if !seen[k] {
				seen[k] = true
				fresh++
				out.items = append(out.items, it)
			}
		}
		// A short page is the last; so is one that adds nothing, from an indexer that
		// ignores the offset.
		if len(page) < pageSize || fresh == 0 {
			break
		}
	}
	out.whole = true
	return out
}

// page runs one search request under its own deadline.
func (c *Client) page(ctx context.Context, params url.Values) ([]ProwlarrResult, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	return c.queryCtx(ctx, params)
}

func cloneValues(v url.Values) url.Values {
	out := make(url.Values, len(v))
	for k, vs := range v {
		out[k] = slices.Clone(vs)
	}
	return out
}

// SearchOptions narrows one free-text search.
type SearchOptions struct {
	Categories []int
	IndexerIDs []int
}

// SearchWithOptions runs one free-text query with the given narrowing, under its own
// deadline. It asks only the tagged torrent indexers: those of opts.IndexerIDs that carry a
// tag, or all of them when it names none. indexerIds and categories go as repeated
// parameters: Prowlarr answers a comma-joined list with HTTP 400.
func (c *Client) SearchWithOptions(ctx context.Context, query string, opts SearchOptions) ([]ProwlarrResult, error) {
	if c == nil {
		return nil, fmt.Errorf("prowlarr: client is disabled")
	}
	cat, err := c.catalogue(ctx)
	if err != nil {
		return nil, err
	}
	targets, err := cat.targets(c.cfg.Tags(), nil, false)
	if err != nil {
		return nil, err
	}
	var ids []int
	var leftOut []indexerInfo
	till, _ := c.backedOff(ctx) // unknown: nothing is left out
	now := time.Now()
	for _, t := range targets {
		if !t.Usenet && (len(opts.IndexerIDs) == 0 || slices.Contains(opts.IndexerIDs, t.ID)) {
			if _, out := inBackOff(till, t.ID, now); out {
				leftOut = append(leftOut, t.indexerInfo)
				continue
			}
			ids = append(ids, t.ID)
		}
	}
	c.shared.logLeftOut("searches", leftOut, till)
	if len(ids) == 0 && len(leftOut) > 0 {
		return nil, errAllBackedOff(leftOut, till)
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("prowlarr: none of indexers %v is an enabled torrent indexer with the tag %s", opts.IndexerIDs, strings.Join(c.cfg.Tags(), " or "))
	}
	params := url.Values{"type": {"search"}, "query": {query}, "limit": {strconv.Itoa(pageSize)}}
	for _, cat := range opts.Categories {
		params.Add("categories", strconv.Itoa(cat))
	}
	for _, id := range ids {
		params.Add("indexerIds", strconv.Itoa(id))
	}
	return c.page(ctx, params)
}

// Search runs one free-text query and returns the raw results. It is the generic
// entry point for callers whose query is not an IMDb id, such as the music importer.
// categories, when non-empty, restricts the search to those indexer category ids.
func (c *Client) Search(ctx context.Context, query string, categories ...int) ([]ProwlarrResult, error) {
	return c.SearchWithOptions(ctx, query, SearchOptions{Categories: categories})
}

// ResolveHash follows a result's download link to its magnet and returns the info
// hash. Indexers like RuTracker expose no hash in the search response, only this
// link, so callers that gate on the hash resolve it here.
func (c *Client) ResolveHash(ctx context.Context, downloadURL string) string {
	if c == nil || strings.TrimSpace(downloadURL) == "" {
		return ""
	}
	return c.resolveHashFromDownloadURL(ctx, downloadURL)
}

// maxTorrentBytes bounds a .torrent download: real ones are a few hundred KB.
const maxTorrentBytes = 8 << 20

// FetchTorrent fetches the release a download link points to: a .torrent (an indexer
// logged in with the user's account serves one, with their passkey tracker and the
// metadata) or a redirect to a magnet (its trackers). Called for the release a sync
// picks, never for every result.
func (c *Client) FetchTorrent(ctx context.Context, downloadURL string) (library.TorrentSource, error) {
	if c == nil || strings.TrimSpace(downloadURL) == "" {
		return library.TorrentSource{}, fmt.Errorf("no download link")
	}
	ctx, cancel := context.WithTimeout(ctx, resolveHashTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", downloadURL, nil)
	if err != nil {
		return library.TorrentSource{}, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
	noRedirect := &http.Client{
		Timeout:       resolveHashTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		return library.TorrentSource{}, fmt.Errorf("fetch release: %s", library.RedactSecrets(err.Error()))
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusMovedPermanently || resp.StatusCode == http.StatusFound:
		return library.ParseMagnetSource(resp.Header.Get("Location"))
	case resp.StatusCode == http.StatusOK:
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxTorrentBytes+1))
		if err != nil {
			return library.TorrentSource{}, err
		}
		if len(data) > maxTorrentBytes {
			return library.TorrentSource{}, fmt.Errorf("release file larger than %d bytes", maxTorrentBytes)
		}
		return library.ParseTorrentFile(data)
	default:
		return library.TorrentSource{}, fmt.Errorf("fetch release: status %d", resp.StatusCode)
	}
}

// queryCtx runs one Prowlarr search and returns the raw results. The API key goes in a
// header, so no URL this logs carries it.
func (c *Client) queryCtx(ctx context.Context, params url.Values) ([]ProwlarrResult, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", c.searchURL, nil)
	if err != nil {
		log.Printf("[Prowlarr] Error building request: %v", err)
		return nil, err
	}
	req.URL.RawQuery = params.Encode()

	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Api-Key", c.cfg.APIKey)

	// catalog.Do adds retry (network errors/5xx) with exponential backoff, bounded by ctx's deadline.
	resp, err := catalog.Do(ctx, c.httpClient, req)
	if err != nil {
		log.Printf("[Prowlarr] Error fetching from API (indexers %v, query %q): %s", params["indexerIds"], params.Get("query"), redactURLs(err.Error()))
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		log.Printf("[Prowlarr] API returned status %d (indexers %v, query %q)", resp.StatusCode, params["indexerIds"], params.Get("query"))
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}

	var results []ProwlarrResult
	if err := json.NewDecoder(resp.Body).Decode(&results); err != nil {
		log.Printf("[Prowlarr] Error decoding response: %v", err)
		return nil, err
	}
	return results, nil
}

// mapToStremioFormat converts raw Prowlarr results to Stremio/Torrentio stream format.
// Results without infoHash but with a downloadUrl have their hash resolved via a
// lightweight GET request that follows Prowlarr's 301→magnet redirect.
// Resolution is performed concurrently (up to 5 goroutines).
func (c *Client) mapToStremioFormat(results []ProwlarrResult) []Stream {
	streams, _ := c.mapToStremioFiltered(context.Background(), results, nil)
	return streams
}

// toStream builds the Stream a result maps to. Everything except InfoHash is known
// before resolution, which is what lets a caller gate on it first. A Usenet result has no
// seeders (the profiles give it their usenet_score instead), carries its id as its hash and
// keeps its link out of DownloadURL.
func (c *Client) toStream(res ProwlarrResult) Stream {
	resTag := resolveResolution(res.Quality.Quality.Resolution, res.Title)
	sizeGB := float64(res.Size) / (1024 * 1024 * 1024)
	s := Stream{
		InfoHash:      res.InfoHash,
		SizeGB:        sizeGB,
		DownloadURL:   res.DownloadUrl,
		BehaviorHints: BehaviorHints{BingeGroup: fmt.Sprintf("prowlarr-%s", resTag)},
		Protocol:      "torrent",
		IndexerID:     res.IndexerID,
		Grabs:         int(res.Grabs),
		PublishDate:   res.PublishDate,
		SizeBytes:     res.Size,
		TvdbID:        int(res.TvdbID),
		ImdbID:        int(res.ImdbID),
		TmdbID:        int(res.TmdbID),
		ByID:          res.FoundByID,
	}
	seeders, leechers := res.Seeders, res.Leechers
	if res.IsUsenet() {
		s.Protocol, s.DownloadURL, s.nzbURL = "usenet", "", res.DownloadUrl
		s.InfoHash, _ = UsenetID(res.Guid, res.Indexer)
		seeders, leechers = 0, 0
	}
	s.Name = fmt.Sprintf("Torrentio\n%s", resTag)
	if res.IsUsenet() {
		s.Name = fmt.Sprintf("Usenet\n%s", resTag)
	}
	s.Title = fmt.Sprintf("%s\n👤 %d ⬇️ %d\n💾 %.2fGB", res.Title, seeders, leechers, sizeGB)
	return s
}

// usenetRelease is what the Usenet store learns of a result to file it later.
func usenetRelease(res ProwlarrResult) UsenetRelease {
	id, guid := UsenetID(res.Guid, res.Indexer)
	return UsenetRelease{ID: id, GUID: guid, Title: res.Title, Size: res.Size, IndexerID: res.IndexerID,
		Indexer: res.Indexer, DownloadURL: res.DownloadUrl}
}

// mapToStremioFiltered is mapToStremioFormat with an optional gate applied BEFORE the
// hashes are resolved. Resolution is a serialised round trip through Prowlarr (the
// proxy handles one at a time), so resolving a release the caller will discard a
// moment later is the dominant cost of a search: on a real query 68 of 78 results
// were rejected by the engine's own gates after being resolved.
//
// keep receives the Stream as it will be returned, with InfoHash still empty for the
// ones that need resolving. A nil keep resolves everything, which is the old behaviour.
// It also returns how many kept results had to be dropped because their hash could not
// be resolved, so the caller can tell an empty answer from a degraded one.
func (c *Client) mapToStremioFiltered(ctx context.Context, results []ProwlarrResult, keep func(Stream) bool) ([]Stream, int) {
	return c.mapStreams(ctx, results, keep, true)
}

// mapStreams is mapToStremioFiltered; with resolve false the releases without a hash
// are returned as they are, with their DownloadURL, instead of being resolved.
func (c *Client) mapStreams(ctx context.Context, results []ProwlarrResult, keep func(Stream) bool, resolve bool) ([]Stream, int) {
	if len(results) == 0 {
		return []Stream{}, 0
	}

	// V1.7.3: Sort by size descending immediately. This ensures that high-quality
	// 4K releases (usually the largest) are at the top and get their infoHashes
	// resolved first if missing.
	sort.Slice(results, func(i, j int) bool {
		return results[i].Size > results[j].Size
	})

	// Separate results: those with hash are ready, those without need resolution.
	type indexed struct {
		idx int
		res ProwlarrResult
	}
	ready := make([]ProwlarrResult, 0, len(results))
	needsResolution := make([]indexed, 0)
	var usenet []ProwlarrResult

	for i, res := range results {
		if garbageRe.MatchString(res.Title) {
			continue
		}
		if keep != nil && !keep(c.toStream(res)) {
			continue
		}
		if res.IsUsenet() {
			// Never resolved and never fetched at search time: the NZB is fetched when the
			// release is added, and each fetch counts a grab.
			seenUsenet(usenetRelease(res))
			usenet = append(usenet, res)
			continue
		}
		if res.InfoHash != "" || (!resolve && res.DownloadUrl != "") {
			ready = append(ready, res)
		} else if res.DownloadUrl != "" {
			needsResolution = append(needsResolution, indexed{i, res})
		}
	}

	// Resolve missing hashes concurrently (max 5 workers). Never cap this list: the size sort
	// only sets priority, and truncating it would drop the smaller 1080p releases that a
	// 1080p-preferring quality preset exists to select.
	unresolved := 0
	if len(needsResolution) > 0 {
		sem := make(chan struct{}, 5)
		var mu sync.Mutex
		var wg sync.WaitGroup
		for _, item := range needsResolution {
			wg.Add(1)
			item := item
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				hash := c.resolveHashFromDownloadURL(ctx, item.res.DownloadUrl)
				mu.Lock()
				if hash != "" {
					item.res.InfoHash = hash
					ready = append(ready, item.res)
				} else {
					unresolved++
				}
				mu.Unlock()
			}()
		}
		wg.Wait()
	}

	streams := make([]Stream, 0, len(ready)+len(usenet))
	ready = append(ready, usenet...)
	for _, res := range ready {
		streams = append(streams, c.toStream(res))
	}
	if unresolved > 0 {
		log.Printf("[Prowlarr] %d result(s) dropped: hash could not be resolved", unresolved)
	}
	return streams, unresolved
}

// resolveHashFromDownloadURL fetches what the Prowlarr download link serves and returns
// the uppercase hex infohash, or "" on failure. A public indexer answers with a redirect
// to a magnet; a logged-in one (Torznab, private trackers) with the .torrent itself,
// whose hash is computed in memory.
//
// The budget is 20s because Prowlarr proxies this to the indexer: measured 1.8s/13s/>20s
// on three 1337x URLs. Indexers that return an infoHash inline never reach this path, so
// a short budget silently dropped only the results that need it most.
func (c *Client) resolveHashFromDownloadURL(ctx context.Context, downloadURL string) string {
	src, err := c.FetchTorrent(ctx, downloadURL)
	if err != nil {
		return ""
	}
	return strings.ToUpper(HexHash(src.Hash))
}

// HexHash returns h if it is a v1 info hash in hex, "" otherwise: a magnet can carry
// the base32 form, which nothing downstream reads.
func HexHash(h string) string {
	if !reHexHash.MatchString(h) {
		return ""
	}
	return h
}

// resolveResolution determines the resolution tag from the API value or falls back to regex.
func resolveResolution(resVal int, title string) string {
	switch resVal {
	case 2160:
		return "4k"
	case 1080:
		return "1080p"
	case 720:
		return "720p"
	}

	// Fallback: regex on title
	if res4kRe.MatchString(title) {
		return "4k"
	}
	if res1080Re.MatchString(title) {
		return "1080p"
	}
	if res720Re.MatchString(title) {
		return "720p"
	}
	return ""
}
