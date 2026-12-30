package config

import (
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"tiramisu/internal/prowlarr"
)

// NatPMPConfig holds the configuration for NAT-PMP port forwarding.
type NatPMPConfig struct {
	Enabled      bool   `json:"enabled"`
	Gateway      string `json:"gateway"`
	LocalPort    int    `json:"local_port"`
	VPNInterface string `json:"vpn_interface"`
	Lifetime     int    `json:"lifetime"`
	Refresh      int    `json:"refresh"`
}

// DailyJobConfig: task that can run on specific days of the week.
// DaysOfWeek uses JS convention: 0=Sunday … 6=Saturday.
type DailyJobConfig struct {
	Enabled    bool  `json:"enabled"`
	DaysOfWeek []int `json:"days_of_week"` // 0=Sun, 1=Mon, …, 6=Sat
	Hour       int   `json:"hour"`
	Minute     int   `json:"minute"`
	// IntervalHours, above zero, runs the job every that many hours, measured
	// from the end of its last run, instead of on DaysOfWeek at Hour:Minute.
	IntervalHours int `json:"interval_hours,omitempty"`
	// IntervalMinutes, above zero, does the same in minutes (the TV feed's 15); it wins over
	// IntervalHours.
	IntervalMinutes int `json:"interval_minutes,omitempty"`
}

type WatchlistSyncConfig struct {
	Enabled       bool `json:"enabled"`
	IntervalHours int  `json:"interval_hours"` // 1,2,3,4,6,8,12,24
}

// MusicDiscoveryConfig holds the weekly discovery knobs: seed thresholds, the
// ListenBrainz window and the import pacing. Defaults live in LoadConfig.
type MusicDiscoveryConfig struct {
	Mode                   string `json:"mode"` // easy|medium|hard
	MaxSimilarArtists      int    `json:"max_similar_artists"`
	MaxRecordingsPerArtist int    `json:"max_recordings_per_artist"`
	PopBegin               int    `json:"pop_begin"`
	PopEnd                 int    `json:"pop_end"`
	MinListenCount         int    `json:"min_listen_count"`
	SeedsCount             int    `json:"seeds_count"`
	SeedsMinPlays          int    `json:"seeds_min_plays"`
	SeedsWindowsDays       []int  `json:"seeds_windows_days"` // ordered, 0 = all-time
	// SeedsRecencyDays, when set, replaces the windows: ascending age tiers, a play
	// weighing 1 in the first and half as much in each next one, nothing past the last.
	SeedsRecencyDays   []int    `json:"seeds_recency_days"`
	AlbumTypes         []string `json:"album_types"`
	MaxAlbumsPerRun    int      `json:"max_albums_per_run"`
	MaxAlbumsPerArtist int      `json:"max_albums_per_artist"`
	MinSeeders         int      `json:"min_seeders"`
	MaxSizeGB          float64  `json:"max_size_gb"`
	PaceSeconds        int      `json:"pace_seconds"`
	MaxAttempts        int      `json:"max_attempts"`
	// NewReleases follows the library's artists: their albums released in the last
	// WindowDays are imported with no cap, independent of the listening discovery.
	NewReleases MusicNewReleasesConfig `json:"new_releases"`
	// NewArtists imports the recent albums of artists you do not have whose nearest
	// artists you do, debut within DebutYears. Shares max_albums_per_run with the
	// similar-artist pass, and goes first.
	NewArtists MusicNewArtistsConfig `json:"new_artists"`
	// Genres imports niche artists of the genres you listen to now, close to your
	// artists, debut within DebutYears. Shares max_albums_per_run.
	Genres MusicGenresConfig `json:"genres"`
	// Similar tunes the similarity pass, read from Deezer's related artists.
	Similar MusicSimilarConfig `json:"similar"`
}

type MusicSimilarConfig struct {
	MinFans    int `json:"min_fans"`    // 0 = no floor
	MaxFans    int `json:"max_fans"`    // 0 = no limit
	DebutYears int `json:"debut_years"` // 0 = any age
}

type MusicGenresConfig struct {
	Enabled    bool `json:"enabled"`
	Count      int  `json:"count"`
	DebutYears int  `json:"debut_years"`
}

type MusicNewArtistsConfig struct {
	Enabled    bool `json:"enabled"`
	WindowDays int  `json:"window_days"` // at most 90
	DebutYears int  `json:"debut_years"`
}

type MusicNewReleasesConfig struct {
	Enabled    bool `json:"enabled"`
	WindowDays int  `json:"window_days"`
}

// DefaultMusicDiscovery is the music discovery config a fresh install runs with; the
// preview tool starts from it too, so the two cannot drift.
func DefaultMusicDiscovery() MusicDiscoveryConfig {
	return MusicDiscoveryConfig{
		// hard reaches similarity ranks 10-100, past the famous peers every seed shares.
		Mode: "hard", MaxSimilarArtists: 9, MaxRecordingsPerArtist: 3,
		PopBegin: 10, PopEnd: 60, MinListenCount: 50,
		SeedsCount: 20, SeedsMinPlays: 3, SeedsWindowsDays: []int{7, 30, 90, 365, 0}, SeedsRecencyDays: []int{1, 7, 30, 60},
		AlbumTypes:      []string{"Album", "EP"},
		MaxAlbumsPerRun: 20, MaxAlbumsPerArtist: 1,
		MinSeeders: 5, MaxSizeGB: 3, PaceSeconds: 10, MaxAttempts: 3,
		NewReleases: MusicNewReleasesConfig{Enabled: true, WindowDays: 30},
		NewArtists:  MusicNewArtistsConfig{Enabled: true, WindowDays: 30, DebutYears: 3},
		Genres:      MusicGenresConfig{Enabled: true, Count: 8, DebutYears: 15},
		Similar:     MusicSimilarConfig{MinFans: 10000, MaxFans: 100000, DebutYears: 15},
	}
}

