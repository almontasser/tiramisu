package engines

import "testing"

// Release names say the language in words; the IT flag had none, so Italian dubs scored as
// English releases.
func TestExcludedLanguageWordsCatchDubs(t *testing.T) {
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

// The live excluded flags, with Radarr's tokens (LanguageParser.cs): the Ukrainian dubs the
// health job's first dry run planned as film upgrades are refused by their "Ukr Dub" tag;
// MULTi and DUAL alone exclude nothing, and DTS-ES is a sound format, not Spanish.
func TestRadarrLanguageTokensCatchDubs(t *testing.T) {
	live := []string{"IT", "ES", "FR", "DE", "RU", "CN", "KR", "TH", "PT", "BR", "UA", "PL", "NL", "TR", "SA", "IN", "CZ", "HU", "RO"}
	m := ExcludedLanguageMatcher(live)
	for _, name := range []string{
		") 1080p HC DCPRip AAC5 1 [Ukr Dub]",
		".2026.1080p.WEB-DL.UKR.ENG.H.264-GRP",
		".2026.1080p.WEB-DL.Ukrainian.H.264-GRP",
		".2026.1080p.WEB-DL.2xUKR.H.264-GRP",
		".2026.1080p.BluRay.PL.x264-GRP",
		".2026.1080p.BluRay.PLDUB.x264-GRP",
		".2026.1080p.WEB-DL.GER.DUB.x264-GRP",
		".2026.1080p.WEB-DL.TRUEFRENCH.x264-GRP",
		".2026.1080p.WEB-DL.RUS.x264-GRP",
		".2026.1080p.WEB-DL.HUN.x264-GRP",
		".2026.1080p.WEB-DL.dublado.x264-GRP",
		" [1080p][简繁内封字幕]",
	} {
		if !m.MatchString(name) {
			t.Errorf("%q is not excluded", name)
		}
	}
	for _, name := range []string{
		".1080p.NF.WEB-DL.MULTi.DDP5.1.H.264-GRP",
		".2026.1080p.BluRay.DUAL.x264-GRP",
		".2026.1080p.BluRay.DTS-ES.x264-GRP",
		".2026.1080p.BluRay.SUB.PL.x264-GRP",
		".2026.1080p.WEB-DL.pl.x264-GRP",
		".S01E02.1080p.BluRay.Remux.AVC.DTS-HD.MA.5.1-BTN",
	} {
		if m.MatchString(name) {
			t.Errorf("%q is excluded", name)
		}
	}
}

// The Ukrainian dubs the first dry run planned over five films are refused by the film filter,
// and a language word in a film's own title ("The French Dispatch") is not read as its language.
func TestUkrainianDubsOfTheFirstDryRunAreRefused(t *testing.T) {
	m := p12MovieEngine()
	m.reExclLang = ExcludedLanguageMatcher([]string{"IT", "ES", "FR", "DE", "RU", "CN", "KR", "TH", "PT", "BR", "UA", "PL", "NL", "TR", "SA", "IN", "CZ", "HU", "RO"})
	for _, title := range []string{"Ghost Soldier", "Godzilla Minus Zero", "The Further Mis-Adventures of Cliff Booth",
		"The Hunger Games: Sunrise on the Reaping", "Wild Horse Nine"} {
		name := title + " (2026) 1080p HC DCPRip AAC5 1 [Ukr Dub]"
		if c, why := m.classifyFilmStream(torrentStream(name, "1080p", 200, 6), &filmRef{year: 2026, titles: []string{title}}); c != nil || why != "excl_lang" {
			t.Errorf("%s: kept=%v %q", name, c != nil, why)
		}
	}
	if c, why := m.classifyFilmStream(torrentStream("The.French.Dispatch.2021.1080p.BluRay.x264-GRP", "1080p", 200, 6),
		&filmRef{year: 2021, titles: []string{"The French Dispatch"}}); c == nil {
		t.Errorf("The French Dispatch refused: %s", why)
	}
}
