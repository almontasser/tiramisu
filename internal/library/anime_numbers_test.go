package library

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

// Owner decision 10: a batch whose files carry " - NN", " - NNvN" or " EpNN" is numbered when
// the add names the season: NN as the episode when it fits TMDB's count for the season, or as
// TMDB's absolute number when TMDB numbers the season so. Extras stay out (the old bridge's
// RE_NOT_EPISODE list). Names: stack/migrate/test_bridge_sukebei.py and Nyaa naming.
func TestBatchEpisodesWithTMDBNumbers(t *testing.T) {
	relative := []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
	cases := []struct {
		name  string
		files []FileStat
		tmdb  []int
		want  []int // episodes filed, in file order; nil: refused
	}{
		{"bridge test batch: - 01, - 02, NCOP", []FileStat{
			{ID: 2, Path: "[G] T - 02.mkv"}, {ID: 1, Path: "[G] T - 01.mkv"}, {ID: 3, Path: "[G] T NCOP.mkv"},
		}, relative, []int{2, 1}},
		{"SubsPlease weekly, part of the season", []FileStat{
			{ID: 1, Path: "[SubsPlease] Sousou no Frieren - 05 (1080p) [ABCD1234].mkv"},
			{ID: 2, Path: "[SubsPlease] Sousou no Frieren - 06 (1080p) [ABCD1235].mkv"},
		}, relative, []int{5, 6}},
		{"Erai-raws v2 and an Ep form", []FileStat{
			{ID: 1, Path: "[Erai-raws] Kusuriya no Hitorigoto - 01v2 [1080p][Multiple Subtitle].mkv"},
			{ID: 2, Path: "Kusuriya no Hitorigoto Ep02 [1080p].mkv"},
			{ID: 3, Path: "[Erai-raws] Kusuriya no Hitorigoto - PV 01 [1080p].mkv"},
			{ID: 4, Path: "[Erai-raws] Kusuriya no Hitorigoto - SP1 [1080p].mkv"},
			{ID: 5, Path: "[Erai-raws] Kusuriya no Hitorigoto - 特典 [1080p].mkv"},
		}, relative, []int{1, 2}},
		{"a second cour numbered on, TMDB from 1", []FileStat{
			{ID: 1, Path: "[G] T - 13.mkv"}, {ID: 2, Path: "[G] T - 14.mkv"},
		}, relative, nil},
		{"an absolute season, numbered TMDB's way", []FileStat{
			{ID: 1, Path: "[Erai-raws] One Piece - 1157 [1080p].mkv"}, {ID: 2, Path: "[Erai-raws] One Piece - 1158 [1080p].mkv"},
		}, []int{1156, 1157, 1158, 1159}, []int{1157, 1158}},
		{"an absolute season, numbered from 1", []FileStat{
			{ID: 1, Path: "[G] One Piece - 01.mkv"}, {ID: 2, Path: "[G] One Piece - 02.mkv"},
		}, []int{1156, 1157, 1158, 1159}, nil},
		{"no TMDB numbers: exactly 1..n as before", []FileStat{
			{ID: 1, Path: "[G] T - 01.mkv"}, {ID: 2, Path: "[G] T - 03.mkv"},
		}, nil, nil},
	}
	for _, tc := range cases {
		got := batchEpisodes(tc.files, 1, tc.tmdb)
		if tc.want == nil {
			if got != nil {
				t.Errorf("%s: filed %+v; want refused", tc.name, got)
			}
			continue
		}
		if len(got) != len(tc.want) {
			t.Errorf("%s: filed %+v; want %v", tc.name, got, tc.want)
			continue
		}
		for i, w := range got {
			if w.episode != tc.want[i] || w.season != 1 {
				t.Errorf("%s: file %d filed as S%02dE%02d, want E%02d", tc.name, w.file.ID, w.season, w.episode, tc.want[i])
			}
		}
	}
	for name, want := range map[string]int{"Show - 1157.mkv": 1157, "Show Ep.05.mkv": 5, "Show [03].mkv": 3, "Show NCED.mkv": 0, "Show [1080p].mkv": 0} {
		if got, _ := BatchEpisodeNumber(name); got != want {
			t.Errorf("BatchEpisodeNumber(%q) = %d, want %d", name, got, want)
		}
	}
}

type usenetGoStorm struct{ fakeGoStorm }

func (usenetGoStorm) IsUsenet(id string) bool { return id == testHash }

// inspect_torrent on a Usenet id would file it from its NZB, counting a grab: it is refused.
func TestInspectRefusesAUsenetRelease(t *testing.T) {
	gs := &usenetGoStorm{}
	m := New(Config{GoStorm: gs})
	_, err := m.Inspect(context.Background(), InspectRequest{Hash: testHash, Title: "x"})
	var he *Error
	if err == nil || !errors.As(err, &he) || he.Status != http.StatusUnprocessableEntity {
		t.Fatalf("Inspect of a Usenet id: %v", err)
	}
}