type SchedulerConfig struct {
	Enabled    bool           `json:"enabled"`
	MoviesSync DailyJobConfig `json:"movies_sync"`
	TVSync     DailyJobConfig `json:"tv_sync"`
	// AnimeSync runs the TV engine over anime alone. While it is enabled, the
	// TV job leaves anime out; while it is not, the TV job covers both, as
	// upstream does.
	AnimeSync     DailyJobConfig      `json:"anime_sync"`
	MusicSync     DailyJobConfig      `json:"music_sync"`
	WatchlistSync WatchlistSyncConfig `json:"watchlist_sync"`
	// TVFeed reads the indexers' recent TV releases and files the absent, aired episodes of
	// library shows: Sonarr's RSS sync, every 15 minutes by default.
	TVFeed DailyJobConfig `json:"tv_feed"`
	// Health measures every filed release and replaces the dead, thin and slow ones (P13b):
	// daily at 09:00 by default, the hour of the stack's swarm-health cron it replaces.
	Health DailyJobConfig `json:"health"`
}

// OrphanCollectionConfig removes, after each successful movie sync, the torrents nothing
// references (POST /api/library/orphans with dry_run false). Off by default; zero values
// take the endpoint's defaults (7 days, 50 per run).
type OrphanCollectionConfig struct {
	Enabled    bool `json:"enabled"`
	MinAgeDays int  `json:"min_age_days"`
	MaxPerRun  int  `json:"max_per_run"`
}

// EngineConfig holds per-engine paths for subprocess sync.
type EngineConfig struct {
	ScriptPath string
	LogsDir    string
}

// MovieWeights holds the scoring weights and size gates used by the movie engine
// (and by the watchlist, which is movies-only). Defaults are the values that were
// compiled into internal/syncer/engines/movie_go.go before they became configurable.
type MovieWeights struct {
	Res4K                int `json:"res_4k"`
	Res1080p             int `json:"res_1080p"`
	HDR                  int `json:"hdr"`
	DolbyVision          int `json:"dolby_vision"`
	Atmos                int `json:"atmos"`
	Audio51              int `json:"audio_5_1"`
	StereoPenalty        int `json:"stereo_penalty"`
	Remux                int `json:"remux"`
	PreferredLanguage    int `json:"preferred_language"`
	UnknownSize4KPenalty int `json:"unknown_size_4k_penalty"`
	SeederCap            int `json:"seeder_cap"`
	MinSeeders           int `json:"min_seeders"`
	Min4KGB              int `json:"min_4k_gb"`
	Max4KGB              int `json:"max_4k_gb"`
	Min1080pGB           int `json:"min_1080p_gb"`
	Max1080pGB           int `json:"max_1080p_gb"`
	// Res720p is the base score of a 720p release; 0 rejects 720p (the default). A search's
	// overrides.movies.allow_720p makes it 500 for that search.
	Res720p int `json:"res_720p"`
	// UsenetScore is a Usenet release's availability, in place of the seeder bonus; nil is
	// DefaultUsenetScore. Usenet skips min_seeders.
	UsenetScore *int `json:"usenet_score,omitempty"`
}

// DefaultUsenetScore is a Usenet release's availability when the profile names none: the top
// of the seeder scale of the recommended profiles (seeder_cap 200, seeder_tier_100 200), so
// Usenet ties the best-seeded torrent (release-selection.md, gap G10).
const DefaultUsenetScore = 200

// Usenet is the profile's Usenet availability value.
func (w MovieWeights) Usenet() int {
	if w.UsenetScore == nil {
		return DefaultUsenetScore
	}
	return *w.UsenetScore
}

// TVWeights holds the scoring weights and gates used by the TV engine. The seeder
// bonus is tiered rather than proportional, which is why it does not share a struct
// with MovieWeights.
type TVWeights struct {
	Res4K             int `json:"res_4k"`
	Res1080p          int `json:"res_1080p"`
	HDR               int `json:"hdr"`
	DolbyVision       int `json:"dolby_vision"`
	Atmos             int `json:"atmos"`
	Audio51           int `json:"audio_5_1"`
	PreferredLanguage int `json:"preferred_language"`
	Fullpack          int `json:"fullpack"`
	SeederTier100     int `json:"seeder_tier_100"`
	SeederTier50      int `json:"seeder_tier_50"`
	SeederTier20      int `json:"seeder_tier_20"`
	MinSeeders        int `json:"min_seeders"`
	MinSeeders4K      int `json:"min_seeders_4k"`
	// SeasonSkipScore is measured against averages of QualityScore, so it must move
	// with the weights that build that score - a fixed number would drift off the scale.
	SeasonSkipScore int `json:"season_skip_score"`
	// Res720p and UsenetScore: as for movies.
	Res720p     int  `json:"res_720p"`
	UsenetScore *int `json:"usenet_score,omitempty"`
	// Remux is added for a remux, detected as for movies. TRaSH's WEB-1080p Sonarr profile does
	// not allow Bluray-1080p Remux (TRaSH-Guides 1a8f42d, docs/json/sonarr/quality-profiles/
	// web-1080p.json), so the default ranks a remux below every other 1080p release, as the
	// movies apply body does (release-selection.md, remux -1000). A tv profile already in
	// config.json has no remux key, which reads 0 until it is set.
	Remux int `json:"remux"`
}

// Usenet is the profile's Usenet availability value.
func (w TVWeights) Usenet() int {
	if w.UsenetScore == nil {
		return DefaultUsenetScore
	}
	return *w.UsenetScore
}

