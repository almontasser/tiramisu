package engines

import (
	"regexp"
	"slices"
	"strings"

	"golang.org/x/text/language"
)

// The language rules (release-selection.md, "Language rules (owner, 2026-12-05)"): a release
// whose audio is known and holds none of the title's original language, English or Arabic is
// dubbed. A dubbed release ranks after every other and is filed only when no other is healthy.
//
// The release name's tokens follow Radarr 33b361f3b2 (src/NzbDrone.Core/Parser/LanguageParser.cs,
// [RL]; Download/Aggregation/Aggregators/AggregateLanguages.cs, [RA]), Sonarr 03f822c782 (the
// same files, [SL] and [SA]) and TRaSH Guides 1a8f42d (custom formats Multi, Dubs Only, Anime
// Dual Audio and Dual Audio Asian; the French guide), with the deviations the design lists.

// audioSet is what a release name says of its audio.
type audioSet struct {
	langs []string // normalised (NormalizeLanguage), in the order first named
	// named: some token named a language, said original or said dub. Without one the set is
	// Radarr's and Sonarr's fallback to the original language.
	named bool
	// unknownDub: a dub token with no language named. Never dubbed, never original.
	unknownDub bool
}

func (a audioSet) has(lang string) bool { return slices.Contains(a.langs, lang) }

// dubbed: the audio is known, and none of it is orig, English or Arabic.
func (a audioSet) dubbed(orig string) bool {
	orig = origOrEnglish(orig)
	if len(a.langs) == 0 {
		return false
	}
	for _, l := range a.langs {
		if l == orig || l == "en" || l == "ar" {
			return false
		}
	}
	return true
}

// origEnglish: a non-English original with both the original and English.
func (a audioSet) origEnglish(orig string) bool {
	orig = origOrEnglish(orig)
	return orig != "en" && a.has(orig) && a.has("en")
}

// origOrEnglish normalises a title's original language, read as English when unknown: a
// TMDB outage must not make every release of a film dubbed.
func origOrEnglish(orig string) string {
	if o := NormalizeLanguage(orig); o != "" {
		return o
	}
	return "en"
}

// audioToken is one row of the token table: a pattern and the languages it names.
type audioToken struct {
	re    *regexp.Regexp
	langs []string
}

// audioWords are the language words Radarr reads anywhere in a name ([RL] :72-260), with
// Sonarr's azerbaijani and uzbek ([SL] :53-203), and the words of the old exclusion list
// (czech, punjabi, gujarati) that the token table took over. Whole words only: Radarr tests
// them as substrings (a deviation).
var audioWords = map[string]string{
	"english": "en", "spanish": "es", "danish": "da", "dutch": "nl", "japanese": "ja",
	"icelandic": "is", "mandarin": "zh", "cantonese": "zh", "chinese": "zh", "korean": "ko",
	"russian": "ru", "romanian": "ro", "hindi": "hi", "arabic": "ar", "thai": "th",
	"bulgarian": "bg", "polish": "pl", "vietnamese": "vi", "swedish": "sv", "norwegian": "no",
	"finnish": "fi", "turkish": "tr", "portuguese": "pt", "brazilian": "pt", "hungarian": "hu",
	"hebrew": "he", "ukrainian": "uk", "persian": "fa", "bengali": "bn", "slovak": "sk",
	"latvian": "lv", "latino": "es", "tamil": "ta", "telugu": "te", "malayalam": "ml",
	"kannada": "kn", "albanian": "sq", "afrikaans": "af", "marathi": "mr", "tagalog": "tl",
	"azerbaijani": "az", "uzbek": "uz", "czech": "cs", "punjabi": "pa", "gujarati": "gu",
}

var reAudioWords = func() *regexp.Regexp {
	words := make([]string, 0, len(audioWords))
	for w := range audioWords {
		words = append(words, w)
	}
	slices.Sort(words)
	return regexp.MustCompile(`(?i)\b(?:` + strings.Join(words, "|") + `)\b`)
}()

