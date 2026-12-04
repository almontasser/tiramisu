package engines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"testing"
	"time"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/config"
	"tiramisu/internal/prowlarr"
	"tiramisu/internal/usenet"
)

func p12TVEngine() *TVGoEngine {
	return &TVGoEngine{weights: config.DefaultTVWeights(), reITA: CompileLanguageRegex(nil, nil),
		reExclLang: CompileLanguageRegex(nil, nil), logger: log.New(io.Discard, "", 0), registry: map[string]TVEpisodeEntry{},
		knownTitles: map[int][]string{}, processedThisRun: map[string]bool{}}
}

func p12MovieEngine() *MovieGoEngine {
	return &MovieGoEngine{weights: config.DefaultMovieWeights(), reITA: CompileLanguageRegex(nil, nil),
		reExclLang: CompileLanguageRegex(nil, nil), logger: log.New(io.Discard, "", 0)}
}

// torrentStream is a Prowlarr torrent result as toStream builds it, with the Name line that
// carries Prowlarr's own resolution tag ("4k" when its parser said 2160).
func torrentStream(title, res string, seeders int, gb float64) prowlarr.Stream {
	return prowlarr.Stream{Name: "Torrentio\n" + res, Title: fmt.Sprintf("%s\n👤 %d ⬇️ 0\n💾 %.2fGB", title, seeders, gb),
		InfoHash: "0123456789abcdef0123456789abcdef01234567", SizeGB: gb, Protocol: "torrent"}
}

func usenetStream(title string, gb float64, byID bool) prowlarr.Stream {
	return prowlarr.Stream{Name: "Usenet\n1080p", Title: fmt.Sprintf("%s\n👤 0 ⬇️ 0\n💾 %.2fGB", title, gb),
		InfoHash: "89abcdef0123456789abcdef0123456789abcdef", SizeGB: gb, Protocol: "usenet", ByID: byID}
}

// "4K" and "UHD" are words, and an explicit 1080p wins over them: the release-selection probe's
// cases, run through the classifiers with Prowlarr's Name line (which says "4k" when its parser
// thought so).
func TestFourKNamesNeedAWordAndNo1080p(t *testing.T) {
	tv := p12TVEngine()
	for _, tc := range []struct {
		title string
		res   string
		want4 bool
	}{
		{"Show.S01E01.4Kids.Dub.1080p.WEB.h264-GRP", "1080p", false},
		{"Show.S01E01.UHD.BluRay.1080p.x264-GRP", "4k", false},
		{"Show.S01E01.2160p.UHD.WEB.h265-GRP", "4k", true},
		{"Show.S01E01.4K.HDR.WEB.h265-GRP", "4k", true},
	} {
		c := tv.classifyStream(torrentStream(tc.title, tc.res, 200, 3))
		if c == nil {
			t.Errorf("%s: rejected", tc.title)
			continue
		}
		w := tv.weights
		if is4 := c.QualityScore >= w.Res4K && w.Res4K > w.Res1080p; is4 != tc.want4 || is4KName(tc.title+" "+tc.res) != tc.want4 {
			t.Errorf("%s: 4K=%v (quality %d), want %v", tc.title, is4, c.QualityScore, tc.want4)
		}
	}
	m := p12MovieEngine()
	for _, tc := range []struct {
		title string
		res   string
		gb    float64
		want4 bool
	}{
		{"Film.2020.4K.Remaster.1080p.BluRay.x264-GRP", "4k", 8, false},
		{"Film.2020.2160p.UHD.BluRay.x265-GRP", "4k", 20, true},
	} {
		c, why := m.classifyMovieStream(torrentStream(tc.title, tc.res, 200, tc.gb))
		if c == nil || c.Is4K != tc.want4 {
			t.Errorf("%s: %+v (%s), want 4K=%v", tc.title, c, why, tc.want4)
		}
	}
}

