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
