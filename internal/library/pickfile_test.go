package library

import "testing"

func TestPickFileForEpisodeMatchesByName(t *testing.T) {
	m := &Manager{}
	files := []FileStat{
		{ID: 1, Path: "Show.S01E01.mkv", Length: 900},
		{ID: 2, Path: "Show.S01E02.mkv", Length: 800},
	}
	got, err := m.pickFileForEpisode(AddRequest{Season: 1, Episode: 2}, files)
	if err != nil || got.ID != 2 {
		t.Fatalf("got %+v, %v; want file 2", got, err)
	}
}

// A batch numbered absolutely has no SxxExx in its names. Guessing the
// largest file filed one episode's file under hundreds of episode numbers.
func TestPickFileForEpisodeRefusesToGuessInABatch(t *testing.T) {
	m := &Manager{}
	files := []FileStat{
		{ID: 1, Path: "One Piece - 0095.mkv", Length: 900},
		{ID: 2, Path: "One Piece - 0096.mkv", Length: 1000},
	}
	if got, err := m.pickFileForEpisode(AddRequest{Season: 7, Episode: 5}, files); err == nil {
		t.Fatalf("picked %+v; want an error asking for file_index", got)
	}
}

// With one video file the torrent is the episode, whatever the name says.
func TestPickFileForEpisodeSingleVideoFallsBack(t *testing.T) {
	m := &Manager{}
	files := []FileStat{
		{ID: 1, Path: "release.nfo", Length: 10},
		{ID: 2, Path: "Some Episode Title.mkv", Length: 700},
	}
	got, err := m.pickFileForEpisode(AddRequest{Season: 2, Episode: 3}, files)
	if err != nil || got.ID != 2 {
		t.Fatalf("got %+v, %v; want the only video file", got, err)
	}
}

// A pack of films: the file named for the movie, not the largest, and a year in
// the name tells The Dark Knight from The Dark Knight Rises.
func TestMovieFileNamesTheMovieInAPack(t *testing.T) {
	files := []FileStat{
		{ID: 5, Path: "Amazing Films 11/DK1 Batman Begins (2005) 1080p Surround.mp4", Length: 4 << 30},
		{ID: 12, Path: "Amazing Films 11/DK2 The Dark Knight (2008) 1080p Surround.mp4", Length: 4 << 30},
		{ID: 13, Path: "Amazing Films 11/DK3 The Dark Knight Rises (2012) 1080p Surround.mp4", Length: 5 << 30},
		{ID: 14, Path: "Amazing Films 11/Spiderman 3 (2007) 1080p x264.mkv", Length: 3 << 30},
	}
	if got := MovieFile(files, "The Dark Knight", 2008); got == nil || got.ID != 12 {
		t.Fatalf("got %+v; want file 12", got)
	}
	if got := MovieFile(files, "Spider-Man 3", 2007); got == nil || got.ID != 14 {
		t.Fatalf("got %+v; want file 14, named with the hyphen squeezed out", got)
	}
}

// With no file named for the movie, a pack is refused: the largest file of "30
// Movies That Make Men Cry" was filed as Good Will Hunting.
func TestMovieFileRefusesAnUnnamedPack(t *testing.T) {
	files := []FileStat{
		{ID: 60, Path: "Good.Will.Hunting.1997.1080p.mp4", Length: 2 << 30},
		{ID: 73, Path: "Some.Other.Film.2003.1080p.REMUX.mkv", Length: 38 << 30},
		{ID: 74, Path: "Another.Film.2009.1080p.mkv", Length: 2 << 30},
	}
	if got := MovieFile(files, "The Boy and the Beast", 2015); got != nil {
		t.Fatalf("picked %+v; want nil", got)
	}
}

// A single film ships with a sample, a small unmarked extra and a text file; its
// name need not match the title at all.
func TestMovieFileTakesTheOneFeature(t *testing.T) {
	files := []FileStat{
		{ID: 1, Path: "Bakemono.no.Ko.2015.1080p/Bakemono.no.Ko.2015.1080p.mkv", Length: 6 << 30},
		{ID: 2, Path: "Bakemono.no.Ko.2015.1080p/Sample/sample.mkv", Length: 80 << 20},
		{ID: 3, Path: "Bakemono.no.Ko.2015.1080p/intro.mp4", Length: 200 << 20},
		{ID: 4, Path: "Bakemono.no.Ko.2015.1080p/RARBG.txt", Length: 1 << 10},
	}
	if got := MovieFile(files, "The Boy and the Beast", 2015); got == nil || got.ID != 1 {
		t.Fatalf("got %+v; want file 1", got)
	}
}