// A Usenet release skips min_seeders and gets the profile's usenet_score (default 200) as its
// availability; QualityScore, what upgrades compare, never holds an availability term.
func TestUsenetGetsTheProfilesUsenetScore(t *testing.T) {
	m := p12MovieEngine()
	c, why := m.classifyMovieStream(usenetStream("Film.2020.1080p.WEB-DL.DDP5.1.H.264-GRP", 6, true))
	if c == nil {
		t.Fatalf("Usenet film refused: %s", why)
	}
	if c.Availability != config.DefaultUsenetScore || c.Priority != c.QualityScore+c.Availability || c.QualityScore != m.movieQuality(c.Title, 6, false) {
		t.Errorf("Usenet film: %+v", c)
	}
	t1, _ := m.classifyMovieStream(torrentStream("Film.2020.1080p.WEB-DL.DDP5.1.H.264-GRP", "1080p", 37, 6))
	if t1 == nil || t1.Availability != 37 || t1.QualityScore != c.QualityScore {
		t.Errorf("torrent film: %+v; the same release must have the same quality whatever its source", t1)
	}

	tv := p12TVEngine()
	s := tv.classifyStream(usenetStream("Show.S01E02.1080p.WEB.h264-GRP", 1.5, true))
	if s == nil || s.Availability != config.DefaultUsenetScore || s.Seeders != 0 {
		t.Fatalf("Usenet episode: %+v", s)
	}
	own := 120
	tv.weights.UsenetScore = &own
	if s := tv.classifyStream(usenetStream("Show.S01E02.1080p.WEB.h264-GRP", 1.5, true)); s == nil || s.Availability != 120 {
		t.Errorf("usenet_score 120 not used: %+v", s)
	}
	if s := tv.classifyStream(torrentStream("Show.S01E02.1080p.WEB.h264-GRP", "1080p", 2, 1.5)); s != nil {
		t.Errorf("a torrent under min_seeders passed: %+v", s)
	}
}

// A Usenet result that is a season pack or a multi-episode release is never a candidate: the
// add files one NZB as one video and would refuse it after the grab.
func TestUsenetPacksAreNeverCandidates(t *testing.T) {
	tv := p12TVEngine()
	for _, name := range []string{"Show.S01.1080p.WEB.h264-GRP", "Show.S01E01-E03.1080p.WEB.h264-GRP", "Show.S01E01E02.1080p.WEB.h264-GRP"} {
		if c := tv.classifyStream(usenetStream(name, 6, true)); c != nil {
			t.Errorf("%s: a Usenet pack is a candidate", name)
		}
		if c := tv.classifyStream(torrentStream(name, "1080p", 200, 6)); c == nil {
			t.Errorf("%s: the torrent was refused too", name)
		}
	}
}

// Gap G9: the TV path rejects what the movie path rejects, a bare CAM included (fork 2e21489).
func TestCamsAreRefusedOnBothPaths(t *testing.T) {
	tv, m := p12TVEngine(), p12MovieEngine()
	for _, name := range []string{
		"Paper.Tiger.2026.1080p.CAM.H264-CinemaCity",
		"Josephine 2026 1080p HC CAM x264-NLSubs-SJK",
		"Film.2026.1080p.HDTS.x264-GRP", "Film.2026.1080p.TELESYNC.x264-GRP", "Film.2026.1080p.DVDSCR.x264-GRP",
		"Film.2026.1080p.WORKPRINT.x264-GRP", "Film.2026.1080p.HD-TC.x264-GRP",
	} {
		if c, why := m.classifyMovieStream(torrentStream(name, "1080p", 200, 6)); c != nil || why != "garbage" {
			t.Errorf("movie %s: %+v %s", name, c, why)
		}
	}
	for _, name := range []string{"Show.S01E01.1080p.CAM.x264-GRP", "Show.S01E01.1080p.TELESYNC.x264-GRP", "Show S01E01 1080p HDCAM"} {
		if c := tv.classifyStream(torrentStream(name, "1080p", 200, 2)); c != nil {
			t.Errorf("tv %s passed", name)
		}
	}
	if c, _ := m.classifyMovieStream(torrentStream("Camera.Obscura.2026.1080p.WEB-DL.x264-GRP", "1080p", 200, 6)); c == nil {
		t.Error("a title word starting with cam was taken for a CAM")
	}
}

