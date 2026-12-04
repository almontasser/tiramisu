package library

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"
)

// Is a release name the film asked for? Radarr's rule (Radarr 33b361f3b2):
//   - src/NzbDrone.Core/Parser/Parser.cs: ReportMovieTitleRegex takes the title as what comes
//     before the year, after the leading [group] tags (the anime [Subgroup] patterns and
//     RequestInfoRegex, ^(?:\[.+?\])+; 【】 are read as []). CleanMovieTitle compares titles
//     without punctuation, without "a", "an", "the", "and", "or" and "of" inside the title
//     (NormalizeRegex), with German umlauts spelled out and accents removed.
//   - src/NzbDrone.Core/Parser/ParsingService.cs, TryGetMovieBySearchCriteria: the cleaned title
//     must equal the film's title, original title, or one of its alternative or translated
//     titles; a substring is never a match. The year then must be the film's
//     (parsedMovieInfo.Year < 1800 || Year == parsedMovieInfo.Year): a name with a year of
//     another film is refused, a name with no year passes on its title. Radarr's parser does
//     not read a name with no year at all (DownloadDecisionMaker.cs: "Unable to parse
//     release"); here the title of such a name ends at its resolution, so that a title TMDB
//     lists ("Il.bambino.1080p.NF.WEB-DL") is still found.
//   - Radarr's SecondaryYear and its arabic/roman numeral swap are not ported.

var (
	reLeadingGroups = regexp.MustCompile(`^\s*(?:[\[【][^\]】]*[\]】][\s._-]*)+`)
	reNameToken     = regexp.MustCompile(`[\p{L}\p{N}'’]+`)
	reYearToken     = regexp.MustCompile(`^(?:1[89]|20)\d{2}$`)
	reResToken      = regexp.MustCompile(`^(?:(?:480|540|576|720|1080|2160)[pi]|4k|uhd)$`)
	umlauts         = strings.NewReplacer("ä", "ae", "ö", "oe", "ü", "ue", "ß", "ss")
	videoExts       = map[string]bool{"mkv": true, "mp4": true, "avi": true, "m4v": true, "mov": true, "ts": true, "m2ts": true}
)

// LeadingGroupEnd is where a release name starts after its leading [group] tags.
func LeadingGroupEnd(name string) int { return len(reLeadingGroups.FindString(name)) }

// nameToken is one word of a release name, folded, with where it starts and ends in the name.
type nameToken struct {
	word       string
	start, end int
}

func nameTokens(s string, off int) []nameToken {
	var out []nameToken
	for _, m := range reNameToken.FindAllStringIndex(s, -1) {
		if w := foldTitleWord(s[m[0]:m[1]]); w != "" {
			out = append(out, nameToken{w, off + m[0], off + m[1]})
		}
	}
	return out
}

// foldTitleWord is CleanMovieTitle's case and letter folding for one word: lower case,
// apostrophes dropped, umlauts spelled out (ReplaceGermanUmlauts), accents removed.
func foldTitleWord(w string) string {
	w = umlauts.Replace(strings.ToLower(reApostrophe.ReplaceAllString(w, "")))
	t := transform.Chain(norm.NFD, runes.Remove(runes.In(unicode.Mn)), norm.NFC)
	if f, _, err := transform.String(t, w); err == nil {
		w = f
	}
	return w
}

// cleanMovieTitle is CleanMovieTitle over words: joined, the articles and conjunctions of
// NormalizeRegex dropped when they are neither the first word nor the last.
func cleanMovieTitle(ts []nameToken) string {
	var b strings.Builder
	for i, t := range ts {
		switch t.word {
		case "a", "à", "an", "the", "and", "or", "of":
			if i > 0 && i < len(ts)-1 {
				continue
			}
		}
		b.WriteString(t.word)
	}
	return b.String()
}

// CleanMovieTitle is Radarr's CleanMovieTitle of a title.
func CleanMovieTitle(title string) string { return cleanMovieTitle(nameTokens(title, 0)) }

// MovieTitleEnd returns where the film's title ends in a release name, after the year when the
// name carries one, or -1 when the name is not the film's (Radarr's rule, above). titles are
// every title the film goes by; year is its release year.
func MovieTitleEnd(name string, titles []string, year int) int {
	end, _ := MovieTitleMatch(name, titles, year)
	return end
}

// MovieTitleMatch is MovieTitleEnd, and wrongYear says the name carries one of the titles
// followed by another year: Radarr's WrongYear, which its SecondaryYear (not ported) may still
// accept.
func MovieTitleMatch(name string, titles []string, year int) (end int, wrongYear bool) {
	if year <= 0 {
		return -1, false
	}
	want := map[string]bool{}
	for _, t := range titles {
		if c := CleanMovieTitle(t); c != "" {
			want[c] = true
		}
	}
	if len(want) == 0 {
		return -1, false
	}
	start := LeadingGroupEnd(name)
	toks := nameTokens(name[start:], start)
	y := strconv.Itoa(year)
	sawYear := false
	for i := 1; i < len(toks); i++ {
		w := toks[i].word
		switch {
		case reYearToken.MatchString(w):
			// "Blade.Runner.2049.2017": the title may hold a year, so every year is tried.
			sawYear = true
			if want[cleanMovieTitle(toks[:i])] {
				if w == y {
					return toks[i].end, false
				}
				wrongYear = true
			}
		case reResToken.MatchString(w):
			// The title ends before the resolution at the latest. A name with a year that was
			// not the film's is another film's.
			if !sawYear && want[cleanMovieTitle(toks[:i])] {
				return toks[i-1].end, false
			}
			return -1, wrongYear
		}
	}
	return -1, wrongYear
}

// MovieLeads reports whether a release name is the film's: its title, then its year when the
// name has one (MovieTitleEnd).
func MovieLeads(name string, titles []string, year int) bool {
	return MovieTitleEnd(name, titles, year) >= 0
}

// FilmTail is the part of a film's release name after its title: after the title and year
// when the name is the film's (MovieTitleEnd), else from the name's first year, else the name
// after its leading [group] tags. Quality and language tags are read here, so that a film
// called "Cam" is not a CAM, nor "The French Dispatch" French.
func FilmTail(name string, titles []string, year int) string {
	if end := MovieTitleEnd(name, titles, year); end >= 0 {
		return name[end:]
	}
	start := LeadingGroupEnd(name)
	toks := nameTokens(name[start:], start)
	// A name that is the title alone ("Cam", "Cam.mkv") has no tags.
	bare := toks
	if n := len(bare); n > 1 && videoExts[bare[n-1].word] {
		bare = bare[:n-1]
	}
	for _, t := range titles {
		if c := CleanMovieTitle(t); c != "" && c == cleanMovieTitle(bare) {
			return ""
		}
	}
	for i := 1; i < len(toks); i++ {
		if reYearToken.MatchString(toks[i].word) {
			return name[toks[i].start:]
		}
	}
	return name[start:]
}