// An explicit file_index skips name matching entirely, which is how a caller
// that knows the file (Torrentio's fileIdx) files an absolutely numbered batch.
func TestPickFileForEpisodeHonoursFileIndex(t *testing.T) {
	m := &Manager{}
	files := []FileStat{
		{ID: 1, Path: "One Piece - 0095.mkv", Length: 900},
		{ID: 2, Path: "One Piece - 0096.mkv", Length: 1000},
	}
	got, err := m.pickFileForEpisode(AddRequest{Season: 7, Episode: 5, FileIndex: 1}, files)
	if err != nil || got.ID != 1 {
		t.Fatalf("got %+v, %v; want file 1", got, err)
	}
}

// "Extra" in "Extra-Terrestrial" read as a bonus video, so E.T.'s one file was no
// feature and the add was refused three times.
func TestPickFileTakesETsOneFile(t *testing.T) {
	m := &Manager{}
	files := []FileStat{
		{ID: 0, Path: "ET.The.Extra-Terrestrial.1982.Blu-ray.1080p.DTS.dxva.x264-FL/ET.The.Extra-Terrestrial.1982.Blu-ray.1080p.DTS.dxva.x264-FL.mkv", Length: 12 << 30},
		{ID: 1, Path: "ET.The.Extra-Terrestrial.1982.Blu-ray.1080p.DTS.dxva.x264-FL/ET.The.Extra-Terrestrial.1982.Blu-ray.1080p.DTS.dxva.x264-FL.nfo", Length: 4 << 10},
	}
	req := AddRequest{Title: "E.T. the Extra-Terrestrial", ReleaseDate: "1982-06-11",
		ReleaseTitle: "ET.The.Extra-Terrestrial.1982.Blu-ray.1080p.DTS.dxva.x264-FL"}
	if got, err := m.pickFile(req, files); err != nil || got.ID != 0 {
		t.Fatalf("got %+v, %v; want file 0", got, err)
	}
	if got := MovieFile(files, req.Title, 1982); got == nil || got.ID != 0 {
		t.Fatalf("MovieFile got %+v; want file 0 for the sync too", got)
	}
}

// The film, not its sample, and a junk word the title does not carry still marks junk.
func TestPickFileSkipsTheSample(t *testing.T) {
	m := &Manager{}
	files := []FileStat{
		{ID: 1, Path: "ET.1982/fl-et-sample.mkv", Length: 60 << 20},
		{ID: 2, Path: "ET.1982/ET.The.Extra-Terrestrial.1982.Blu-ray.1080p.DTS.dxva.x264-FL.mkv", Length: 12 << 30},
	}
	req := AddRequest{Title: "E.T. the Extra-Terrestrial", ReleaseDate: "1982-06-11"}
	if got, err := m.pickFile(req, files); err != nil || got.ID != 2 {
		t.Fatalf("got %+v, %v; want file 2", got, err)
	}
	for _, name := range []string{
		"ET.The.Extra-Terrestrial.1982-sample.mkv",
		"ET.The.Extra-Terrestrial.1982.Trailer.mkv",
		"ET.The.Extra-Terrestrial.1982 - Extra - Making of.mkv",
	} {
		if !junkFor(name, req.Title) {
			t.Errorf("%s is not junk; want junk", name)
		}
	}
}