// Gap G7: 720p is rejected while res_720p is 0, and the bridge's private override turns it on
// at 500 for that search only; res_720p may also be set directly.
func TestOverrideTurns720pOn(t *testing.T) {
	base := SearchConfig{MovieWeights: config.DefaultMovieWeights(), TVWeights: config.DefaultTVWeights()}
	tv := p12TVEngine()
	if c := tv.classifyStream(torrentStream("Show.S01E01.720p.WEB.h264-GRP", "720p", 200, 1)); c != nil {
		t.Fatalf("720p passed the default profile: %+v", c)
	}
	body := `{"movies":{"min_seeders":2,"allow_720p":true},"tv":{"min_seeders":2,"allow_720p":true},"prowlarr":{"extra_tags":["private"]}}`
	cfg, _, err := ApplyOverrides(base, json.RawMessage(body))
	if err != nil || cfg.MovieWeights.Res720p != 500 || cfg.TVWeights.Res720p != 500 || base.TVWeights.Res720p != 0 {
		t.Fatalf("allow_720p: movies %d tv %d base %d err %v", cfg.MovieWeights.Res720p, cfg.TVWeights.Res720p, base.TVWeights.Res720p, err)
	}
	tv.weights = cfg.TVWeights
	c := tv.classifyStream(torrentStream("Show.S01E01.720p.WEB.h264-GRP", "720p", 2, 1))
	if c == nil || c.QualityScore != 500 {
		t.Fatalf("720p with the override: %+v", c)
	}
	m := p12MovieEngine()
	m.weights = cfg.MovieWeights
	if mc, why := m.classifyMovieStream(torrentStream("Film.2020.720p.BluRay.x264-GRP", "720p", 2, 5)); mc == nil || mc.QualityScore < 500 {
		t.Errorf("720p film with the override: %+v %s", mc, why)
	}
	// A 1080p release of the same name always wins: 1000 is more than 1.2 x 500.
	if hd := tv.classifyStream(torrentStream("Show.S01E01.1080p.WEB.h264-GRP", "1080p", 2, 2)); hd == nil || float64(hd.QualityScore) <= 1.2*float64(c.QualityScore) && tv.weights.Res1080p >= 1000 {
		t.Errorf("1080p vs 720p: %+v", hd)
	}
	direct, _, err := ApplyOverrides(base, json.RawMessage(`{"tv":{"res_720p":300}}`))
	if err != nil || direct.TVWeights.Res720p != 300 {
		t.Errorf("res_720p override: %d %v", direct.TVWeights.Res720p, err)
	}
	// usenet_score in an override must not write through the live profile's pointer.
	live := 200
	base.TVWeights.UsenetScore = &live
	if o, _, err := ApplyOverrides(base, json.RawMessage(`{"tv":{"usenet_score":50}}`)); err != nil || o.TVWeights.Usenet() != 50 || live != 200 {
		t.Errorf("usenet_score override: %d, live %d, %v", o.TVWeights.Usenet(), live, err)
	}
}

// The 720p size floor is TRaSH's 10 MB a minute with no 400 MiB clamp: a 24-minute anime
// episode needs 240 MiB, a 1080p one still 480 MiB.
func TestEpisodeSizeFloorFor720p(t *testing.T) {
	e := p12TVEngine()
	e.showMinutes = 24
	if got := e.minEpisodeSize("Show.S01E01.720p.WEB.h264-GRP"); got != 240<<20 {
		t.Errorf("720p floor %d MiB, want 240", got>>20)
	}
	if got := e.minEpisodeSize("Show.S01E01.1080p.WEB.h264-GRP"); got != 480<<20 {
		t.Errorf("1080p floor %d MiB, want 480", got>>20)
	}
	e.showMinutes = 120
	if got := e.minEpisodeSize("Show.S01E01.720p.WEB.h264-GRP"); got != tvMinEpisodeSize {
		t.Errorf("720p floor past 1 GiB: %d", got)
	}
}

// Gap G1: the incumbent is scored from its own release name, for quality alone; a CAM scores 0.
func TestIncumbentScoredFromItsReleaseName(t *testing.T) {
	m := p12MovieEngine()
	names := map[string]string{"a": "Film.2020.720p.WEB.h264-GRP", "b": "Film.2020.1080p.TELESYNC.x264-GRP", "c": "Film.2020.1080p.BluRay.DTS.x264-GRP"}
	m.releaseFiles = func(h string) (string, []FileStat, bool) { n, ok := names[h]; return n, nil, ok }
	stub := movieFile{path: "/m/Film_2020_1080p_aaaaaaaa.mkv", score: 225}
	stub.hash = "a"
	if got := m.incumbentScore(stub); got != m.weights.Res720p {
		t.Errorf("720p release behind a _1080p stub scored %d", got)
	}
	stub.hash = "b"
	if got := m.incumbentScore(stub); got != 0 {
		t.Errorf("a telesync incumbent scored %d, want 0", got)
	}
	stub.hash = "c"
	if got := m.incumbentScore(stub); got != m.weights.Res1080p+m.weights.Audio51 {
		t.Errorf("1080p DTS incumbent scored %d", got)
	}
	stub.hash = "unknown"
	if got := m.incumbentScore(stub); got != 225 {
		t.Errorf("unknown release: %d, want the stub name's 225", got)
	}
	// Same quality with 200 seeders does not clear the bar: seeders count on neither side.
	cand, _ := m.classifyMovieStream(torrentStream("Film.2020.1080p.BluRay.DTS.x264-OTHER", "1080p", 200, 8))
	stub.hash = "c"
	if blocked, _ := candidateBlocked(false, cand.QualityScore, m.incumbentScore(stub)); !blocked {
		t.Errorf("same quality with 200 seeders replaced the film: %d vs %d", cand.QualityScore, m.incumbentScore(stub))
	}
}