// QualityScoringConfig carries optional per-profile overrides. A nil profile means
// "use the defaults" - that is what keeps existing installs on their current picks
// without writing anything into their config.json.
type QualityScoringConfig struct {
	Movies *MovieWeights `json:"movies,omitempty"`
	TV     *TVWeights    `json:"tv,omitempty"`
}

// DefaultMovieWeights returns the shipped movie scoring profile.
func DefaultMovieWeights() MovieWeights {
	return MovieWeights{
		Res4K: 1000, Res1080p: 200, HDR: 60, DolbyVision: 100,
		Atmos: 50, Audio51: 25, StereoPenalty: -50, Remux: 30,
		PreferredLanguage: 60, UnknownSize4KPenalty: -5,
		SeederCap: 50, MinSeeders: 15,
		Min4KGB: 10, Max4KGB: 40, Min1080pGB: 4, Max1080pGB: 20,
	}
}

// DefaultTVWeights returns the shipped TV scoring profile.
func DefaultTVWeights() TVWeights {
	return TVWeights{
		Res4K: 1000, Res1080p: 200, HDR: 100, DolbyVision: 150, Atmos: 50, Audio51: 25,
		PreferredLanguage: 40, Fullpack: 500,
		SeederTier100: 100, SeederTier50: 50, SeederTier20: 10, MinSeeders: 5,
		MinSeeders4K: 5, SeasonSkipScore: 1000, Remux: -1000,
	}
}

// MovieWeights resolves the profile to use: the configured one when present, the
// defaults otherwise. A present profile is taken verbatim, so an explicit 0 stays 0.
func (q QualityScoringConfig) MovieWeights() MovieWeights {
	if q.Movies == nil {
		return DefaultMovieWeights()
	}
	return *q.Movies
}

// TVWeights resolves the TV profile the same way.
func (q QualityScoringConfig) TVWeights() TVWeights {
	if q.TV == nil {
		return DefaultTVWeights()
	}
	return *q.TV
}

// LanguageConfig controls preferred/excluded audio-language matching used
// by the Movie and TV sync engines when scoring and filtering torrents.
type LanguageConfig struct {
	// PreferredTerms are case-insensitive, word-boundary-matched release-name terms (e.g. "ita", "multi", "dual").
	PreferredTerms []string `json:"preferred_terms"`
	// PreferredFlags/ExcludedFlags are ISO 3166-1 alpha-2 codes matched against flag emoji in indexer result lines.
	PreferredFlags []string `json:"preferred_flags"`
	ExcludedFlags  []string `json:"excluded_flags"`
}

// HTTPSConfig: TLS on :9080, read at start-up only. Empty files = local CA + certificate in STATE/tls.
type HTTPSConfig struct {
	Enabled        bool     `json:"enabled"`
	CertFile       string   `json:"cert_file"`
	KeyFile        string   `json:"key_file"`
	ExtraHostnames []string `json:"extra_hostnames"`
}

func (h HTTPSConfig) Equal(o HTTPSConfig) bool {
	return h.Enabled == o.Enabled && h.CertFile == o.CertFile && h.KeyFile == o.KeyFile &&
		slices.Equal(h.ExtraHostnames, o.ExtraHostnames)
}

// SignInOnlyChange names the first setting that only a signed-in browser may change, or "".
func SignInOnlyChange(old, next Config) string {
	if !slices.Equal(old.AuthTrustedProxies, next.AuthTrustedProxies) {
		return "auth_trusted_proxies"
	}
	if !old.HTTPS.Equal(next.HTTPS) {
		return "https"
	}
	return ""
}

