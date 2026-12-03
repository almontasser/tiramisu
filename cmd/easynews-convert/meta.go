package main

import (
	"database/sql"
	"fmt"
	"os"
	"strings"

	_ "modernc.org/sqlite"
)

// meta reads what the report shows of a post from the STATE copy's tiramisu.db: the
// library's title and category, and the episode key of an episode. Best effort: the copy is
// of a live database, and the conversion never depends on it.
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
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	var n int
	if err := db.QueryRow(`select count(*) from tv_episodes`).Scan(&n); err != nil {
		db.Close()
		return nil, fmt.Errorf("tv_episodes: %w", err)
	}
	return &meta{db: db}, nil
}

type postMeta struct {
	Title, Category, EpisodeKey string
}

// kind is "episode" for a post the TV registry holds, else "film" for a movie, else the
// library's category.
func (m postMeta) kind() string {
	switch {
	case m.EpisodeKey != "":
		return "episode"
	case strings.Contains(strings.ToLower(m.Category), "movie"):
		return "film"
	case m.Category != "":
		return m.Category
	}
	return "unknown"
}

func (m *meta) lookup(id string) postMeta {
	var out postMeta
	if m == nil {
		return out
	}
	m.db.QueryRow(`select title, category from gostorm_torrents where hash = ?`, id).Scan(&out.Title, &out.Category)
	m.db.QueryRow(`select episode_key from tv_episodes where hash = ? limit 1`, id).Scan(&out.EpisodeKey)
	return out
}

func (m *meta) close() {
	if m != nil {
		m.db.Close()
	}
}