// Fork 2e21489, widened to every release: a film is the title then the year, or carries the
// film's id. An id search returning it proves nothing (anime indexers ignore the id).
func TestFilmsMustLeadWithTheTitleOrCarryItsID(t *testing.T) {
	ref := &filmRef{imdb: 1234567, tmdb: 99, year: 2026, titles: []string{"Behemoth"}}
	concert := usenetStream("misthytmin_x_nergal_(perform_behemoths_sventevith)-live_at_wacken_open_air_(2026)-ddc-1080p-h264-2026-srp", 6, false)
	film := usenetStream("Behemoth.2026.1080p.WEB-DL.DDP5.1.H.264-GRP", 6, false)
	translatedByIDSearch := usenetStream("Bestia.2026.1080p.WEB-DL.H.264-GRP", 6, true)
	translatedWithID := usenetStream("Bestia.2026.1080p.WEB-DL.H.264-GRP", 6, false)
	translatedWithID.ImdbID = 1234567
	otherWithID := usenetStream("Behemoth.2026.1080p.WEB-DL.H.264-GRP", 6, false)
	otherWithID.ImdbID = 7654321
	byTMDB := torrentStream("Bestia.2026.1080p.WEB-DL.H.264-GRP", "1080p", 50, 6)
	byTMDB.TmdbID = 99
	torrent := torrentStream("Bestia.2026.1080p.WEB-DL.H.264-GRP", "1080p", 50, 6)
	for _, tc := range []struct {
		s    prowlarr.Stream
		want bool
	}{
		{concert, false}, {film, true}, {translatedByIDSearch, false}, {translatedWithID, true},
		{otherWithID, false}, {byTMDB, true}, {torrent, false},
	} {
		if got, by := ref.owns(tc.s); got != tc.want {
			t.Errorf("%s (by %s): %v, want %v", firstLine(tc.s.Title), by, got, tc.want)
		}
	}
	ref.titles = append(ref.titles, "Bestia")
	if ok, _ := ref.owns(torrent); !ok {
		t.Error("a title TMDB lists is not the film's")
	}
}

// Fork af3585a, widened to every release: an episode carries one of the show's titles exactly,
// years aside, or the show's id; TMDB's alternative titles count ("Pocket Monsters 2023" for
// Pokémon Horizons).
func TestUsenetEpisodesFoundByTextNameTheShowExactly(t *testing.T) {
	known := []string{"All American", "Shetland (2013)"}
	for name, want := range map[string]bool{
		"All.American.S08E03.1080p.AMZN.WEB-DL.mkv":         true,
		"All.American.Homecoming.S01E03.1080p.WEB.h264.mkv": false,
		"Shetland.(2013).S04E02.1080p.AMZN.Webrip.mkv":      true,
		"shetland.s04e02.1080p.hdtv.h264-mtb.mkv":           true,
		"All.Americans.S01E01.mkv":                          false,
		"WWE.NXT.2026.11.17.1080p.WEB.h264-HEEL":            false,
	} {
		if got := namesShowExactly(name, known); got != want {
			t.Errorf("%s: got %v, want %v", name, got, want)
		}
	}
	if !namesShowExactly("WWE.NXT.2026.11.17.1080p.WEB.h264-HEEL", []string{"WWE NXT"}) {
		t.Error("a dated release of WWE NXT does not name it")
	}
	pokemon := showRef{tvdb: 424242, titles: []string{"Pokémon Horizons: The Series", "ポケットモンスター", "Pocket Monsters (2023)"}}
	byIDSearch := usenetStream("Pokemon.S01E45.1080p.WEB.h264-GRP", 1, true)
	tagged := usenetStream("Pokemon.S01E45.1080p.WEB.h264-GRP", 1, false)
	tagged.TvdbID = 424242
	otherTagged := usenetStream("Pocket.Monsters.2023.S01E45.1080p.WEB.h264-GRP", 1, false)
	otherTagged.TvdbID = 1
	for _, tc := range []struct {
		s    prowlarr.Stream
		want bool
	}{
		{usenetStream("Pocket.Monsters.2023.S01E45.1080p.WEB.h264-GRP", 1, false), true},
		{usenetStream("Pokemon.S01E45.1080p.WEB.h264-GRP", 1, false), false},
		{byIDSearch, false},
		{tagged, true},
		{otherTagged, false},
		{torrentStream("Pokemon.S01E45.1080p.WEB.h264-GRP", "1080p", 50, 1), false},
	} {
		if got, by := pokemon.owns(tc.s); got != tc.want {
			t.Errorf("%s (by %s): %v, want %v", firstLine(tc.s.Title), by, got, tc.want)
		}
	}
}

