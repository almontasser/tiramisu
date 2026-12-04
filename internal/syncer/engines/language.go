package engines

import (
	"regexp"
	"strings"
)

// neverMatch matches nothing (a word-boundary and a non-word-boundary can
// never both hold at the same position); used when a language list is
// emptied out via config (e.g. user clears all excluded flags).
var neverMatch = regexp.MustCompile(`\b\B`)

// FlagEmoji converts a 2-letter ISO 3166-1 alpha-2 country code into its
// Unicode flag emoji via the Regional Indicator Symbol formula — no
// name-to-emoji lookup table needed.
func FlagEmoji(code string) string {
	code = strings.ToUpper(code)
	var b strings.Builder
	for _, r := range code {
		b.WriteRune(0x1F1E6 + (r - 'A'))
	}
	return b.String()
}

// CompileLanguageRegex builds a single case-insensitive regex matching any
// of the given text terms (word-boundary wrapped) or flag emoji (derived
// from ISO country codes). Returns a never-matching regex if both lists
// are empty, since an empty alternation would otherwise match everything.
func CompileLanguageRegex(terms, flagCodes []string) *regexp.Regexp {
	parts := make([]string, 0, len(terms)+len(flagCodes))
	for _, t := range terms {
		if t == "" {
			continue
		}
		parts = append(parts, `\b`+regexp.QuoteMeta(t)+`\b`)
	}
	for _, code := range flagCodes {
		if code == "" {
			continue
		}
		parts = append(parts, regexp.QuoteMeta(FlagEmoji(code)))
	}
	if len(parts) == 0 {
		return neverMatch
	}
	return regexp.MustCompile(`(?i)` + strings.Join(parts, "|"))
}

// countryLanguage holds, for one ISO 3166-1 country code, the TMDB
// original_language codes spoken there (tmdbCodes) and the release-title
// words that commonly signal that language in scene naming (titleTerms).
// titlePatterns and caseCodes are Radarr's tokens for the language (Radarr
// 33b361f3b2, src/NzbDrone.Core/Parser/LanguageParser.cs): the words its
// ParseLanguages looks for, its LanguageRegex groups (case-insensitive), and
// its CaseSensitiveLanguageRegex codes ("PL", "DE"), which count in capitals
// only and not beside "SUB". "[Ukr Dub]" is Ukrainian by its "UKR" token.
// MULTi and DUAL name no language, so they never exclude a release.
type countryLanguage struct {
	tmdbCodes     []string
	titleTerms    []string
	titlePatterns []string
	caseCodes     []string
}