// Config holds all configurable parameters for the FUSE proxy
type Config struct {
	// --- Internal / Derived Fields ---
	ConfigPath string `json:"-"`
	// LogDir holds the log files the dashboard tails. Docker points TIRAMISU_LOG_DIR at
	// a mounted volume; elsewhere the logs sit next to config.json.
	LogDir   string `json:"-"`
	RootPath string `json:"-"` // V138: Root path for state/config (default: /home/pi)

	// --- Core Tuning (JSON Mapped) ---
	MasterConcurrencyLimit int    `json:"master_concurrency_limit"` // Global limit for concurrent HTTP requests to Tentacle
	ReadAheadBudgetMB      int64  `json:"read_ahead_budget_mb"`     // Global budget for read-ahead in MB
	MetadataCacheSizeMB    int64  `json:"metadata_cache_size_mb"`   // Size of metadata LRU cache in MB (V178)
	FuseBlockSize          int    `json:"fuse_block_size_bytes"`
	StreamingThresholdKB   int64  `json:"streaming_threshold_kb"`
	LogLevel               string `json:"log_level"`

	// --- FUSE Timing ---
	AttrTimeoutSeconds     float64 `json:"attr_timeout_seconds"`
	EntryTimeoutSeconds    float64 `json:"entry_timeout_seconds"`
	NegativeTimeoutSeconds float64 `json:"negative_timeout_seconds"`

	// FuseMaxInflightMB caps the RAM go-fuse checks out for in-flight requests.
	// Each request reserves ~MaxWrite (4MB), so a scan storm is unbounded at 0.
	// Backpressure: past the cap go-fuse stops reading /dev/fuse. 0 = unlimited.
	FuseMaxInflightMB int64 `json:"fuse_max_inflight_mb"`

	// FuseReadAheadKB is the kernel readahead of the mount (bdi read_ahead_kb): the kernel's
	// 128KB default splits every 1MB read in eight FUSE requests. 0 leaves the kernel default.
	FuseReadAheadKB int `json:"fuse_read_ahead_kb"`

	// FuseMaxBackground caps the kernel's async FUSE requests (readahead included); 0 follows
	// master_concurrency_limit as before.
	FuseMaxBackground int `json:"fuse_max_background"`

	// --- HTTP Resilience ---
	MaxRetryAttempts         int `json:"max_retry_attempts"`
	RetryDelayMS             int `json:"retry_delay_ms"`
	RescueGracePeriodSeconds int `json:"rescue_grace_period_seconds"`
	RescueCooldownHours      int `json:"rescue_cooldown_hours"`

	// --- Preload Engine ---
	PreloadWorkersCount   int `json:"preload_workers_count"`
	PreloadInitialDelayMS int `json:"preload_initial_delay_ms"`
	WarmStartIdleSeconds  int `json:"warm_start_idle_seconds"`
	MaxConcurrentPrefetch int `json:"max_concurrent_prefetch"`

	// --- Cache Management ---
	CacheCleanupIntervalMin int `json:"cache_cleanup_interval_min"`
	MaxCacheEntries         int `json:"max_cache_entries"`

	// --- Connectivity ---
	// GoStormBaseURL is only the prefix of the stub URLs (design V8): nothing listens there.
	GoStormBaseURL   string `json:"gostorm_url"`
	ProxyListenPort  int    `json:"proxy_listen_port"`
	MetricsPort      int    `json:"metrics_port"`
	BlockListEnabled bool   `json:"blocklist_enabled"`
	BlockListURL     string `json:"blocklist_url"`
	// PeerGeoIPEnabled shows each peer's country in the swarm view (DB-IP Lite, downloaded monthly).
	PeerGeoIPEnabled bool `json:"peer_geoip_enabled"`
	// StallNotice plays a notice in place of a film whose swarm cannot carry it. Off by default:
	// once shown it stays until the stop, even if the swarm recovers. No Control Panel field.
	StallNotice bool `json:"stall_notice"`
	// BonjourEnabled announces the player API on the LAN as _tiramisu._tcp. Read at startup.
	BonjourEnabled bool `json:"bonjour_enabled"`
	// BlockListFilter keeps only the ranges whose description matches this regexp.
	// Empty keeps the whole list. See blockedIP.go for why published lists need it.
	BlockListFilter string `json:"blocklist_filter"`

	// --- FUSE Paths ---
	// Fallback when CLI args are omitted. CLI args always take precedence.
	PhysicalSourcePath string `json:"physical_source_path"` // Real MKV dir (e.g. /mnt/torrserver)
	FuseMountPath      string `json:"fuse_mount_path"`      // FUSE virtual mount (e.g. /mnt/torrserver-go)
	// FuseReadTimeoutSeconds bounds a single FUSE read. A swarm with no seeders
	// never answers, and the blocked read is inherited by whatever asked for it:
	// a media scanner's probe hangs, the scanner retries, and the stuck probes
	// accumulate until one dead torrent has stalled the entire scan. Past this
	// the read returns EIO, so the caller fails that one file and continues.
	// Generous by default - a cold swarm can legitimately take a minute to
	// produce its first bytes. 0 disables the bound and restores blocking.
	FuseReadTimeoutSeconds int `json:"fuse_read_timeout_seconds"`

	// --- Legacy Compatibility Fields (populated from above) ---
	DefaultFileSize         int64         `json:"-"`
	ReadAheadBudget         int64         `json:"-"`
	MetadataCacheSize       int64         `json:"-"` // V178
	ReadAheadBase           int64         `json:"-"`
	ReadAheadInitial        int64         `json:"-"`
	StreamingThreshold      int64         `json:"-"`
	SequentialTolerance     int64         `json:"-"`
	MaxConcurrentHTTP       int           `json:"-"`
	RateLimitRequestsPerSec int           `json:"-"`
	PreloadWorkers          int           `json:"-"`
	MaxConnsPerHost         int           `json:"-"`
	ConcurrencyLimit        int           `json:"-"`
	KeepaliveInterval       time.Duration `json:"-"`
	KeepaliveIdleStart      time.Duration `json:"-"`
	KeepaliveMaxIdle        time.Duration `json:"-"`
	CacheTTL                time.Duration `json:"-"`
	UID                     uint32        `json:"-"`
	GID                     uint32        `json:"-"`

	// --- Disk Warmup ---
	DiskWarmupQuotaGB int64 `json:"disk_warmup_quota_gb"` // Total SSD quota for warmup cache (default: 32)
	// Deprecated: warmupFileSize is now hardcoded at 64MB. Field kept for
	// backward-compatible JSON unmarshal of existing config.json files.
	WarmupHeadSizeMB int64 `json:"warmup_head_size_mb"`

	// --- NAT-PMP (V228) ---
	NatPMP NatPMPConfig `json:"natpmp"`

	// --- External Services (V1.4.6) ---
	Plex struct {
		URL string `json:"url"`
		// PublicURL is the media server's address as a browser reaches it, for the panel's
		// links only (MediaServerLink). Empty: URL.
		PublicURL      string `json:"public_url"`
		Token          string `json:"token"`
		LibraryID      int    `json:"library_id"`
		TVLibraryID    int    `json:"tv_library_id"`
		MusicLibraryID int    `json:"music_library_id"`
	} `json:"plex"`
	TMDBAPIKey string `json:"tmdb_api_key"`
	// MDBListAPIKey is not used by the engine: paired player apps receive it for ratings.
	MDBListAPIKey string `json:"mdblist_api_key"`
	TorrentioURL  string `json:"torrentio_url"` // Torrentio base URL; empty turns Torrentio off

	// --- Prowlarr Indexer ---
	Prowlarr prowlarr.ConfigProwlarr `json:"prowlarr"`

	// --- Usenet ---
	Usenet UsenetConfig `json:"usenet"`

	// --- Health job (P13b) ---
	Health HealthConfig `json:"health"`
	// ChangeBudget caps, per local day, what the health job, the sync reaper, the syncs'
	// in-run upgrades and a Library search's replace mode change together (P13b section 6).
	ChangeBudget ChangeBudgetConfig `json:"change_budget"`
	// TV and Movies cap each sync run's in-run upgrades, and each health run's replacements of
	// releases slow in their speed probes alone (episodes for tv, films for movies).
	TV     SyncUpgradeConfig `json:"tv"`
	Movies SyncUpgradeConfig `json:"movies"`

	// --- Built-in Sync Scheduler ---
	Scheduler SchedulerConfig `json:"scheduler"`

	// --- Orphan torrent collection, after each movie sync ---
	OrphanCollection OrphanCollectionConfig `json:"orphan_collection"`

	// --- Music Discovery (weekly sync) ---
	MusicDiscovery MusicDiscoveryConfig `json:"music_discovery"`

	// --- Media Server ---
	MediaServerType string `json:"media_server_type"` // "plex" | "jellyfin"

	// --- TV Sync ---
	// How many of the most recent seasons the TV sync considers per show.
	// Default 0, meaning every season. Upstream hard-codes a window of 2,
	// which silently truncates back catalogues: a show is in the library but
	// only its two newest seasons are. The window does buy real sync time —
	// every extra season is a full per-episode Torrentio sweep (Coronation
	// Street: 321 episodes over 2 seasons took 5m20s) — so set a positive
	// value to cap it where sync duration matters more than completeness.
	TVMaxSeasons int `json:"tv_max_seasons"`

	// --- Anime ---
	// Anime series are filed into their own tree, anime/, beside movies/ and
	// tv/, so a media server can carry them as a separate library with its own
	// metadata providers. Upstream has no such split: every series lands in tv/.
	//
	// Detection deliberately takes genre AND original language together. TMDB
	// genre 16 on its own is "Animation", which is equally true of The Simpsons
	// and Bluey; requiring the original language is what separates anime from
	// Western animation. A show matching neither test stays in tv/.
	AnimeEnabled   bool     `json:"anime_enabled"`
	AnimeGenreIDs  []int    `json:"anime_genre_ids"`
	AnimeLanguages []string `json:"anime_languages"`

	// --- File ownership ---
	// Who the stubs and directories written into the source tree belong to.
	// The process runs as root because mounting FUSE requires it, but files
	// left owned by root cannot be managed by the media server or by the owner
	// of the data directory — pruning an emptied show then needs a privileged
	// container. 0 for either means "inherit from physical_source_path", which
	// is right whenever that path is a bind mount from the host.
	FileUID int `json:"file_uid"`
	FileGID int `json:"file_gid"`

	// --- Quality Scoring ---
	QualityScoringConfig QualityScoringConfig `json:"quality_scoring"`

	// MovieFilenameCheck: "enforce" (default), "report", or "off" (also unknown values).
	MovieFilenameCheck string `json:"movie_filename_check,omitempty"`

	// MovieReleaseTitleCheck: "enforce" (default), "report", or "off" (also empty/unknown).
	MovieReleaseTitleCheck string `json:"movie_release_title_check"`

	// MovieRequireHomeRelease defers movie sync until a digital/physical release date has passed. On by default.
	MovieRequireHomeRelease bool `json:"movie_require_home_release"`

	// --- Language Matching ---
	Language LanguageConfig `json:"language"`

	// --- Engine Scripts (populated in LoadConfig, not from JSON) ---
	EngineScripts map[string]EngineConfig `json:"-"`

	// --- Telemetry (V1.4.7) ---
	TelemetryID     string `json:"telemetry_id"`
	EnableTelemetry bool   `json:"telemetry"`
	TelemetryURL    string `json:"telemetry_url"`

	// --- State DB (V1.7.1) ---
	EnableStateDB bool `json:"enable_state_db"` // default: true
	// AuthTrustedProxies: reverse proxies whose X-Forwarded-For the :9080 login rate limit trusts.
	AuthTrustedProxies []string `json:"auth_trusted_proxies,omitempty"`
	// HTTPS: TLS on :9080 (spec 2026-11-18-https-design.md).
	HTTPS       HTTPSConfig `json:"https"`
	StateDBPath string      `json:"state_db_path"` // default: <STATE>/tiramisu.db
}