func TestUsenetFailureIsTheReleasesOrTheMoments(t *testing.T) {
	for _, tc := range []struct {
		err         error
		unavailable bool
	}{
		{fmt.Errorf("usenet: article <a@b> is on no server (%w), 1 of 9 sampled checked", usenet.ErrNoArticle), false},
		{fmt.Errorf("usenet: x: %w", usenet.ErrNotStreamable), false},
		{errors.New("usenet: the NZB holds 2 RAR sets, not one (a pack)"), false},
		{errors.New("nzb: download answered status 404"), false},
		{fmt.Errorf("nzb: download answered status 503: %w", prowlarr.ErrNZBUnavailable), true},
		{fmt.Errorf("nzb: download failed: dial: %w", prowlarr.ErrNZBUnavailable), true},
		{context.Canceled, true},
		{fmt.Errorf("usenet: could not check article <a@b>: %w", &net.OpError{Op: "dial", Err: errors.New("refused")}), true},
		{errors.New("usenet: no NNTP server is set (USENET_SERVER_1)"), true},
	} {
		if got := usenetUnavailable(tc.err); got != tc.unavailable {
			t.Errorf("%v: unavailable=%v, want %v", tc.err, got, tc.unavailable)
		}
	}
}

// The TV grab loop: a refused Usenet release stays out 12 h, the next is tried; Usenet
// unavailable stops the show's Usenet tries.
func TestTVUsenetGrabLoop(t *testing.T) {
	e := p12TVEngine()
	s := usenetStream("Show.S01E02.1080p.WEB.h264-GRP", 1.5, true)
	e.usenetAddFailed(s.InfoHash, s.Title, fmt.Errorf("usenet: gone: %w", usenet.ErrNoArticle))
	if e.classifyStream(s) != nil || e.usenetDown {
		t.Fatal("a refused release is still a candidate, or stopped Usenet")
	}
	e.usenetRefused[s.InfoHash] = time.Now().Add(-usenetRefusedTTL - time.Minute)
	if e.classifyStream(s) == nil {
		t.Fatal("the refusal outlived its 12 h")
	}
	e.usenetAddFailed(s.InfoHash, s.Title, fmt.Errorf("nzb: download answered status 429: %w", prowlarr.ErrNZBUnavailable))
	if !e.usenetDown {
		t.Fatal("Usenet unavailable did not stop the tries")
	}
	if n, tried := e.processSingle(context.Background(), "Show", "tt1", t.TempDir(), *e.classifyStream(s), "", nil); n != 0 || tried {
		t.Errorf("a Usenet release was tried after Usenet went down: %d %v", n, tried)
	}
}