// excludedFlagLanguages maps an ISO 3166-1 country code (as used in
// ExcludedFlags) to its language signals, single source of truth for both
// the TMDB original_language gate (discoverMovies/discoverShows) and the
// reExclLang title matcher. India maps to several languages since
// Bollywood/regional cinema isn't singly-coded.
var excludedFlagLanguages = map[string]countryLanguage{
	"ES": {tmdbCodes: []string{"es"}, titleTerms: []string{"spanish", "castellano", "latino", "español"}, caseCodes: []string{"ES"}},
	"FR": {tmdbCodes: []string{"fr"}, titleTerms: []string{"french", "vff", "truefrench"},
		titlePatterns: []string{`\b(?:FR|VO|VF|VFF|VFQ|VFI|VF2|TRUEFRENCH|FRENCH|FRE|FRA)\b`}},
	"DE": {tmdbCodes: []string{"de"}, titleTerms: []string{"german"},
		titlePatterns: []string{`(?:swiss)?german\b|videomann|ger[. ]dub|\bger\b`}, caseCodes: []string{"DE"}},
	"RU": {tmdbCodes: []string{"ru"}, titleTerms: []string{"russian"}, titlePatterns: []string{`\b(?:rus|ru)\b`}},
	"CN": {tmdbCodes: []string{"zh"}, titleTerms: []string{"chinese", "mandarin", "cantonese"},
		titlePatterns: []string{`\[(?:CH[ST]|BIG5|GB)\]|简|繁|字幕`}},
	"JP": {tmdbCodes: []string{"ja"}, titleTerms: []string{"japanese"}, titlePatterns: []string{`\bJAP\b`}},
	"KR": {tmdbCodes: []string{"ko"}, titleTerms: []string{"korean"}, titlePatterns: []string{`\bKOR\b`}},
	"TH": {tmdbCodes: []string{"th"}, titleTerms: []string{"thai"}},
	"PT": {tmdbCodes: []string{"pt"}, titleTerms: []string{"portuguese"}},
	"BR": {tmdbCodes: []string{"pt"}, titleTerms: []string{"brazilian"}, titlePatterns: []string{`\b(?:dublado|pt-BR)\b`}},
	"UA": {tmdbCodes: []string{"uk"}, titleTerms: []string{"ukrainian"}, titlePatterns: []string{`(?:\dx)?UKR`}},
	"PL": {tmdbCodes: []string{"pl"}, titleTerms: []string{"polish", "pldub"},
		titlePatterns: []string{`\b(?:PL\W?DUB|DUB\W?PL|LEK\W?PL|PL\W?LEK)\b`}, caseCodes: []string{"PL"}},
	// Italian has title words only: upstream left IT out (its default audience), so an IT
	// flag never gated discovery, and this keeps it that way.
	"IT": {titleTerms: []string{"italian", "ita"}},
	"NL": {tmdbCodes: []string{"nl"}, titleTerms: []string{"dutch"}},
	"TR": {tmdbCodes: []string{"tr"}, titleTerms: []string{"turkish"}},
	"SA": {tmdbCodes: []string{"ar"}, titleTerms: []string{"arabic"}},
	"IN": {
		tmdbCodes:     []string{"hi", "pa", "ta", "te", "ml", "kn", "bn", "mr", "gu", "ur"},
		titleTerms:    []string{"hindi", "punjabi", "tamil", "telugu", "malayalam", "kannada", "bengali", "marathi", "gujarati"},
		titlePatterns: []string{`\btel\b`, `\burdu\b`},
	},
	"CZ": {tmdbCodes: []string{"cs"}, titleTerms: []string{"czech"}, caseCodes: []string{"CZ"}},
	"HU": {tmdbCodes: []string{"hu"}, titleTerms: []string{"hungarian"}, titlePatterns: []string{`\b(?:HUNDUB|HUN)\b`}},
	"RO": {tmdbCodes: []string{"ro"}, titleTerms: []string{"romanian"}, titlePatterns: []string{`rodubbed`}},
}

// stringMatcher is what the engines' language gates call.
type stringMatcher interface{ MatchString(string) bool }

// excludedMatcher is the excluded-language gate: the words and flag emoji of
// CompileLanguageRegex, Radarr's patterns, and its case-sensitive codes.
type excludedMatcher struct {
	re *regexp.Regexp // case-insensitive
	cs *regexp.Regexp // the case-sensitive codes; nil for none
}

// MatchString reports a name in an excluded language. A case-sensitive code
// counts as Radarr's CaseSensitiveLanguageRegex counts it: not after or before
// "SUB" and a separator ((?<!SUB[\W|_|^]), (?![\W|_|^]SUB)), and "ES" not
// after "DTS" and a separator (DTS-ES is a sound format).
func (m excludedMatcher) MatchString(s string) bool {
	if m.re.MatchString(s) {
		return true
	}
	if m.cs == nil {
		return false
	}
	for _, loc := range m.cs.FindAllStringIndex(s, -1) {
		before, after := strings.ToUpper(s[:loc[0]]), strings.ToUpper(s[loc[1]:])
		sep := func(b byte) bool { return !(b >= 'A' && b <= 'Z' || b >= '0' && b <= '9') }
		if len(before) >= 4 && sep(before[len(before)-1]) && strings.HasSuffix(before[:len(before)-1], "SUB") {
			continue
		}
		if len(after) >= 4 && sep(after[0]) && strings.HasPrefix(after[1:], "SUB") {
			continue
		}
		if s[loc[0]:loc[1]] == "ES" && len(before) >= 4 && strings.ContainsRune("._ -", rune(before[len(before)-1])) &&
			strings.HasSuffix(before[:len(before)-1], "DTS") {
			continue
		}
		return true
	}
	return false
}