// DefaultBlockListURL is the list the filter below is written for. It is a real default,
// not just an example in config.json.example: a configuration without the key showed an
// empty field in the Control Panel, and an empty field is skipped on save, so enabling the
// blocklist downloaded nothing and there was no way to fix it from the panel.
const DefaultBlockListURL = "https://list.iblocklist.com/?list=ydxerpxkpcfqjaybcssw&fileformat=p2p&archiveformat=gz"

// DefaultBlockListFilter keeps only the anti-P2P section of a published blocklist. It is a
// real default, not a hint: without it Level 1 loads whole - 17% of IPv4, nearly all of it
// 1990s whois records - and rejects ordinary peers on netblocks that changed hands years
// ago. Set the key to an empty string in config.json to load a list unfiltered.
const DefaultBlockListFilter = `(?i)\bap2p\b|anti-?p2p`

// LoadConfig loads configuration from environment variables with defaults
func LoadConfig() Config {
	path := LegacyConfigPath()
	doc := []byte("{}")
	if data, err := os.ReadFile(path); err == nil {
		if d, skipped, err := ParseDocumentLenient(data); err != nil {
			log.Printf("[Config] WARNING: Failed to parse %s: %v", path, err)
		} else {
			if skipped != nil {
				log.Printf("[Config] WARNING: Failed to parse %s: %v", path, skipped)
			}
			log.Printf("[Config] Loaded settings from %s", path)
			doc = d
		}
	}
	cfg, _ := Resolve(doc, Env{LegacyPath: path, WithEnv: true})
	return cfg
}

