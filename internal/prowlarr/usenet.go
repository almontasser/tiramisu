package prowlarr

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// UsenetRelease is a Usenet result as the Usenet store learns it at search time: enough to
// file it later by its id. DownloadURL carries Prowlarr's API key: never log it.
type UsenetRelease struct {
	ID          string
	GUID        string // the indexer's guid; NZBGeek's normalised to the bare guid
	Title       string
	Size        int64
	IndexerID   int
	Indexer     string
	DownloadURL string
}

// UsenetSink learns the Usenet releases searches return, so an add can fetch the NZB of the
// one picked. Nothing is fetched at search time.
type UsenetSink interface {
	SeenUsenet(UsenetRelease)
}

var usenetSink atomic.Pointer[UsenetSink]

// SetUsenetSink installs the sink; nil removes it.
func SetUsenetSink(s UsenetSink) {
	if s == nil {
		usenetSink.Store(nil)
		return
	}
	usenetSink.Store(&s)
}

func seenUsenet(r UsenetRelease) {
	if p := usenetSink.Load(); p != nil {
		(*p).SeenUsenet(r)
	}
}

var reHexGUID = regexp.MustCompile(`^[0-9A-Fa-f]{16,64}$`)

// nzbgeekGUID returns the bare guid the fork filed an NZBGeek release under, and whether the
// result is NZBGeek's. Prowlarr hands NZBGeek's <guid> element on, which is the details link
// "https://nzbgeek.info/geekseek.php?guid=<guid>"; the fork read the bare value of the
// newznab:attr "guid". A bare guid counts as NZBGeek's only from an indexer named so.
func nzbgeekGUID(guid, indexer string) (string, bool) {
	guid = strings.TrimSpace(guid)
	if u, err := url.Parse(guid); err == nil && u.Host != "" {
		host := strings.ToLower(u.Hostname())
		if host != "nzbgeek.info" && !strings.HasSuffix(host, ".nzbgeek.info") {
			return "", false
		}
		if g := u.Query().Get("guid"); g != "" {
			return g, true
		}
		if g := u.Query().Get("id"); g != "" {
			return g, true
		}
		if i := strings.LastIndexByte(strings.TrimRight(u.Path, "/"), '/'); i >= 0 {
			if g := strings.TrimRight(u.Path, "/")[i+1:]; reHexGUID.MatchString(g) {
				return g, true
			}
		}
		return "", false
	}
	if strings.Contains(strings.ToLower(indexer), "nzbgeek") && reHexGUID.MatchString(guid) {
		return guid, true
	}
	return "", false
}

// UsenetID is the release id a Usenet result is filed under: hex like an info hash and never
// one. An NZBGeek release keeps the id the fork filed it under,
// sha1("easynews-set:nzbgeek-" + guid), so a release already filed is recognised; any other
// is sha1("usenet:" + guid). guid is the normalised one UsenetID also returns.
func UsenetID(guid, indexer string) (id, normalized string) {
	if g, ok := nzbgeekGUID(guid, indexer); ok {
		return sha1Hex("easynews-set:nzbgeek-" + g), g
	}
	guid = strings.TrimSpace(guid)
	return sha1Hex("usenet:" + guid), guid
}

func sha1Hex(s string) string {
	sum := sha1.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// queryBudget counts the requests sent to Usenet indexers per UTC day against
// usenet.daily_query_budget. 0 is no limit.
type queryBudget struct {
	mu    sync.Mutex
	limit int
	day   string
	used  int
	now   func() time.Time
}

var budget = &queryBudget{now: time.Now}

// SetDailyQueryBudget sets usenet.daily_query_budget: the requests a day Usenet indexers get,
// across every search of the process. 0 or less is no limit.
func SetDailyQueryBudget(n int) {
	budget.mu.Lock()
	budget.limit = max(n, 0)
	budget.mu.Unlock()
}

// take counts one request, false when the day's budget is spent.
func (b *queryBudget) take() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	day := b.now().UTC().Format("2006-01-02")
	if day != b.day {
		b.day, b.used = day, 0
	}
	if b.limit > 0 && b.used >= b.limit {
		return false
	}
	b.used++
	return true
}

// UsenetQueriesToday reports the requests Usenet indexers got today (UTC) and the budget.
func UsenetQueriesToday() (used, limit int) {
	budget.mu.Lock()
	defer budget.mu.Unlock()
	if budget.day != budget.now().UTC().Format("2006-01-02") {
		return 0, budget.limit
	}
	return budget.used, budget.limit
}

// maxNZBBytes bounds an NZB download: a 100 GB release lists ~140,000 articles, ~15 MB.
const maxNZBBytes = 64 << 20

// nzbTimeout bounds one NZB download, redirects included.
const nzbTimeout = 60 * time.Second

var nzbHTTP = &http.Client{Timeout: nzbTimeout}

// ErrNZBUnavailable marks an NZB download that failed for the moment, not for the release: the
// network, Prowlarr, or an indexer resting or refusing more grabs (429, 5xx). The next release
// would fail the same way.
var ErrNZBUnavailable = errors.New("nzb: indexer or network unavailable")

// FetchNZB downloads the NZB a Usenet result's link names. The link is Prowlarr's: it
// answers with a redirect to the indexer, which is followed, and counts a grab. Called when a
// release is added, never at search time. Errors never carry the link or the redirect's,
// which hold API keys.
func FetchNZB(ctx context.Context, downloadURL string) ([]byte, error) {
	if strings.TrimSpace(downloadURL) == "" {
		return nil, fmt.Errorf("nzb: no download link")
	}
	ctx, cancel := context.WithTimeout(ctx, nzbTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return nil, fmt.Errorf("nzb: bad download link")
	}
	req.Header.Set("Accept", "application/x-nzb, */*")
	resp, err := nzbHTTP.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // url.Error prints the URL
		}
		return nil, fmt.Errorf("nzb: download failed: %s: %w", redactURLs(err.Error()), ErrNZBUnavailable)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return nil, fmt.Errorf("nzb: download answered status %d: %w", resp.StatusCode, ErrNZBUnavailable)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("nzb: download answered status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxNZBBytes+1))
	if err != nil {
		return nil, fmt.Errorf("nzb: download failed: %s: %w", redactURLs(err.Error()), ErrNZBUnavailable)
	}
	if len(data) > maxNZBBytes {
		return nil, fmt.Errorf("nzb: larger than %d bytes", maxNZBBytes)
	}
	return data, nil
}

var reURL = regexp.MustCompile(`(?i)\bhttps?://\S+`)

// redactURLs removes every URL from an error text: links carry API keys.
func redactURLs(s string) string { return reURL.ReplaceAllString(s, "<url>") }
