package main

import (
	"bytes"
	"context"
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

// readThrough reads the first and the last 64 KiB of each release through the store's
// reader, the one the server's bridge uses, and checks that the head starts like a video.
func readThrough(ctx context.Context, s *usenetstore.Store, ids []string, logf func(string, ...any)) error {
	const n = 64 << 10
	failed := 0
	for _, id := range ids {
		ref, ok := s.Info(id)
		read := s.Serve(id)
		if !ok || read == nil {
			logf("read %s: not listed", id)
			failed++
			continue
		}
		var head, tail bytes.Buffer
		err := read(ctx, 0, n, &head)
		if err == nil {
			err = read(ctx, max(0, ref.Size-n), n, &tail)
		}
		kind := videoKind(head.Bytes())
		switch {
		case err != nil:
			logf("read %s %s: %v", id, ref.Name, err)
			failed++
		case head.Len() != n || int64(tail.Len()) != min(n, ref.Size) || kind == "":
			logf("read %s %s: head %d bytes (%q), tail %d bytes", id, ref.Name, head.Len(), kind, tail.Len())
			failed++
		default:
			logf("read %s %s: head and tail read, %s", id, ref.Name, kind)
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d reads failed", failed, len(ids))
	}
	return nil
}

func videoKind(head []byte) string {
	switch {
	case bytes.HasPrefix(head, []byte{0x1a, 0x45, 0xdf, 0xa3}):
		return "Matroska"
	case len(head) >= 8 && string(head[4:8]) == "ftyp":
		return "MP4"
	}
	return ""
}