// LegacyConfigPath is where config.json lives: MKV_PROXY_CONFIG_PATH, else next to the binary.
func LegacyConfigPath() string {
	if p := os.Getenv("MKV_PROXY_CONFIG_PATH"); p != "" {
		return p
	}
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), "config.json")
	}
	return "config.json" // fallback: CWD
}

// defaults is the configuration with nothing saved (V138 Gold Standard).
func defaults() Config {
	return Config{
		MasterConcurrencyLimit: 25,
		ReadAheadBudgetMB:      256,
		MetadataCacheSizeMB:    50, // Default 50MB for metadata
		FuseBlockSize:          1048576,
		StreamingThresholdKB:   128,
		LogLevel:               "INFO",
		BlockListURL:           DefaultBlockListURL,
		BlockListFilter:        DefaultBlockListFilter,

		AttrTimeoutSeconds:     5.0, // attributes are content-addressed; out-of-band changes notify the kernel
		EntryTimeoutSeconds:    5.0,
		NegativeTimeoutSeconds: 1.0,
		FuseMaxInflightMB:      0, // off: config.json-only knob, matches go-fuse's own default
		FuseReadAheadKB:        1024,

		MaxRetryAttempts: 6,
		RetryDelayMS:     500,

		PreloadWorkersCount:   4,
		PreloadInitialDelayMS: 1000,
		WarmStartIdleSeconds:  6,
		// Well past a legitimate cold start (measured at 30-80s on this library),
		// so only a swarm that cannot serve at all trips it.
		FuseReadTimeoutSeconds: 120,
		MaxConcurrentPrefetch:  3,

		CacheCleanupIntervalMin: 5,
		MaxCacheEntries:         10000,
		DiskWarmupQuotaGB:       15,
		WarmupHeadSizeMB:        64,

		Language: LanguageConfig{
			PreferredTerms: []string{"ita", "multi", "dual"},
			PreferredFlags: []string{"IT"},
			ExcludedFlags: []string{
				"ES", "FR", "DE", "RU", "CN", "JP", "KR", "TH", "PT", "BR",
				"UA", "PL", "NL", "TR", "SA", "IN", "CZ", "HU", "RO",
			},
		},

		Scheduler: SchedulerConfig{
			Enabled:       false, // off by default — won't break installs using cron
			MoviesSync:    DailyJobConfig{Enabled: true, DaysOfWeek: []int{1, 4}, Hour: 3, Minute: 0},
			TVSync:        DailyJobConfig{Enabled: true, DaysOfWeek: []int{3, 5}, Hour: 4, Minute: 0},
			AnimeSync:     DailyJobConfig{Enabled: false, DaysOfWeek: []int{3, 5}, Hour: 5, Minute: 0},
			MusicSync:     DailyJobConfig{Enabled: true, DaysOfWeek: []int{0}, Hour: 15, Minute: 0},
			WatchlistSync: WatchlistSyncConfig{Enabled: true, IntervalHours: 1},
			TVFeed:        DailyJobConfig{Enabled: true, IntervalMinutes: 15},
			Health:        DailyJobConfig{Enabled: true, DaysOfWeek: []int{0, 1, 2, 3, 4, 5, 6}, Hour: 9, Minute: 0},
		},

		Usenet: UsenetConfig{Movies: true, TV: true, Anime: true},

		Health: HealthConfig{DryRun: true, LowReadsPerRun: 60, ReplaceMinutes: 180, UpgradeSeasonsPerRun: 200, ProbesPerRun: 200, FilingProbes: true},
		// Owner decision 9 and release-selection.md, "Caps": guards against a bug or bad data
		// swapping the library, not a pace.
		ChangeBudget: ChangeBudgetConfig{Episodes: 2000, Films: 200, UpgradeEpisodes: 2000, UpgradeFilms: 200},
		TV:           SyncUpgradeConfig{MaxUpgradesPerRun: 500},
		Movies:       SyncUpgradeConfig{MaxUpgradesPerRun: 50},

		MusicDiscovery: DefaultMusicDiscovery(),

		TorrentioURL:       "https://torrentio.strem.fun",
		TVMaxSeasons:       0,
		AnimeEnabled:       true,
		AnimeGenreIDs:      []int{16},      // TMDB "Animation"
		AnimeLanguages:     []string{"ja"}, // original_language
		GoStormBaseURL:     "http://127.0.0.1:8090",
		ProxyListenPort:    8080,
		MetricsPort:        9080,
		BlockListEnabled:   false,
		StallNotice:        false,
		BonjourEnabled:     true,
		MovieFilenameCheck: "enforce",

		MovieReleaseTitleCheck:  "enforce",
		MovieRequireHomeRelease: true,

		EnableTelemetry: true,
		TelemetryURL:    "https://telemetry.gostream.workers.dev",

		EnableStateDB: true,

		// Legacy Fixed Defaults
		DefaultFileSize:         30 * 1024 * 1024 * 1024,
		ReadAheadBase:           16 * 1024 * 1024,
		ReadAheadInitial:        16 * 1024 * 1024,
		SequentialTolerance:     512 * 1024,
		RateLimitRequestsPerSec: 500,
		KeepaliveInterval:       15 * time.Second,
		KeepaliveIdleStart:      8 * time.Second,
		KeepaliveMaxIdle:        600 * time.Second,
		CacheTTL:                10 * time.Second,
		UID:                     1000,
		GID:                     1000,
	}
}