// audioTokens are Radarr's case-insensitive LanguageRegex groups ([RL] :18-45) and Sonarr's
// additions ([SL] :23). VO is left out of French: it says the original (TRaSH's French guide).
var audioTokens = []audioToken{
	{regexp.MustCompile(`(?i)\b(?:eng|ing)\b`), []string{"en"}},
	{regexp.MustCompile(`(?i)\b(?:ita|italian)\b`), []string{"it"}},
	{regexp.MustCompile(`(?i)(?:swiss)?german\b|videomann|ger[. ]dub|\bger\b`), []string{"de"}},
	{regexp.MustCompile(`(?i)flemish`), []string{"nl"}},
	{regexp.MustCompile(`(?i)bgaudio`), []string{"bg"}},
	{regexp.MustCompile(`(?i)rodubbed`), []string{"ro"}},
	{regexp.MustCompile(`(?i)\b(?:dublado|pt-br|por)\b`), []string{"pt"}},
	{regexp.MustCompile(`(?i)greek`), []string{"el"}},
	{regexp.MustCompile(`(?i)\b(?:fr|vf|vff|vfq|vfi|vf2|truefrench|french|fre|fra)\b`), []string{"fr"}},
	{regexp.MustCompile(`(?i)\b(?:rus|ru)\b`), []string{"ru"}},
	{regexp.MustCompile(`(?i)\b(?:hundub|hun)\b`), []string{"hu"}},
	{regexp.MustCompile(`(?i)\bhebdub\b`), []string{"he"}},
	{regexp.MustCompile(`(?i)\b(?:pl\W?dub|dub\W?pl|lek\W?pl|pl\W?lek|pldub)\b`), []string{"pl"}},
	{regexp.MustCompile(`(?i)(?:\dx)?ukr`), []string{"uk"}},
	{regexp.MustCompile(`(?i)\b(?:español|castellano|esp|spa)\b`), []string{"es"}},
	{regexp.MustCompile(`(?i)\bcatalan\b`), []string{"ca"}},
	{regexp.MustCompile(`(?i)\b(?:lat|lav|lv)\b`), []string{"lv"}},
	{regexp.MustCompile(`(?i)\btel\b`), []string{"te"}},
	{regexp.MustCompile(`(?i)\bvie\b`), []string{"vi"}},
	{regexp.MustCompile(`(?i)\b(?:jap|jpn)\b|\(ja\)`), []string{"ja"}},
	{regexp.MustCompile(`(?i)\bkor\b`), []string{"ko"}},
	{regexp.MustCompile(`(?i)\burdu\b`), []string{"ur"}},
	{regexp.MustCompile(`(?i)\bromansh\b`), []string{"rm"}},
	{regexp.MustCompile(`(?i)\bmongolian\b`), []string{"mn"}},
	{regexp.MustCompile(`(?i)\b(?:georgian|geo|ka|kat)\b`), []string{"ka"}},
	{regexp.MustCompile(`(?i)\birish\b`), []string{"ga"}},
	{regexp.MustCompile(`(?i)\btur\b`), []string{"tr"}},
	{regexp.MustCompile(`国语音轨`), []string{"zh"}},
}

// reAudioCaseCodes are Radarr's CaseSensitiveLanguageRegex codes ([RL] :48-56): capitals only,
// not beside SUB, and ES not after DTS.
var (
	reAudioCaseCodes = regexp.MustCompile(`\b(?:EN|LT|CZ|PL|BG|SK|DE|ES)\b`)
	audioCaseCodes   = map[string]string{"EN": "en", "LT": "lt", "CZ": "cs", "PL": "pl", "BG": "bg", "SK": "sk", "DE": "de", "ES": "es"}
)

