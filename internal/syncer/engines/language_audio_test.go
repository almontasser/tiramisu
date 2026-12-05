package engines

import (
	"slices"
	"testing"
)

// The parser's cases (release-selection.md, Language rules, Tests: Parser): each name read
// after its title, with the title's original language, gives its audio set and classes.
func TestReleaseAudio(t *testing.T) {
	film := func(title string, year int) func(string) string {
		return (&filmRef{titles: []string{title}, year: year}).tail
	}
	for _, tc := range []struct {
		name, orig  string
		tail        func(string) string
		want        []string
		dubbed      bool
		origEnglish bool
		unknownDub  bool
	}{
		{"Movie.2024.1080p.WEB-DL.DDP5.1.H.264-GRP", "en", film("Movie", 2024), []string{"en"}, false, false, false},
		{"Mad.Men.S05E02.iTALiAN.1080p.WEB.H264-NEUROSiS", "en", showTail, []string{"it"}, true, false, false},
		{"The.Holdovers.2023.iTA.ENG.1080p", "en", film("The Holdovers", 2023), []string{"it", "en"}, false, false, false},
		{"Movie.2024.1080p.MULTi.VFF.x264", "en", film("Movie", 2024), []string{"en", "fr"}, false, false, false},
		{"Movie.2024.1080p.BluRay.DUAL.x264", "en", film("Movie", 2024), []string{"en"}, false, false, false},
		{"Movie (2026) 1080p HC DCPRip AAC5 1 [Ukr Dub]", "en", film("Movie", 2026), []string{"uk"}, true, false, false},
		{"Movie.2026.1080p.WEB-DL.UKR.ENG.H.264", "en", film("Movie", 2026), []string{"uk", "en"}, false, false, false},
		{"Movie.2024.1080p.Arabic.WEB-DL", "en", film("Movie", 2024), []string{"ar"}, false, false, false},
		// Gap G3: a Korean original named KOREAN is its original.
		{"Film.2024.KOREAN.1080p.WEB-DL", "ko", film("Film", 2024), []string{"ko"}, false, false, false},
		// The subtitle rule applies to every token: KOREAN and ENG before SUBS are subtitles.
		{"Film.2024.1080p.WEB-DL.KOREAN.ENG.SUBS", "ko", film("Film", 2024), []string{"ko"}, false, false, false},
		{"Film.2024.GERMAN.DL.1080p.BluRay", "ko", film("Film", 2024), []string{"de", "ko"}, false, false, false},
		{"Film.2024.GERMAN.1080p.WEB-DL", "ko", film("Film", 2024), []string{"de"}, true, false, false},
		{"Film.2024.GERMAN.ML.1080p", "ko", film("Film", 2024), []string{"de", "ko", "en"}, false, true, false},
		{"[SubsPlease] Show - 01 (1080p) [ABCD1234].mkv", "ja", showTail, []string{"ja"}, false, false, false},
		// Erai-raws: the bracketed codes after "Multiple Subtitle" are subtitles (not sourced).
		{"[Erai-raws] Show - 01 [1080p][Multiple Subtitle][ENG][ITA]", "ja", showTail, []string{"ja"}, false, false, false},
		{"[Erai-raws] Show - 01 [1080p][Multiple Subtitle] [ENG][POR-BR][SPA-LA][ARA][FRE][GER][ITA][RUS]", "ja", showTail, []string{"ja"}, false, false, false},
		{"Show S01 1080p BluRay Dual Audio", "ja", showTail, []string{"ja", "en"}, false, true, false},
		{"Show S01E01 1080p [Eng Dub]", "ja", showTail, []string{"en"}, false, false, false},
		// A bare Dubbed is an unknown dub: never dubbed, never original.
		{"Show.S01E01.Dubbed.1080p", "ja", showTail, nil, false, false, true},
		// Deviation: VO and VOSTFR say the original, the French is subtitles.
		{"Movie.2024.VOSTFR.1080p", "ja", film("Movie", 2024), []string{"ja"}, false, false, false},
		{"Movie.2024.VO.1080p", "ja", film("Movie", 2024), []string{"ja"}, false, false, false},
		// Deviation: Chinese subtitle markers are no audio; Sonarr's 国语音轨 is.
		{"Movie 2024 [1080p][简繁内封字幕]", "ja", film("Movie", 2024), []string{"ja"}, false, false, false},
		{"Movie 2024 [1080p][CHS][BIG5]", "ja", film("Movie", 2024), []string{"ja"}, false, false, false},
		{"Movie 2024 1080p 国语音轨", "ja", film("Movie", 2024), []string{"zh"}, true, false, false},
		{"Doraemon.S01E01.Hindi.Tamil.Telugu.1080p", "ja", showTail, []string{"hi", "ta", "te"}, true, false, false},
		{"Movie.2024.1080p.BluRay.DTS-ES.x264", "en", film("Movie", 2024), []string{"en"}, false, false, false},
		{"Movie.2024.1080p.SUB.PL.x264", "en", film("Movie", 2024), []string{"en"}, false, false, false},
		{"Movie.2024.1080p.Multi-Subs.x264", "en", film("Movie", 2024), []string{"en"}, false, false, false},
		{"The.French.Dispatch.2021.1080p.BluRay", "en", film("The French Dispatch", 2021), []string{"en"}, false, false, false},
		// An unknown original reads as English.
		{"Mad.Men.S05E02.iTALiAN.1080p.WEB.H264-NEUROSiS", "", showTail, []string{"it"}, true, false, false},
		{"Movie.2024.1080p.MULTi.VFF.x264", "xx", film("Movie", 2024), []string{"en", "fr"}, false, false, false},
		// Deviation: language words match whole words only.
		{"Movie.2024.1080p.WEB-DL.Thaiboxer.Cut", "en", film("Movie", 2024), []string{"en"}, false, false, false},
		// Deviation: a dub token is parsed (TRaSH's Dubs Only), unless the release says Dual Audio.
		{"Show S01 1080p Dual Audio Dubbed", "ja", showTail, []string{"ja", "en"}, false, true, false},
		// A word glued to SUB names no audio; a language before "subbed" is subtitles.
		{"Movie.2024.1080p.UKRSUB.x264", "en", film("Movie", 2024), []string{"en"}, false, false, false},
		{"Movie.2024.1080p.Italian.Subbed.x264", "en", film("Movie", 2024), []string{"en"}, false, false, false},
		// Letters whose capitals take other bytes before a code ("ı" is 2 bytes, "I" 1).
		{"Show.S01E01.ııııı.EN.1080p", "en", showTail, []string{"en"}, false, false, false},
		// TRaSH: JA+EN is the original and English.
		{"Show S01 1080p JA+EN", "ja", showTail, []string{"ja", "en"}, false, true, false},
	} {
		a := releaseAudio(tc.tail(tc.name), tc.orig)
		if !sameLangs(a.langs, tc.want) || a.dubbed(tc.orig) != tc.dubbed || a.origEnglish(tc.orig) != tc.origEnglish || a.unknownDub != tc.unknownDub {
			t.Errorf("%s (orig %q): %v dubbed=%v origEnglish=%v unknownDub=%v; want %v %v %v %v", tc.name, tc.orig,
				a.langs, a.dubbed(tc.orig), a.origEnglish(tc.orig), a.unknownDub, tc.want, tc.dubbed, tc.origEnglish, tc.unknownDub)
		}
	}
}