// stripJSONComments removes // comments from JSON data and preserves valid syntax.
// It is careful not to strip // when part of a URL (e.g., http://).
func stripJSONComments(data []byte) []byte {
	lines := strings.Split(string(data), "\n")
	var result []string
	for _, line := range lines {
		// Find // but only if not preceded by : (simple check for http://)
		idx := strings.Index(line, "//")
		if idx != -1 {
			if idx > 0 && line[idx-1] == ':' {
				// It's likely a URL, look for another // later in the line
				secondIdx := strings.Index(line[idx+2:], "//")
				if secondIdx != -1 {
					line = line[:idx+2+secondIdx]
				}
			} else {
				line = line[:idx]
			}
		}
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return []byte(strings.Join(result, " "))
}

func (c *Config) applyEnvOverrides() {
	if v := os.Getenv("MKV_PROXY_CONCURRENCY"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.MasterConcurrencyLimit = n
		}
	}
	if v := os.Getenv("MKV_PROXY_READ_AHEAD_BUDGET"); v != "" {
		if size, err := parseBytes(v); err == nil {
			c.ReadAheadBudgetMB = size / (1024 * 1024)
		}
	}
	if v := os.Getenv("MKV_PROXY_GOSTORM_URL"); v != "" {
		c.GoStormBaseURL = v
	}
	if v := firstEnv("TIRAMISU_LOG_DIR", "GOSTREAM_LOG_DIR"); v != "" {
		c.LogDir = v
	}
	if v := firstEnv("TIRAMISU_PLEX_URL", "GOSTREAM_PLEX_URL", "PLEX_URL"); v != "" {
		c.Plex.URL = v
	}
	if v := firstEnv("TIRAMISU_PLEX_TOKEN", "GOSTREAM_PLEX_TOKEN", "PLEX_TOKEN"); v != "" {
		c.Plex.Token = v
	}
	if v := os.Getenv("MKV_PROXY_LOG_LEVEL"); v != "" {
		c.LogLevel = v
	}
	if v := os.Getenv("MKV_PROXY_UID"); v != "" {
		if n, err := strconv.ParseUint(v, 10, 32); err == nil {
			c.UID = uint32(n)
		}
	}
	if v := os.Getenv("MKV_PROXY_GID"); v != "" {
		if n, err := strconv.ParseUint(v, 10, 32); err == nil {
			c.GID = uint32(n)
		}
	}
}

func firstEnv(keys ...string) string {
	for _, key := range keys {
		if value := os.Getenv(key); value != "" {
			return value
		}
	}
	return ""
}

func (c *Config) finalize() {
	// At 0 the pump semaphore is unbuffered and its non-blocking send never succeeds.
	if c.MasterConcurrencyLimit < 1 {
		c.MasterConcurrencyLimit = 1
	}

	// Sync legacy fields with unified master limit
	c.ConcurrencyLimit = c.MasterConcurrencyLimit
	c.MaxConcurrentHTTP = c.MasterConcurrencyLimit
	c.MaxConnsPerHost = c.MasterConcurrencyLimit

	// Map JSON fields to internal logic fields
	// Calculate ReadAheadBudget in bytes
	c.ReadAheadBudget = c.ReadAheadBudgetMB * 1024 * 1024
	if c.ReadAheadBudget < 10*1024*1024 {
		c.ReadAheadBudget = 10 * 1024 * 1024 // Min 10MB
	}
	// Budget must cover at least one adaptive chunk (ReadAheadBase, up to 16MB): a smaller
	// budget makes every pump Put() exceed it permanently (the just-added chunk is exempt from
	// eviction), turning the soft-limit throttle in nativePumpChunk into a permanent near-freeze.
	if c.ReadAheadBudget < c.ReadAheadBase {
		c.ReadAheadBudget = c.ReadAheadBase
	}

	// A cap below a handful of requests (~4MB each) serialises FUSE instead of
	// bounding it: go-fuse stops reading /dev/fuse until one completes.
	if c.FuseMaxInflightMB < 0 {
		c.FuseMaxInflightMB = 0
	} else if c.FuseMaxInflightMB > 0 && c.FuseMaxInflightMB < 16 {
		c.FuseMaxInflightMB = 16
	}

	// Calculate MetadataCacheSize in bytes
	c.MetadataCacheSize = c.MetadataCacheSizeMB * 1024 * 1024
	if c.MetadataCacheSize < 1*1024*1024 {
		c.MetadataCacheSize = 1 * 1024 * 1024 // Min 1MB
	}

	c.StreamingThreshold = c.StreamingThresholdKB * 1024
	c.PreloadWorkers = c.PreloadWorkersCount
	if c.MaxConcurrentPrefetch <= 0 {
		c.MaxConcurrentPrefetch = 3 // Safety fallback
	}
}

// parseBytes parses byte size strings like "80MB", "128KB", "1GB"
func parseBytes(s string) (int64, error) {
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n, nil
	}
	multipliers := map[string]int64{
		"KB": 1024, "MB": 1024 * 1024, "GB": 1024 * 1024 * 1024,
		"K": 1024, "M": 1024 * 1024, "G": 1024 * 1024 * 1024,
	}
	for suffix, mult := range multipliers {
		if len(s) > len(suffix) && s[len(s)-len(suffix):] == suffix {
			numPart := s[:len(s)-len(suffix)]
			if n, err := strconv.ParseInt(numPart, 10, 64); err == nil {
				return n * mult, nil
			}
		}
	}
	return 0, strconv.ErrSyntax
}