// Numbering guard (P12 item 4): ONE PIECE S23 is numbered absolutely on TMDB, so S23E1157 is
// taken and S23E07 refused; a season TMDB numbers from 1 keeps the aired cap.
func TestNumberingGuardAbsoluteSeason(t *testing.T) {
	e := p12TVEngine()
	today := time.Now().Format("2006-01-02")
	var eps []tmdb.Episode
	for n := 1156; n <= 1160; n++ {
		eps = append(eps, tmdb.Episode{SeasonNumber: 23, EpisodeNumber: n, AirDate: "2026-01-01"})
	}
	eps = append(eps, tmdb.Episode{SeasonNumber: 23, EpisodeNumber: 1161, AirDate: "2099-01-01"})
	fetched := 0
	nb := tvNumbering{
		details: &tmdb.TVDetail{Seasons: []tmdb.Season{{SeasonNumber: 23, EpisodeCount: 6}},
			NextEpisodeToAir: &tmdb.NextEpisode{SeasonNumber: 23, EpisodeNumber: 1161, AirDate: today}},
		showKey: "onepiece1999",
		numbering: func(season int) *seasonNumbers {
			fetched++
			return newSeasonNumbers(eps)
		},
	}
	e.showNumbers = map[int]*seasonNumbers{}
	streams := []prowlarr.Stream{
		torrentStream("One.Piece.S23E1157.1080p.WEB.H264-VARYG", "1080p", 200, 1.5),
		torrentStream("One.Piece.S23E07.1080p.WEB.H264-SubsPlease", "1080p", 200, 1.5),
		torrentStream("One.Piece.S23E1161.1080p.WEB.H264-VARYG", "1080p", 200, 1.5),
	}
	streams[1].InfoHash, streams[2].InfoHash = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	got := e.classifyAndFilter(streams, 23, 23, map[int]int{23: 1160}, nb)
	if len(got) != 1 || got[0].EpisodeNum != 1157 {
		t.Fatalf("kept %+v; want S23E1157 alone (S23E07 is relative, S23E1161 has not aired)", got)
	}
	if fetched != 1 {
		t.Errorf("TMDB season read %d times", fetched)
	}

	// A season TMDB numbers from 1 and nobody doubts: no TMDB read, the aired cap applies.
	e2 := p12TVEngine()
	e2.showNumbers = map[int]*seasonNumbers{}
	nb2 := nb
	nb2.details = &tmdb.TVDetail{Seasons: []tmdb.Season{{SeasonNumber: 1, EpisodeCount: 10}}}
	fetched = 0
	got = e2.classifyAndFilter([]prowlarr.Stream{torrentStream("Show.S01E04.1080p.WEB.h264-GRP", "1080p", 200, 1.5)}, 1, 1, map[int]int{1: 4}, nb2)
	if len(got) != 1 || fetched != 0 {
		t.Errorf("ordinary season: kept %d, TMDB read %d times", len(got), fetched)
	}
}

// A daily show's release named by date is numbered with the TMDB episode aired that day:
// WWE NXT 2026.11.17 is the S20 episode dated 2026-11-17.
func TestDatedReleaseMapsToTheTMDBEpisodeOfThatDay(t *testing.T) {
	e := p12TVEngine()
	e.showNumbers = map[int]*seasonNumbers{}
	e.usenetDatedAfter = time.Date(2026, 11, 10, 3, 0, 0, 0, time.UTC)
	s20 := []tmdb.Episode{{SeasonNumber: 20, EpisodeNumber: 45, AirDate: "2026-11-10"}, {SeasonNumber: 20, EpisodeNumber: 46, AirDate: "2026-11-17"}}
	nb := tvNumbering{details: &tmdb.TVDetail{Seasons: []tmdb.Season{{SeasonNumber: 20, EpisodeCount: 52}}}, showKey: "wwenxt2010",
		numbering: func(season int) *seasonNumbers {
			if season == 20 {
				return newSeasonNumbers(s20)
			}
			return newSeasonNumbers(nil)
		}}
	torrent := torrentStream("WWE.NXT.2026.11.17.1080p.WEB.h264-HEEL", "1080p", 200, 3)
	old := usenetStream("WWE.NXT.2026.11.03.1080p.WEB.h264-HEEL", 3, true)
	fresh := usenetStream("WWE.NXT.2026.11.17.1080p.WEB.h264-HEEL", 3, true)
	fresh.InfoHash = "3333333333333333333333333333333333333333"
	got := e.classifyAndFilter([]prowlarr.Stream{torrent, old, fresh}, 19, 20, map[int]int{20: 46}, nb)
	if len(got) != 2 {
		t.Fatalf("kept %+v; want the torrent and the fresh Usenet release", got)
	}
	for _, c := range got {
		if c.Season != 20 || c.EpisodeNum != 46 {
			t.Errorf("%s numbered S%02dE%02d, want S20E46", firstLine(c.Title), c.Season, c.EpisodeNum)
		}
	}
	if !e.datedSeen {
		t.Error("the show was not learned as dated")
	}
}