// A pack of two films, neither named for the title, is still refused, and one
// named for E.T. is picked over the larger film.
func TestPickFileInATwoFilmPack(t *testing.T) {
	m := &Manager{}
	req := AddRequest{Title: "E.T. the Extra-Terrestrial", ReleaseDate: "1982-06-11"}
	unnamed := []FileStat{
		{ID: 1, Path: "Spielberg/Jaws.1975.1080p.mkv", Length: 10 << 30},
		{ID: 2, Path: "Spielberg/Duel.1971.1080p.mkv", Length: 8 << 30},
	}
	if got, err := m.pickFile(req, unnamed); err == nil {
		t.Fatalf("picked %+v; want a refusal", got)
	}
	named := []FileStat{
		{ID: 1, Path: "Spielberg/Jaws.1975.1080p.mkv", Length: 14 << 30},
		{ID: 2, Path: "Spielberg/ET.The.Extra-Terrestrial.1982.Blu-ray.1080p.DTS.dxva.x264-FL.mkv", Length: 12 << 30},
	}
	if got, err := m.pickFile(req, named); err != nil || got.ID != 2 {
		t.Fatalf("got %+v, %v; want file 2", got, err)
	}
}

// A title holding a year: namesMovie reads 2049 as another film's year, and the
// release-name rule (MovieLeads) names the file.
func TestMovieFileNamesATitleWithAYear(t *testing.T) {
	files := []FileStat{
		{ID: 1, Path: "Blade Runner/Blade.Runner.1982.Final.Cut.1080p.mkv", Length: 12 << 30},
		{ID: 2, Path: "Blade Runner/Blade.Runner.2049.2017.1080p.mkv", Length: 14 << 30},
	}
	if got := MovieFile(files, "Blade Runner 2049", 2017); got == nil || got.ID != 2 {
		t.Fatalf("got %+v; want file 2", got)
	}
	if got := MovieFile(files, "Blade Runner", 1982); got == nil || got.ID != 1 {
		t.Fatalf("got %+v; want file 1", got)
	}
}

// The one video file is the film even when its name trips the junk words and the
// release was accepted through a title the request does not carry: the add does
// not ask the release name to name req.Title.
func TestPickFileTakesTheOneFileWhateverItsName(t *testing.T) {
	m := &Manager{}
	files := []FileStat{
		{ID: 3, Path: "Extraños.en.un.tren.1951.1080p.BluRay.x264.mkv", Length: 9 << 30},
		{ID: 4, Path: "Extraños.en.un.tren.1951.1080p.BluRay.x264.srt", Length: 90 << 10},
	}
	req := AddRequest{Title: "Strangers on a Train", ReleaseDate: "1951-06-30",
		ReleaseTitle: "Extraños.en.un.tren.1951.1080p.BluRay.x264"}
	if MovieLeads(req.ReleaseTitle, []string{req.Title}, 1951) {
		t.Fatal("the release name names the request's title; the case tests nothing")
	}
	if got := MovieFile(files, req.Title, 1951); got != nil {
		t.Fatalf("MovieFile picked %+v; the case tests nothing", got)
	}
	if got, err := m.pickFile(req, files); err != nil || got.ID != 3 {
		t.Fatalf("got %+v, %v; want file 3", got, err)
	}
	// The fallback skips a sample and a bonus directory, and refuses two candidates.
	withSample := append([]FileStat{
		{ID: 5, Path: "Extraños.en.un.tren.1951.1080p.BluRay.x264-sample.mkv", Length: 50 << 20},
		{ID: 6, Path: "Featurettes/Extraños.en.un.tren.1951.Making.of.mkv", Length: 2 << 30},
	}, files...)
	if got, err := m.pickFile(req, withSample); err != nil || got.ID != 3 {
		t.Fatalf("got %+v, %v; want file 3", got, err)
	}
	two := append([]FileStat{{ID: 7, Path: "Extraños.en.un.tren.1951.Trailer.mkv", Length: 200 << 20}}, files...)
	if got, err := m.pickFile(req, two); err == nil {
		t.Fatalf("picked %+v; want a refusal with two candidate files", got)
	}
	hope := []FileStat{{ID: 1, Path: "Hopeu.2013.1080p.BluRay.x264.mkv", Length: 8 << 30}}
	if got, err := m.pickFile(AddRequest{Title: "Hope", ReleaseDate: "2013-10-02", ReleaseTitle: "Hopeu.2013.1080p.BluRay.x264"}, hope); err != nil || got.ID != 1 {
		t.Fatalf("got %+v, %v; want file 1", got, err)
	}
}