// Torrentio's flag emoji name the country's languages.
func TestReleaseAudioFlags(t *testing.T) {
	a := releaseAudio("S01E01.1080p\n👤 50 🇵🇱", "en")
	if !slices.Equal(a.langs, []string{"pl"}) || !a.dubbed("en") {
		t.Errorf("%+v", a)
	}
}

// Normalisation (release-selection.md, Normalisation): one base code per language, "" for
// tags that name none.
func TestNormalizeLanguage(t *testing.T) {
	for in, want := range map[string]string{
		"eng": "en", "en": "en", "en-US": "en", "'eng'": "en", " ENG ": "en", "pl-PL": "pl", "ger": "de", "fre": "fr",
		"chi": "zh", "zho": "zh", "yue": "zh", "cn": "zh", "cmn": "zh", "heb": "he", "iw": "he", "nob": "no", "nb": "no",
		"nn": "no", "tl": "fil", "ara": "ar", "jpn": "ja",
		"und": "", "": "", "zxx": "", "unk": "", "mul": "", "mis": "", "cpe": "", "sla": "", "qaa": "", "qtz": "",
		"czech": "", "xx": "",
	} {
		if got := NormalizeLanguage(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	// TMDB's cn and Jellyfin's yue are one language, as are no and nob.
	if NormalizeLanguage("yue") != NormalizeLanguage("cn") || NormalizeLanguage("nob") != NormalizeLanguage("no") {
		t.Error("families not folded")
	}
}

// A stub's verdict from Jellyfin's tracks: dubbed when some track is known and none is the
// original, English or Arabic; no verdict when none is known.
func TestTracksDubbed(t *testing.T) {
	for _, tc := range []struct {
		tags          []string
		orig          string
		dubbed, known bool
	}{
		{[]string{"eng"}, "en", false, true},
		{[]string{"pol"}, "en", true, true},
		{[]string{"pl-PL", "en-US"}, "en", false, true}, // Deep Space Nine
		{[]string{"eng"}, "ja", false, true},            // Pokémon
		{[]string{"jpn"}, "ar", true, true},             // Future Folktales
		{[]string{"und"}, "en", false, false},
		{[]string{"und", "ita"}, "en", true, true},
		{[]string{"yue"}, "cn", false, true},
		{[]string{"heb"}, "he", false, true},
		{[]string{"nob"}, "no", false, true},
		{nil, "en", false, false},
	} {
		d, k := TracksDubbed(tc.tags, tc.orig)
		if d != tc.dubbed || k != tc.known {
			t.Errorf("%v orig %s: dubbed=%v known=%v", tc.tags, tc.orig, d, k)
		}
	}
}

// Dubbed candidates sort last; among the rest, original-plus-English first, then Priority. The
// class is no number: QualityScore and Priority stay as scored.
func TestLanguageOrder(t *testing.T) {
	streams := []TVStream{
		{Title: "dub", Priority: 2000, Dubbed: true},
		{Title: "orig", Priority: 1200},
		{Title: "orig+en 720p", Priority: 700, OrigEnglish: true},
		{Title: "orig low", Priority: 1000},
	}
	slices.SortStableFunc(streams, func(a, b TVStream) int {
		if lessTVStream(a, b) {
			return -1
		}
		if lessTVStream(b, a) {
			return 1
		}
		return 0
	})
	var got []string
	for _, s := range streams {
		got = append(got, s.Title)
	}
	if want := []string{"orig+en 720p", "orig", "orig low", "dub"}; !slices.Equal(got, want) {
		t.Errorf("%v", got)
	}
}
