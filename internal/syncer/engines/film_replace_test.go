package engines

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tiramisu/internal/metadb"
)

const replacedHash = "abcdef1200000000000000000000000000000000"

// filmReplacer is a replacer over torrent candidates, with one filed film; blacklisted lists
// what it kept out.
func filmReplacer(t *testing.T, torrents []map[string]any) (r *FilmReplacer, dir, old string, blacklisted *[]string) {
	t.Helper()
	h, _, dir, old := healthFilm(t, torrents)
	blacklisted = &[]string{}
	r = &FilmReplacer{movies: h, blacklist: func(hash string) error {
		if got := filmHashes(t, dir); len(got) != 1 || got[0] == hash {
			t.Errorf("blacklisted %s while the library held %v; want the new release alone", hash, got)
		}
		*blacklisted = append(*blacklisted, hash)
		return nil
	}}
	return r, dir, old, blacklisted
}

// A film no other release replaces stays in the library, its release still allowed: on
// 2027-01-01 the button removed Me Before You first and nothing ever searched for another.
func TestReplaceFilmKeepsTheReleaseUntilAnotherIsFiled(t *testing.T) {
	slow := []map[string]any{torrentItem(1, "Film.2020.1080p.BluRay.x264-SLOW", 8)}
	for name, tc := range map[string]struct {
		torrents []map[string]any
		reason   string
	}{
		"nothing found":      {nil, "No other release"},
		"nothing it can use": {slow, "none could be filed"},
	} {
		t.Run(name, func(t *testing.T) {
			r, dir, old, blacklisted := filmReplacer(t, tc.torrents)
			withProbe(t, map[string]bool{torrentHash(1): true})
			res, err := r.Replace(context.Background(), "movies/"+filepath.Base(old))
			if err != nil || res.Replaced || !strings.Contains(res.Reason, tc.reason) {
				t.Fatalf("got %+v %v; want it kept: %q", res, err, tc.reason)
			}
			if got := filmHashes(t, dir); len(got) != 1 || got[0] != replacedHash {
				t.Errorf("the library holds %v; want the release it had", got)
			}
			if len(*blacklisted) != 0 {
				t.Errorf("blacklisted %v though the film was kept", *blacklisted)
			}
		})
	}
}

// Another release is filed whatever its score, the old one goes and is blacklisted after, and
// the day's change budget, spent here, neither stops a person's request nor is charged for it.
func TestReplaceFilmSwapsAndBlacklists(t *testing.T) {
	r, dir, old, blacklisted := filmReplacer(t, []map[string]any{torrentItem(2, "Film.2020.1080p.WEB-DL.x264-GOOD", 7)})
	withProbe(t, nil)
	db := stateDB(t)
	withBudget(t, &dbBudget{db: db, caps: metadb.BudgetCaps{}})
	res, err := r.Replace(context.Background(), old) // the absolute path works too
	if err != nil || !res.Replaced || res.Title != "Film" {
		t.Fatalf("not replaced: %+v %v", res, err)
	}
	if got := filmHashes(t, dir); len(got) != 1 || got[0] != torrentHash(2) {
		t.Fatalf("the library holds %v; want the new release alone", got)
	}
	if _, err := os.Stat(filepath.Join(dir, res.File)); err != nil {
		t.Errorf("the file reported is not there: %v", err)
	}
	if len(*blacklisted) != 1 || (*blacklisted)[0] != replacedHash {
		t.Errorf("blacklisted %v; want the old release", *blacklisted)
	}
	if used, _ := db.ChangesUsed(budgetDay); used[metadb.BudgetFilms] != 0 || used[metadb.BudgetUpgradeFilms] != 0 {
		t.Errorf("a person's replace spent the budget: %v", used)
	}
	if r.movies.e.personStarted {
		t.Error("the flag outlived the request")
	}
	// A second click waited for the first: its release is gone.
	if _, err := r.Replace(context.Background(), old); err == nil || !strings.Contains(err.Error(), "no longer in the library") {
		t.Errorf("a second replace of the same release: %v", err)
	}
}

func TestReplaceFilmCheck(t *testing.T) {
	r, dir, old, _ := filmReplacer(t, nil)
	if waiting, err := r.Check("movies/" + filepath.Base(old)); err != nil || waiting {
		t.Errorf("a film of the library: waiting %v, %v", waiting, err)
	}
	movieTreeMu.Lock()
	waiting, err := r.Check("movies/" + filepath.Base(old))
	movieTreeMu.Unlock()
	if err != nil || !waiting {
		t.Errorf("during a movie sync: waiting %v, %v", waiting, err)
	}
	os.WriteFile(filepath.Join(dir, "NoID_2020_1080p_abcdef13.mkv"), []byte(`{"url":"http://stub/stream?link=`+replacedHash+`&index=1&play"}`), 0o644)
	os.WriteFile(filepath.Join(filepath.Dir(dir), "outside.mkv"), []byte(`{"url":"http://stub/stream?link=`+replacedHash+`&index=1&play","imdb":"tt1"}`), 0o644)
	for _, p := range []string{"", "movies/", "movies/../outside.mkv", filepath.Join(filepath.Dir(dir), "outside.mkv"), "movies/Gone_2020_1080p_abcdef14.mkv", "movies/NoID_2020_1080p_abcdef13.mkv"} {
		if _, err := r.Check(p); err == nil {
			t.Errorf("%q was accepted", p)
		}
	}
}
