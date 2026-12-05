package engines

import (
	"slices"
	"testing"
)

// The dubs the excluded-language matcher refused are dubbed for an English original: read
// after the title (filmRef.tail), as the matcher read them. The IT flag still gates no
// discovery by original language.
func TestExcludedLanguageWordsCatchDubs(t *testing.T) {
	for _, name := range []string{"Mad.Men.S05E02.iTALiAN.1080p.WEB.H264-NEUROSiS", "flame-dune.part.two.2024.pldub.bdrip"} {
		if a := releaseAudio(showTail(name), "en"); !a.dubbed("en") {
			t.Errorf("%s: %v, not dubbed", name, a.langs)
		}
	}
	if a := releaseAudio(showTail("Only.Murders.in.the.Building.S01E06.1080p.WEB.h264-capital"), "en"); a.dubbed("en") {
		t.Error("an English release is dubbed")
	}
	if ExcludedLanguageSet([]string{"IT"})["it"] {
		t.Error("the IT flag must not start gating discovery by original language")
	}
}

// Radarr's tokens (LanguageParser.cs) still name the dubs the old matcher caught; MULTi and DUAL
// name the original, and DTS-ES and "SUB PL" are no languages.
func TestRadarrLanguageTokensCatchDubs(t *testing.T) {
	for _, tc := range []struct {
		tail string
		want []string
	}{
		{") 1080p HC DCPRip AAC5 1 [Ukr Dub]", []string{"uk"}},
		{".2026.1080p.WEB-DL.UKR.ENG.H.264-GRP", []string{"uk", "en"}},
		{".2026.1080p.WEB-DL.Ukrainian.H.264-GRP", []string{"uk"}},
		{".2026.1080p.WEB-DL.2xUKR.H.264-GRP", []string{"uk"}},
		{".2026.1080p.BluRay.PL.x264-GRP", []string{"pl"}},
		{".2026.1080p.BluRay.PLDUB.x264-GRP", []string{"pl"}},
		{".2026.1080p.WEB-DL.GER.DUB.x264-GRP", []string{"de"}},
		{".2026.1080p.WEB-DL.TRUEFRENCH.x264-GRP", []string{"fr"}},
		{".2026.1080p.WEB-DL.RUS.x264-GRP", []string{"ru"}},
		{".2026.1080p.WEB-DL.HUN.x264-GRP", []string{"hu"}},
		{".2026.1080p.WEB-DL.dublado.x264-GRP", []string{"pt"}},
		{".1080p.NF.WEB-DL.MULTi.DDP5.1.H.264-GRP", []string{"en"}},
		{".2026.1080p.BluRay.DUAL.x264-GRP", []string{"en"}},
		{".2026.1080p.BluRay.DTS-ES.x264-GRP", []string{"en"}},
		{".2026.1080p.BluRay.SUB.PL.x264-GRP", []string{"en"}},
		{".2026.1080p.WEB-DL.pl.x264-GRP", []string{"en"}},
		{".S01E02.1080p.BluRay.Remux.AVC.DTS-HD.MA.5.1-BTN", []string{"en"}},
	} {
		got := releaseAudio(tc.tail, "en").langs
		if !sameLangs(got, tc.want) {
			t.Errorf("%q: %v, want %v", tc.tail, got, tc.want)
		}
	}
}

// The Ukrainian dubs the first dry run planned over five films are kept now, dubbed: they rank
// last and are filed only when nothing else is healthy. A film without an original language
// (no TMDB answer) is read as English. A language word in a film's own title ("The French
// Dispatch") is not read as its language.
func TestUkrainianDubsOfTheFirstDryRunAreDubbed(t *testing.T) {
	m := p12MovieEngine()
	for _, title := range []string{"Ghost Soldier", "Godzilla Minus Zero", "The Further Mis-Adventures of Cliff Booth",
		"The Hunger Games: Sunrise on the Reaping", "Wild Horse Nine"} {
		name := title + " (2026) 1080p HC DCPRip AAC5 1 [Ukr Dub]"
		c, why := m.classifyFilmStream(torrentStream(name, "1080p", 200, 6), &filmRef{year: 2026, titles: []string{title}})
		if c == nil || !c.Dubbed || !slices.Equal(c.Audio, []string{"uk"}) {
			t.Errorf("%s: kept=%v %q %+v", name, c != nil, why, c)
		}
	}
	c, why := m.classifyFilmStream(torrentStream("The.French.Dispatch.2021.1080p.BluRay.x264-GRP", "1080p", 200, 6),
		&filmRef{year: 2021, titles: []string{"The French Dispatch"}, orig: "en"})
	if c == nil || c.Dubbed || !slices.Equal(c.Audio, []string{"en"}) {
		t.Errorf("The French Dispatch: %q %+v", why, c)
	}
}

func sameLangs(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}
