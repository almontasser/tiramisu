package engines

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"tiramisu/internal/config"
	"tiramisu/internal/library"
	"tiramisu/internal/metadb"
	"tiramisu/internal/prowlarr"
)

// TVSyncer runs the TV sync in pure Go (Fase 3).
type TVSyncer struct {
	engine *TVGoEngine
}

// TVSyncerConfig holds config for the Go TV engine.
type TVSyncerConfig struct {
	GoStormURL      string
	Torrents        Backend // the engine (stub URLs still use GoStormURL)
	TMDBAPIKey      string
	TorrentioURL    string
	PlexURL         string
	PlexToken       string
	MediaServerType string
	PlexTVLib       int
	TVDir           string
	StateDir        string
	LogsDir         string
	ProwlarrCfg     prowlarr.ConfigProwlarr
	Language        config.LanguageConfig
	QualityScoring  config.QualityScoringConfig
	DB              *metadb.DB // V1.7.1: Optional SQLite backend
	AudioRegistry   library.AudioRegistry
	Release         ReleaseFunc
	// InvalidatePath, when set, is called after removing a stub file/dir so the FUSE
	// layer drops its cached state for it (see main.invalidateSyncRemovedPath).
	InvalidatePath func(string)
}

// NewTVSyncer creates a new Go-based TV syncer.
func NewTVSyncer(cfg TVSyncerConfig) *TVSyncer {
	exe, _ := os.Executable()
	binDir := filepath.Dir(exe)

	tvDir := cfg.TVDir
	if tvDir == "" {
		tvDir = "/mnt/torrserver/tv"
	}
	stateDir := cfg.StateDir
	if stateDir == "" {
		stateDir = filepath.Join(binDir, "STATE")
	}
	logsDir := cfg.LogsDir
	if logsDir == "" {
		logsDir = filepath.Join(binDir, "logs")
	}

	engineCfg := TVEngineConfig{
		GoStormURL:      cfg.GoStormURL,
		Torrents:        cfg.Torrents,
		TMDBAPIKey:      cfg.TMDBAPIKey,
		TorrentioURL:    cfg.TorrentioURL,
		PlexURL:         cfg.PlexURL,
		PlexToken:       cfg.PlexToken,
		MediaServerType: cfg.MediaServerType,
		PlexTVLib:       cfg.PlexTVLib,
		TVDir:           tvDir,
		StateDir:        stateDir,
		LogsDir:         logsDir,
		ProwlarrCfg:     cfg.ProwlarrCfg,
		Language:        cfg.Language,
		Weights:         cfg.QualityScoring.TVWeights(),
		InvalidatePath:  cfg.InvalidatePath,
		AudioRegistry:   cfg.AudioRegistry,
		Release:         cfg.Release,
	}

	return &TVSyncer{
		engine: NewTVGoEngine(engineCfg, cfg.DB),
	}
}

func (s *TVSyncer) Name() string { return "tv" }

func (s *TVSyncer) Run(ctx context.Context) error {
	if err := s.engine.Run(ctx); err != nil {
		return fmt.Errorf("tv sync: %w", err)
	}
	return nil
}

// apiEpisodeScore is the quality an episode filed through the Library API counts
// as. Those episodes are deliberate: a Seerr request, the gap fill, or a re-file
// that checked each file's name and translated its numbering. The sync asks
// Torrentio for TMDB's episode numbers, and where those differ from Cinemeta's
// (ONE PIECE, anime split into cours) its "upgrade" is another episode. Scored
// this high, they are never replaced, and a season they fill counts as complete,
// so it is not queried again on every run.
const apiEpisodeScore = 1 << 30

// protectedScore is the score a registry row is compared at. Only the copy the
// engine holds in memory is raised; the database keeps the real score.
func protectedScore(score int, source string) int {
	if source == "api" && score < apiEpisodeScore {
		return apiEpisodeScore
	}
	return score
}

// reTVFanEdit matches fan re-edits, which cut and renumber episodes their own
// way: "One Pace", "Chronologically LOST".
var reTVFanEdit = regexp.MustCompile(`(?i)(^|[^a-z])(one[ ._-]?pace|chronologically|fan[ ._-]?edit|recut)([^a-z]|$)`)
