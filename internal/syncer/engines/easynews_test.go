package engines

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"tiramisu/internal/easynews"
	"tiramisu/internal/library"
	"tiramisu/internal/prowlarr"
)

type recordingBackend struct {
	Backend
	added, removed []string
}

func (b *recordingBackend) Add(_ context.Context, link, _ string) (string, bool, error) {
	b.added = append(b.added, link)
	return library.HashFromMagnet(link), true, nil
}
func (b *recordingBackend) Remove(_ context.Context, hash string) error {
	b.removed = append(b.removed, hash)
	return nil
}
func (b *recordingBackend) Refs(context.Context) ([]TorrentRef, error) { return nil, nil }

// A filed Easynews item must look like a torrent to the syncs, which drop stubs whose hash
// no backend lists, and must never reach the engine as a magnet.
func TestEasynewsItemsStayOutOfTheEngine(t *testing.T) {
	dir := t.TempDir()
	it := easynews.Item{Hash: "aa", Filename: "Film.2024.1080p", Ext: ".mkv", Size: 42}
	if err := os.WriteFile(filepath.Join(dir, "easynews.json"), []byte(`[{"hash":"aa","filename":"Film.2024.1080p","ext":".mkv","size":42}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	sv, err := easynews.Start(dir, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	old := easynews.Active
	easynews.Active = sv
	defer func() { easynews.Active = old }()

	inner := &recordingBackend{}
	b := WithEasynews(inner)
	id := it.ID()
	if h, ok, err := b.Add(context.Background(), library.BuildMagnet(id, "Film", nil), "Film"); h != id || !ok || err != nil || len(inner.added) != 0 {
		t.Fatalf("Add = %s %v %v, engine saw %v", h, ok, err, inner.added)
	}
	if info, err := b.Info(context.Background(), id); err != nil || len(info.FileStats) != 1 || info.FileStats[0].ID != 1 || info.FileStats[0].Length != 42 {
		t.Fatalf("Info = %+v, %v", info, err)
	}
	refs, _ := b.Refs(context.Background())
	if len(refs) != 1 || refs[0].Hash != id {
		t.Fatalf("Refs = %+v", refs)
	}
	torrent := "0123456789abcdef0123456789abcdef01234567"
	if _, _, err := b.Add(context.Background(), library.BuildMagnet(torrent, "T", nil), "T"); err != nil || len(inner.added) != 1 {
		t.Fatalf("a torrent must still reach the engine: %v %v", err, inner.added)
	}
	if err := b.Remove(context.Background(), id); err != nil || sv.Kept(id) || len(inner.removed) != 0 {
		t.Fatalf("Remove: %v kept=%v engine=%v", err, sv.Kept(id), inner.removed)
	}
}

// A focus run offers Easynews posts only for episodes not on disk or whose release died: a
// post outscores the torrents of a season and would replace the working ones.
func TestEasynewsFocusOffersOnlyMissingEpisodes(t *testing.T) {
	e := &TVGoEngine{
		registry:        map[string]TVEpisodeEntry{},
		deadEpisodeKeys: map[string]bool{},
	}
	key := func(ep int) string { return e.episodeKey("Show", "2020-01-01", 1, ep) }
	e.registry[key(1)] = TVEpisodeEntry{}
	e.registry[key(2)] = TVEpisodeEntry{}
	e.deadEpisodeKeys[key(2)] = true
	post := func(name string) prowlarr.Stream { return prowlarr.Stream{Title: name + "\n👤 100"} }
	got := e.missingEpisodePosts([]prowlarr.Stream{
		post("Show.S01E01.1080p.WEB"), // on disk and alive
		post("Show.S01E02.1080p.WEB"), // on disk, release dead
		post("Show.S01E03.1080p.WEB"), // missing
		post("Show.1080p.WEB"),        // names no episode
	}, "Show", "2020-01-01")
	if len(got) != 2 || firstLine(got[0].Title) != "Show.S01E02.1080p.WEB" || firstLine(got[1].Title) != "Show.S01E03.1080p.WEB" {
		t.Fatalf("got %v", got)
	}
}

// Easynews names say the language in words; the IT flag had none, so Italian dubs scored as
// English releases.
func TestExcludedLanguageWordsCatchEasynewsDubs(t *testing.T) {
	re := CompileLanguageRegex(ExcludedTitleTerms([]string{"IT", "PL"}), []string{"IT", "PL"})
	for _, name := range []string{"Mad.Men.S05E02.iTALiAN.1080p.WEB.H264-NEUROSiS", "The.Holdovers.2023.iTA.ENG.1080p", "flame-dune.part.two.2024.pldub.bdrip"} {
		if !re.MatchString(name) {
			t.Errorf("%s is not excluded", name)
		}
	}
	if re.MatchString("Only.Murders.in.the.Building.S01E06.1080p.WEB.h264-capital") {
		t.Error("an English release is excluded")
	}
	if ExcludedLanguageSet([]string{"IT"})["it"] {
		t.Error("the IT flag must not start gating discovery by original language")
	}
}

// Easynews is a text search: a spin-off whose title extends the show's must not pass as it.
func TestEasynewsPostsNameTheShowExactly(t *testing.T) {
	known := []string{"All American", "Shetland (2013)"}
	for name, want := range map[string]bool{
		"All.American.S08E03.1080p.AMZN.WEB-DL.mkv":         true,
		"All.American.Homecoming.S01E03.1080p.WEB.h264.mkv": false,
		"Shetland.(2013).S04E02.1080p.AMZN.Webrip.mkv":      true,
		"shetland.s04e02.1080p.hdtv.h264-mtb.mkv":           true,
		"All.Americans.S01E01.mkv":                          false,
	} {
		if got := namesShowExactly(name, known); got != want {
			t.Errorf("%s: got %v, want %v", name, got, want)
		}
	}
}
