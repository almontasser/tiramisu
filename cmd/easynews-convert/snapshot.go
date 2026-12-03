package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"tiramisu/internal/usenet"
	"tiramisu/internal/usenetstore"
)

// snapRef is one release as the minimal build's store lists it.
type snapRef struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	Parked bool   `json:"parked"`
}

// writeSnapshot writes every release the store lists, sorted by id, after loading the layout
// of every one it serves and comparing the layout's size with the listed one. It fails on
// the first layout that does not load or does not match.
func writeSnapshot(state string, s *usenetstore.Store, path string, logf func(string, ...any)) error {
	refs := s.Refs()
	out := make([]snapRef, 0, len(refs))
	served, parked := 0, 0
	for _, r := range refs {
		sr := snapRef{ID: r.ID, Name: r.Name, Size: r.Size, Parked: s.Parked(r.ID)}
		out = append(out, sr)
		if sr.Parked {
			parked++
			continue
		}
		data, err := os.ReadFile(filepath.Join(state, "usenet", r.ID+".json"))
		if err != nil {
			return fmt.Errorf("layout of %s: %w", r.ID, err)
		}
		var rel usenet.Release
		if err := json.Unmarshal(data, &rel); err != nil {
			return fmt.Errorf("layout of %s: %w", r.ID, err)
		}
		if rel.Size != r.Size || len(rel.Volumes) == 0 || len(rel.Extents) == 0 {
			return fmt.Errorf("layout of %s: %d bytes in %d volumes, listed as %d bytes", r.ID, rel.Size, len(rel.Volumes), r.Size)
		}
		served++
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	data, err := json.MarshalIndent(out, "", " ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	logf("snapshot: %d listed, %d served from layouts that load with the listed size, %d parked -> %s", len(out), served, parked, path)
	return nil
}