var (
	// Tokens that say the original: orig ([RL] :45), VO and VOSTFR (TRaSH's French guide),
	// VOST and SUBFRENCH (not sourced; they only keep French from counting as audio).
	reAudioOrig = regexp.MustCompile(`(?i)\b(?:orig|original|vo|vostfr|vost|subfrench)\b`)
	// MULTi stands for the original plus the languages named ([TL]), unless subtitles follow.
	reAudioMulti = regexp.MustCompile(`(?i)\bmulti(?:lang|language)?\b`)
	// Dual Audio, [Dual] and the anime pairs say the original and English ([TJ]); a bare DUAL
	// says the original, as MULTi does.
	reAudioDualEn = regexp.MustCompile(`(?i)\bdual[ .-]?audio\b|\[dual\]|\b(?:ja|zh|ko)\+en\b|\ben\+ja\b`)
	reAudioDual   = regexp.MustCompile(`(?i)\bdual\b`)
	// German DL and ML ([RL] :58-59, :464-476), only when German is the only language.
	reAudioDL = regexp.MustCompile(`(?i)\bdl\b`)
	reAudioML = regexp.MustCompile(`(?i)\bml\b`)
	// TRaSH's Dubs Only: a dub names its languages and never the original, unless the release
	// says Dual Audio or Multi Audio.
	reAudioDub      = regexp.MustCompile(`(?i)\b(?:dub|dubbed|engdub|funidub)\b`)
	reAudioDubAudio = regexp.MustCompile(`(?i)\b(?:dual|multi)[-. ]?audio\b`)
	reAudioEngDub   = regexp.MustCompile(`(?i)\bengdub\b`)
	// "Multiple Subtitle" and MultiSub, and the bracketed codes after them, are subtitles, as
	// Erai-raws names its releases (not sourced).
	reAudioSubList = regexp.MustCompile(`(?i)(?:\bmultiple[ .-]?subtitles?|\bmulti-?subs?)\b\]?(?:\s*\[[^\[\]]*\])*`)
	// A word glued to SUB or SUBS ([RP] :23, HardcodedSubsRegex) names no audio.
	reAudioGluedSub = regexp.MustCompile(`(?i)^[a-z0-9]+subs?$`)
)

// audioMatch is one language token found in a name.
type audioMatch struct {
	start, end int
	langs      []string
}

func isAlnum(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b >= 0x80
}

// wordAt is the run of letters and digits around [start, end).
func wordAt(s string, start, end int) string {
	for start > 0 && isAlnum(s[start-1]) {
		start--
	}
	for end < len(s) && isAlnum(s[end]) {
		end++
	}
	return s[start:end]
}

// nextWord skips separators from i and returns the next word and where it starts.
func nextWord(s string, i int) (string, int) {
	for i < len(s) && !isAlnum(s[i]) {
		i++
	}
	j := i
	for j < len(s) && isAlnum(s[j]) {
		j++
	}
	return s[i:j], i
}

func isSubWord(w string) bool {
	switch strings.ToLower(w) {
	case "sub", "subs", "subbed":
		return true
	}
	return false
}