// LogConfig logs the active configuration
func (c *Config) LogConfig(logger *log.Logger) {
	logger.Printf("=== Configuration ===")
	logger.Printf("Source: %s", c.ConfigPath)
	logger.Printf("MasterConcurrencyLimit: %d", c.MasterConcurrencyLimit)
	logger.Printf("ReadAheadBudget: %d MB", c.ReadAheadBudgetMB)
	logger.Printf("FUSE Block Size: %d", c.FuseBlockSize)
	logger.Printf("StreamingThreshold: %d KB", c.StreamingThresholdKB)
	logger.Printf("LogLevel: %s", c.LogLevel)
	logger.Printf("GoStormBaseURL: %s", c.GoStormBaseURL)
	logger.Printf("FUSE Timeouts (Attr/Entry/Neg): %.1f/%.1f/%.1f", c.AttrTimeoutSeconds, c.EntryTimeoutSeconds, c.NegativeTimeoutSeconds)
	if c.FuseMaxInflightMB > 0 {
		logger.Printf("FUSE MaxInflightRequestBytes: %d MB", c.FuseMaxInflightMB)
	} else {
		logger.Printf("FUSE MaxInflightRequestBytes: unlimited")
	}
	logger.Printf("HTTP Retries: %d, Delay: %dms", c.MaxRetryAttempts, c.RetryDelayMS)
	logger.Printf("Preload Engine: Workers=%d, Delay=%dms", c.PreloadWorkersCount, c.PreloadInitialDelayMS)

	logger.Printf("Cache Management: Cleanup=%dm, MaxEntries=%d", c.CacheCleanupIntervalMin, c.MaxCacheEntries)
	logger.Printf("Network: ProxyPort=%d, MetricsPort=%d", c.ProxyListenPort, c.MetricsPort)
	logger.Printf("=====================")
}

// UsenetConfig bounds what Usenet costs. The NNTP providers stay in the environment
// (USENET_SERVER_n, USENET_USER_n, USENET_PASS_n, USENET_CONNECTIONS_n).
type UsenetConfig struct {
	// DailyQueryBudget is how many search requests the Usenet indexers get a day (UTC),
	// across every search; a request past it is skipped and its search is not strict.
	// 0 is no limit.
	DailyQueryBudget int `json:"daily_query_budget"`
	// Movies, TV and Anime let each sync ask the Usenet indexers, under prowlarr.usenet: the
	// movie sync for a film without a file or with a dead one, the TV and anime syncs for the
	// seasons with absent or unhealthy episodes (and a daily show's episodes aired since its
	// last search). Default true. Read at the start of every run.
	Movies bool `json:"movies"`
	TV     bool `json:"tv"`
	Anime  bool `json:"anime"`
}

// HealthConfig is the daily health job's (P13b): what it may change, and how much.
type HealthConfig struct {
	// DryRun writes the measurements and verdicts, logs every planned replacement, drop and
	// upgrade, and changes nothing else. Default true: turn it off after reading one run.
	DryRun bool `json:"dry_run"`
	// LowReadsPerRun is how many releases with at most 2 seeders in the latest scrape only get
	// an 8 MiB read from the middle a run, a third of them films (refile-dead.py --check-low,
	// default 60). A failed read counts as a failure.
	LowReadsPerRun int `json:"low_reads_per_run"`
	// BadHashesFile lists releases, one info hash a line, that the job never replaces, files
	// or upgrades (the stack's bridge-state/bad-hashes.txt). Empty: none.
	BadHashesFile string `json:"bad_hashes_file"`
	// ReplaceMinutes ends a run's episode replacements after so long, worst releases first; the
	// rest waits for the next run. Meanwhile the TV feed and Library searches wait. Default 180,
	// this fork's own choice: the longest run before it took 2 h 24 min (2026-12-08). 0: no limit.
	ReplaceMinutes int `json:"replace_minutes"`
	// UpgradeSeasonsPerRun is how many seasons the upgrade pass searches a run, the lowest
	// average stored score first (release-selection.md, "Caps": 200). 0 searches none.
	UpgradeSeasonsPerRun int `json:"upgrade_seasons_per_run"`
	// ProbesPerRun is how many filed torrents a run plays for two minutes at their bitrate,
	// judged as a playback is (owner, 2026-12-11: 200), one at a time: 200 take about seven
	// hours. A torrent probed slow is probed again first in the next run; slow in two in a
	// row, it is replaced like a release slow in playback, within the day's change
	// budget, and for films within movies.max_upgrades_per_run a run. Then come torrents filed though
	// their filing probe was slow, those slow once in playback, and the ones never probed:
	// season packs first, then the fewest seeders. Each torrent is probed once, whatever
	// number of episodes it serves. 0 none.
	ProbesPerRun int `json:"probes_per_run"`
	// FilingProbes speed-probes a torrent before the syncs, searches and the health job file
	// it, one at a time (two minutes or more each): a slow one is passed over for the next
	// candidate, and filed only when every candidate is slow and the title has no live release.
	// A hand add (add_release) is filed either way, with a warning when slow. Default true;
	// false files every torrent unprobed, as before.
	FilingProbes bool `json:"filing_probes"`
}

// ChangeBudgetConfig is the daily change_budget's caps. 0 allows no change of that kind.
type ChangeBudgetConfig struct {
	Episodes        int `json:"episodes"`         // episodes replaced or dropped
	Films           int `json:"films"`            // films replaced or dropped
	UpgradeEpisodes int `json:"upgrade_episodes"` // episodes upgraded
	UpgradeFilms    int `json:"upgrade_films"`    // films upgraded
}

// SyncUpgradeConfig caps the upgrades of one sync run (each TV and each anime run for tv).
// 0 allows none.
type SyncUpgradeConfig struct {
	MaxUpgradesPerRun int `json:"max_upgrades_per_run"`
}

// MediaServerLink is the media server's address for links a person opens: plex.public_url, or
// plex.url, which may be one only this process reaches (a Docker name), when it is empty.
func (c Config) MediaServerLink() string {
	if u := strings.TrimSpace(c.Plex.PublicURL); u != "" {
		return u
	}
	return c.Plex.URL
}
