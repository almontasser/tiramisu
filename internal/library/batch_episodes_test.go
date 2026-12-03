package library

import "testing"

// Sukebei and Nyaa batches name their files "[Group] Title - 01.mkv" or "Title [01].mkv", with
// no SxxEyy: the names come from stack/migrate/test_bridge_sukebei.py and real batches.
func TestBatchEpisodesNumbersAFanSubBatch(t *testing.T) {
	files := []FileStat{
		{ID: 2, Path: "Yoasobi Gurashi! [WEBRip][UNC]/[G] Yoasobi Gurashi! - 02 [1080p].mkv"},
		{ID: 1, Path: "Yoasobi Gurashi! [WEBRip][UNC]/[G] Yoasobi Gurashi! - 01 [1080p].mkv"},
		{ID: 3, Path: "Yoasobi Gurashi! [WEBRip][UNC]/[G] Yoasobi Gurashi! - 03v2 [1080p].mkv"},
		{ID: 4, Path: "Yoasobi Gurashi! [WEBRip][UNC]/[G] Yoasobi Gurashi! NCOP [1080p].mkv"},
		{ID: 5, Path: "Yoasobi Gurashi! [WEBRip][UNC]/readme.txt"},
	}
	if got := packEpisodes(files); len(got) != 0 {
		t.Fatalf("packEpisodes named %d files without SxxEyy", len(got))
	}
	got := batchEpisodes(files, 1, nil)
	want := map[int]int{1: 1, 2: 2, 3: 3}
	if len(got) != len(want) {
		t.Fatalf("got %+v; want episodes 1-3", got)
	}
	for _, w := range got {
		if w.season != 1 || want[w.episode] != w.file.ID || w.last != w.episode {
			t.Fatalf("file %d filed as S%02dE%02d", w.file.ID, w.season, w.episode)
		}
	}
	vcb := []FileStat{
		{ID: 1, Path: "[VCB-Studio] Harem Camp!/[VCB-Studio] Harem Camp! [01][Ma10p_1080p][x265_flac].mkv"},
		{ID: 2, Path: "[VCB-Studio] Harem Camp!/[VCB-Studio] Harem Camp! [02][Ma10p_1080p][x265_flac].mkv"},
		{ID: 3, Path: "[VCB-Studio] Harem Camp!/SPs/[VCB-Studio] Harem Camp! [Menu01][Ma10p_1080p][x265].mkv"},
	}
	if got := batchEpisodes(vcb, 2, nil); len(got) != 2 || got[0].season != 2 {
		t.Fatalf("VCB batch: got %+v; want S02E01-E02", got)
	}
}

func TestBatchEpisodesRefusesWhatItCannotNumber(t *testing.T) {
	for name, files := range map[string][]FileStat{
		"second cour numbered on": {
			{ID: 1, Path: "[G] T - 13.mkv"}, {ID: 2, Path: "[G] T - 14.mkv"},
		},
		"a gap": {
			{ID: 1, Path: "[G] T - 01.mkv"}, {ID: 2, Path: "[G] T - 03.mkv"},
		},
		"a file without a number": {
			{ID: 1, Path: "[G] T - 01.mkv"}, {ID: 2, Path: "[G] T Recap.mkv"},
		},
		"one number twice": {
			{ID: 1, Path: "[G] T - 01.mkv"}, {ID: 2, Path: "[H] T - 01.mkv"},
		},
		"a resolution is no number": {
			{ID: 1, Path: "[G] T [1080p].mkv"},
		},
	} {
		if got := batchEpisodes(files, 1, nil); len(got) != 0 {
			t.Errorf("%s: got %+v; want nothing", name, got)
		}
	}
}