// releaseAudio reads the audio languages of a release from text, the name's tail after its
// title (filmRef.tail, showTail) with the rest of releaseText; orig is the title's original
// language ("" when unknown, read as English).
func releaseAudio(text, orig string) audioSet {
	orig = origOrEnglish(orig)
	line, rest, _ := strings.Cut(text, "\n")
	// Go's \b counts "_" as a letter; a separator it is.
	line = strings.ReplaceAll(line, "_", " ")

	var subSpans [][]int
	for _, loc := range reAudioSubList.FindAllStringIndex(line, -1) {
		subSpans = append(subSpans, loc)
	}
	inSubs := func(i int) bool {
		for _, sp := range subSpans {
			if i >= sp[0] && i < sp[1] {
				return true
			}
		}
		return false
	}

	var found []audioMatch
	for _, loc := range reAudioWords.FindAllStringIndex(line, -1) {
		found = append(found, audioMatch{loc[0], loc[1], []string{audioWords[strings.ToLower(line[loc[0]:loc[1]])]}})
	}
	for _, t := range audioTokens {
		for _, loc := range t.re.FindAllStringIndex(line, -1) {
			found = append(found, audioMatch{loc[0], loc[1], t.langs})
		}
	}
	for _, loc := range reAudioEngDub.FindAllStringIndex(line, -1) {
		found = append(found, audioMatch{loc[0], loc[1], []string{"en"}})
	}
	for _, loc := range reAudioCaseCodes.FindAllStringIndex(line, -1) {
		// Radarr: (?<!SUB[\W|_|^]) and (?![\W|_|^]SUB); ES after "DTS" and a separator is the
		// DTS-ES sound format. RE2 has no lookaround, so these are checked here.
		before, after := strings.ToUpper(line[:loc[0]]), strings.ToUpper(line[loc[1]:])
		if len(before) >= 4 && !isAlnum(before[len(before)-1]) && strings.HasSuffix(before[:len(before)-1], "SUB") {
			continue
		}
		if len(after) >= 4 && !isAlnum(after[0]) && strings.HasPrefix(after[1:], "SUB") {
			continue
		}
		code := line[loc[0]:loc[1]]
		if code == "ES" && len(before) >= 4 && strings.ContainsRune("._ -", rune(before[len(before)-1])) &&
			strings.HasSuffix(before[:len(before)-1], "DTS") {
			continue
		}
		found = append(found, audioMatch{loc[0], loc[1], []string{audioCaseCodes[code]}})
	}
	slices.SortStableFunc(found, func(a, b audioMatch) int { return a.start - b.start })

	// A language token followed by sub, subs or subbed, with only separators or other language
	// tokens between, names subtitles ([SL] :25-26), whatever the token.
	startsAt := func(i int) (int, bool) {
		for _, m := range found {
			if m.start == i {
				return m.end, true
			}
		}
		return 0, false
	}
	subtitle := func(m audioMatch) bool {
		if inSubs(m.start) {
			return true
		}
		if w := wordAt(line, m.start, m.end); w != line[m.start:m.end] && reAudioGluedSub.MatchString(w) {
			return true
		}
		for i := m.end; ; {
			w, at := nextWord(line, i)
			switch {
			case w == "":
				return false
			case isSubWord(w):
				return true
			}
			end, ok := startsAt(at)
			if !ok {
				return false
			}
			i = end
		}
	}

	var set audioSet
	add := func(langs ...string) {
		for _, l := range langs {
			if l = NormalizeLanguage(l); l != "" && !set.has(l) {
				set.langs = append(set.langs, l)
			}
		}
	}
	for _, m := range found {
		if !subtitle(m) {
			add(m.langs...)
		}
	}
	// Flag emoji (Torrentio's names only) stand for the country's languages.
	for _, code := range flagCountries(rest) {
		add(excludedFlagLanguages[code].tmdbCodes...)
	}
	if len(set.langs) > 0 {
		set.named = true
	}

	saysOrig, saysEnglish := false, false
	if reAudioOrig.MatchString(line) {
		saysOrig = true
	}
	for _, loc := range reAudioMulti.FindAllStringIndex(line, -1) {
		if w, _ := nextWord(line, loc[1]); !isSubWord(w) {
			saysOrig = true
		}
	}
	if reAudioDualEn.MatchString(line) {
		saysOrig, saysEnglish = true, true
	} else if reAudioDual.MatchString(line) {
		saysOrig = true
	}
	if len(set.langs) == 1 && set.langs[0] == "de" {
		for _, loc := range reAudioDL.FindAllStringIndex(line, -1) {
			b := strings.ToLower(strings.TrimRight(line[:loc[0]], "-. "))
			if !strings.HasSuffix(b, "web") {
				saysOrig = true
			}
		}
		if reAudioML.MatchString(line) {
			saysOrig, saysEnglish = true, true
		}
	}
	if reAudioDub.MatchString(line) && !reAudioDubAudio.MatchString(line) {
		set.named = true
		if len(set.langs) == 0 {
			set.unknownDub = true
		}
		return set
	}
	if saysOrig || saysEnglish {
		set.named = true
	}
	if saysOrig {
		add(orig)
	}
	if saysEnglish {
		add("en")
	}
	if len(set.langs) == 0 {
		add(orig)
	}
	return set
}

// flagCountries returns the ISO 3166-1 codes of the flag emoji in s.
func flagCountries(s string) []string {
	var out []string
	rs := []rune(s)
	for i := 0; i+1 < len(rs); i++ {
		a, b := rs[i]-0x1F1E6, rs[i+1]-0x1F1E6
		if a >= 0 && a < 26 && b >= 0 && b < 26 {
			out = append(out, string([]rune{'A' + a, 'A' + b}))
			i++
		}
	}
	return out
}

// iso6392B maps the 20 ISO 639-2/B codes to their /T codes, which language.Parse reads.
var iso6392B = map[string]string{
	"alb": "sqi", "arm": "hye", "baq": "eus", "bur": "mya", "chi": "zho", "cze": "ces", "dut": "nld",
	"fre": "fra", "geo": "kat", "ger": "deu", "gre": "ell", "ice": "isl", "mac": "mkd", "mao": "mri",
	"may": "msa", "per": "fas", "rum": "ron", "slo": "slk", "tib": "bod", "wel": "cym",
}

