package prowlarr

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// DefaultIndexerTags is the tag an indexer must carry in Prowlarr to be searched when the
// configuration names none.
var DefaultIndexerTags = []string{"tiramisu"}

// ConfigProwlarr holds Prowlarr indexer connection settings.
// Mirrors the "prowlarr" section in config.json.
type ConfigProwlarr struct {
	Enabled bool   `json:"enabled"`
	APIKey  string `json:"api_key"`
	URL     string `json:"url"`
	// IndexerTags are the Prowlarr tags an enabled indexer must carry (one of them) to be
	// searched. Absent: DefaultIndexerTags. An empty list searches nothing: the filter fails
	// closed, it never falls back to every indexer.
	IndexerTags []string `json:"indexer_tags"`
	// Usenet lets searches reach the tagged Usenet indexers. Off, they get no request.
	Usenet bool `json:"usenet"`
}

// Tags returns the indexer tags in force.
func (c ConfigProwlarr) Tags() []string {
	if c.IndexerTags == nil {
		return DefaultIndexerTags
	}
	return c.IndexerTags
}

// Key identifies a configuration for client caches: ConfigProwlarr holds a slice, so it
// cannot be a map key itself.
func (c ConfigProwlarr) Key() string {
	return strings.Join([]string{strconv.FormatBool(c.Enabled), c.URL, c.APIKey, strings.Join(c.Tags(), ","), strconv.FormatBool(c.Usenet)}, "\x00")
}

// ProwlarrResult mirrors a single item from the Prowlarr /api/v1/search response.
type ProwlarrResult struct {
	Guid        string    `json:"guid"`
	Title       string    `json:"title"`
	Size        int64     `json:"size"`
	Seeders     int       `json:"seeders"` // null for Usenet
	Leechers    int       `json:"leechers"`
	InfoHash    string    `json:"infoHash"`
	MagnetUrl   string    `json:"magnetUrl"`
	DownloadUrl string    `json:"downloadUrl"`
	Protocol    string    `json:"protocol"` // "torrent" or "usenet"
	IndexerID   int       `json:"indexerId"`
	Indexer     string    `json:"indexer"`
	Grabs       flexInt   `json:"grabs"`
	TvdbID      flexInt   `json:"tvdbId"`
	ImdbID      flexInt   `json:"imdbId"` // Prowlarr sends the number without "tt"
	TmdbID      flexInt   `json:"tmdbId"`
	PublishDate time.Time `json:"publishDate"`
	// FoundByID is set by the search: a structured id request ({ImdbId}, {TvdbId}) returned
	// it. It does not tie the release to the title: the ids it carries, or its name, do.
	FoundByID bool `json:"-"`
	Quality   struct {
		Quality struct {
			Resolution int `json:"resolution"`
		} `json:"quality"`
	} `json:"quality"`
}

// IsUsenet reports whether the result is an NZB rather than a torrent.
func (r ProwlarrResult) IsUsenet() bool { return strings.EqualFold(r.Protocol, "usenet") }

// flexInt decodes a number that may come as a number, a string or null: a field the search
// does not need must never fail the whole answer.
type flexInt int

func (f *flexInt) UnmarshalJSON(b []byte) error {
	b = bytes.Trim(bytes.TrimSpace(b), `"`)
	if len(b) == 0 || string(b) == "null" {
		*f = 0
		return nil
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(string(b), "tt"), 10, 64)
	if err != nil {
		*f = 0
		return nil
	}
	*f = flexInt(n)
	return nil
}

func (f flexInt) MarshalJSON() ([]byte, error) { return json.Marshal(int(f)) }

// Stream represents a Stremio/Torrentio stream entry returned by FetchTorrents.
type Stream struct {
	Name     string  `json:"name"`
	Title    string  `json:"title"`
	InfoHash string  `json:"infoHash"` // a Usenet release's id (UsenetID), which is never a torrent's
	SizeGB   float64 `json:"-"`        // Raw size from Prowlarr API (not title parsing)
	// DownloadURL is the indexer's link to the release, kept so the one release a sync
	// picks can have its .torrent fetched (trackers, metadata). Empty for Torrentio, and for
	// Usenet: fetching an NZB counts a grab, so its link stays out of every path that
	// fetches a .torrent (nzbURL).
	DownloadURL   string        `json:"-"`
	BehaviorHints BehaviorHints `json:"behaviorHints"`

	Protocol    string    `json:"protocol,omitempty"` // "torrent" or "usenet"; empty for Torrentio
	IndexerID   int       `json:"indexer_id,omitempty"`
	Grabs       int       `json:"grabs,omitempty"`
	PublishDate time.Time `json:"publish_date,omitzero"`
	SizeBytes   int64     `json:"size_bytes,omitempty"`
	TvdbID      int       `json:"tvdb_id,omitempty"` // the show the indexer says the release is of
	// ImdbID (the number, without "tt") and TmdbID are the title the indexer says the release
	// is of; 0 when it says nothing. An id the release carries decides whose it is.
	ImdbID int `json:"imdb_id,omitempty"`
	TmdbID int `json:"tmdb_id,omitempty"`
	// ByID: an id search returned it (Query IMDb/TVDB). It says nothing of whose the release is:
	// an indexer that ignores the id answers with its newest uploads. The ids above decide.
	ByID bool `json:"by_id,omitempty"`

	nzbURL string // a Usenet release's download link through Prowlarr; never logged
}

// IsUsenet reports whether the stream is a Usenet release.
func (s Stream) IsUsenet() bool { return s.Protocol == "usenet" }

// NZBURL is a Usenet release's download link through Prowlarr. It carries the API key:
// never log it.
func (s Stream) NZBURL() string { return s.nzbURL }

// BehaviorHints is part of the Stremio stream format.
type BehaviorHints struct {
	BingeGroup string `json:"bingeGroup"`
}