// ExcludedLanguageMatcher builds the excluded-language gate for a list of
// excluded flag codes: their title words, Radarr's tokens and the flag emoji.
func ExcludedLanguageMatcher(flagCodes []string) stringMatcher {
	m := excludedMatcher{re: CompileLanguageRegex(ExcludedTitleTerms(flagCodes), flagCodes)}
	var pats, codes []string
	for _, code := range flagCodes {
		l := excludedFlagLanguages[strings.ToUpper(code)]
		pats = append(pats, l.titlePatterns...)
		codes = append(codes, l.caseCodes...)
	}
	if len(pats) > 0 {
		m.re = regexp.MustCompile(m.re.String() + "|(?i:" + strings.Join(pats, "|") + ")")
	}
	if len(codes) > 0 {
		m.cs = regexp.MustCompile(`\b(?:` + strings.Join(codes, "|") + `)\b`)
	}
	return m
}

// ExcludedTitleTerms expands a list of excluded flag codes into the release-
// title words associated with them, for combining with flag-emoji matching
// in CompileLanguageRegex. Defense-in-depth alongside the flag-emoji match
// (Torrentio prefixes results with flag emoji; Prowlarr/scene titles use
// plain words, when they mention language at all) — not exhaustive, since
// some releases carry no language signal in the title at all (caught
// instead by ExcludedLanguageSet's TMDB original_language gate).
func ExcludedTitleTerms(flagCodes []string) []string {
	var terms []string
	for _, code := range flagCodes {
		terms = append(terms, excludedFlagLanguages[strings.ToUpper(code)].titleTerms...)
	}
	return terms
}

// ExcludedLanguageSet expands a list of excluded flag codes into the set of
// TMDB original_language codes to reject at discovery time.
func ExcludedLanguageSet(flagCodes []string) map[string]bool {
	set := make(map[string]bool)
	for _, code := range flagCodes {
		for _, lang := range excludedFlagLanguages[strings.ToUpper(code)].tmdbCodes {
			set[lang] = true
		}
	}
	return set
}

// preferredFlagTMDBLang maps a preferred-flag country code to the TMDB language tag
// whose episode names that audience's releases use. Unlisted codes are skipped.
var preferredFlagTMDBLang = map[string]string{
	"IT": "it-IT", "US": "en-US", "GB": "en-GB", "ES": "es-ES", "FR": "fr-FR",
	"DE": "de-DE", "PT": "pt-PT", "BR": "pt-BR", "NL": "nl-NL", "PL": "pl-PL",
	"RU": "ru-RU", "JP": "ja-JP", "KR": "ko-KR", "CN": "zh-CN",
}

// TMDBEpisodeLanguages returns the language tags to fetch episode names in: always
// en-US (scene names are English) plus one tag per preferred flag, deduped by base
// language so en-US and en-GB do not cost two requests.
func TMDBEpisodeLanguages(preferredFlags []string) []string {
	langs := []string{"en-US"}
	seen := map[string]bool{"en": true}
	for _, code := range preferredFlags {
		tag, ok := preferredFlagTMDBLang[strings.ToUpper(code)]
		if !ok {
			continue
		}
		base := strings.SplitN(tag, "-", 2)[0]
		if seen[base] {
			continue
		}
		seen[base] = true
		langs = append(langs, tag)
	}
	return langs
}