// iso6392Collective are the ISO 639-2 codes of language groups, not languages: the codes the
// Library of Congress's ISO 639-5 list (loc.gov/standards/iso639-5/id.php) marks as in 639-2.
var iso6392Collective = map[string]bool{}

func init() {
	for _, c := range strings.Fields(`afa alg apa art ath aus bad bai bat ber bih bnt btk cai cau cel cmc
		cpe cpf cpp crp cus day dra fiu gem ijo inc ine ira iro kar khi kro map mkh mno mun myn nah nai
		nic nub oto paa phi pra roa sai sal sem sgn sio sit sla smi son ssa tai tup tut wak wen ypk znd`) {
		iso6392Collective[c] = true
	}
}

// NormalizeLanguage reads a language tag as Jellyfin, TMDB or a release name gives it ("eng",
// "en-US", "'eng'", "ger", "iw", TMDB's "cn") as one base code ("en", "de", "he", "zh"); ""
// when the tag names no single known language (empty, und, unk, mis, mul, zxx, qaa-qtz, a
// collective code, TMDB's xx, or text that is no code).
func NormalizeLanguage(tag string) string {
	t := strings.ToLower(strings.TrimSpace(strings.Trim(strings.TrimSpace(tag), `'"`)))
	if i := strings.IndexAny(t, "-_"); i >= 0 {
		t = t[:i]
	}
	if c, ok := iso6392B[t]; ok {
		t = c
	}
	switch {
	case t == "", t == "und", t == "unk", t == "mis", t == "mul", t == "zxx", t == "xx":
		return ""
	case len(t) == 3 && t >= "qaa" && t <= "qtz", iso6392Collective[t]:
		return ""
	case t == "cn": // TMDB's Cantonese
		t = "zh"
	}
	parsed, err := language.Parse(t)
	if err != nil {
		return ""
	}
	base, conf := parsed.Base()
	if conf != language.Exact {
		return ""
	}
	switch b := base.String(); b {
	case "cmn", "yue":
		return "zh"
	case "nb", "nn":
		return "no"
	default:
		return b
	}
}

// TracksDubbed judges a stub by the audio tracks Jellyfin probed: dubbed when at least one
// track has a known language and none is orig, English or Arabic. known is false when no
// track's language is known: the release name decides then.
func TracksDubbed(tags []string, orig string) (dubbed, known bool) {
	o := NormalizeLanguage(orig)
	dubbed = true
	for _, t := range tags {
		l := NormalizeLanguage(t)
		if l == "" {
			continue
		}
		known = true
		if l == o || l == "en" || l == "ar" {
			dubbed = false
		}
	}
	return dubbed && known, known
}

// nameDubbed judges a filed release by its names (the file's, its folders', the release's):
// dubbed when the languages they name, all together, hold none of orig, English or Arabic. A
// folder often says what its files hold: Star Trek Voyager's "...Third.Season.rus-eng..."
// over files named only "... - Babylon5.ru-LostFilm.tv.avi" (2026-12-05). Names that say
// nothing don't count, and nothing named is never dubbed.
func nameDubbed(names []string, tail func(string) string, orig string) bool {
	var all audioSet
	for _, n := range names {
		a := releaseAudio(tail(n), orig)
		if !a.named {
			continue
		}
		for _, l := range a.langs {
			if !all.has(l) {
				all.langs = append(all.langs, l)
			}
		}
	}
	return all.dubbed(orig)
}

// languageOrder orders two candidates by their language classes alone: a dubbed one last, then
// one with the original and English first (the owner's "always first": a class, not a score,
// so it never enters QualityScore and never makes an upgrade). 0 leaves it to Priority.
func languageOrder(aDubbed, aOrigEnglish, bDubbed, bOrigEnglish bool) int {
	switch {
	case aDubbed != bDubbed:
		if bDubbed {
			return -1
		}
		return 1
	case aOrigEnglish != bOrigEnglish:
		if aOrigEnglish {
			return -1
		}
		return 1
	}
	return 0
}

// lessTVStream sorts TV candidates by their language classes, then by Priority.
func lessTVStream(a, b TVStream) bool {
	if c := languageOrder(a.Dubbed, a.OrigEnglish, b.Dubbed, b.OrigEnglish); c != 0 {
		return c < 0
	}
	return a.Priority > b.Priority
}
