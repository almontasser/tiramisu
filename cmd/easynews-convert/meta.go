package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

// meta reads what the report shows of a post from the STATE copy's tiramisu.db: the stub's
// path (inodes), from which its title and kind, and the episode key of an episode
// (tv_episodes). Best effort: the copy is of a live database, and the conversion never
// depends on it.
type meta struct {
	db *sql.DB
}

func openMeta(path string) (*meta, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	var n int
	if err := db.QueryRow(`select count(*) from tv_episodes`).Scan(&n); err != nil {
		db.Close()
		return nil, fmt.Errorf("tv_episodes: %w", err)
	}
	if err := db.QueryRow(`select count(*) from inodes where type = 'file'`).Scan(&n); err != nil {
		db.Close()
		return nil, fmt.Errorf("inodes: %w", err)
	}
	return &meta{db: db}, nil
}

type postMeta struct {
	Path, EpisodeKey string
}

// kind is "episode" for a post the TV registry holds, else the library tree its stub is in:
// "film" for movies, else the tree's name.
func (m postMeta) kind() string {
	if m.EpisodeKey != "" {
		return "episode"
	}
	for _, dir := range strings.Split(filepath.ToSlash(filepath.Dir(m.Path)), "/") {
		switch dir {
		case "movies":
			return "film"
		case "tv":
			return "episode"
		case "anime", "music", "audiobooks", "youtube":
			return dir
		}
	}
	return "unknown"
}

// title is the show's folder of an episode, the stub's name of a film, without the id's
// last eight hex digits and with spaces for underscores.
func (m postMeta) title() string {
	if m.Path == "" {
		return ""
	}
	dir := filepath.Dir(m.Path)
	var t string
	if strings.HasPrefix(strings.ToLower(filepath.Base(dir)), "season") {
		t = filepath.Base(filepath.Dir(dir))
	} else {
		t = strings.TrimSuffix(filepath.Base(m.Path), filepath.Ext(m.Path))
		if i := strings.LastIndexByte(t, '_'); i > 0 && len(t)-i == 9 {
			t = t[:i]
		}
	}
	return strings.ReplaceAll(t, "_", " ")
}

func (m *meta) lookup(id string) postMeta {
	var out postMeta
	if m == nil {
		return out
	}
	m.db.QueryRow(`select full_path from inodes where infohash = ? and type = 'file' limit 1`, id).Scan(&out.Path)
	m.db.QueryRow(`select episode_key from tv_episodes where hash = ? limit 1`, id).Scan(&out.EpisodeKey)
	return out
}

func (m *meta) close() {
	if m != nil {
		m.db.Close()
	}
}
