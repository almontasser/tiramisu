package engines

import (
	"context"
	"regexp"
	"strings"
	"time"
	"unicode"

	"tiramisu/internal/library"

	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"
)

// reShowMarker finds where the show name ends and the season/episode part begins.
// Scene naming always puts the show first, so everything before the marker is the
// name the release claims to be.
var reShowMarker = regexp.MustCompile(`(?i)[\s._\-\[]s\d{1,2}\s*e?\d{0,3}\b|\bs\d{1,2}e\d{1,3}\b|\b\d{1,2}x\d{2}\b|\be\d{2,3}\b`)

var reShowYear = regexp.MustCompile(`\b(19|20)\d{2}\b`)

// normalizeShowTitle folds a title down to what two spellings of the same show
// have in common: accents, punctuation and separators all disappear. Apostrophes
// are dropped rather than turned into separators, since TMDB writes "It's All Good"
// where a release writes "Its All Good"; splitting the word made them disagree.
func normalizeShowTitle(s string) string {
	t := transform.Chain(norm.NFKD, runes.Remove(runes.In(unicode.Mn)), norm.NFC)
	if folded, _, err := transform.String(t, s); err == nil {
		s = folded
	}
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		case isApostrophe(r):
			// dropped, not separated
		default:
			b.WriteRune(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func isApostrophe(r rune) bool {
	switch r {
	case '\'', '\u2019', '\u02bc', '`', '\u00b4':
		return true
	}
	return false
}

// showPrefixFromFilename returns the show name a file claims to belong to, or ""
// when the name carries no usable prefix (a bare "E01.mkv" inside a pack).
func showPrefixFromFilename(filename string) string {
	if i := strings.LastIndexByte(filename, '/'); i >= 0 {
		filename = filename[i+1:]
	}
	if m := reShowMarker.FindStringIndex(filename); m != nil {
		filename = filename[:m[0]]
	}
	filename = reShowYear.ReplaceAllString(filename, " ")
	return normalizeShowTitle(filename)
}

// titlesMatch accepts a prefix that equals a known title or extends it with more
// words: "lucky 2026 extended" still names Lucky, "one day" does not name Day One.
// Word boundaries also disagree across an elision ("L'importante" vs "L.importante"),
// so equality is additionally checked with every space removed — equality only, since
// prefix rules on a squashed string would let "the bear" match "the bears".
func titlesMatch(prefix, known string) bool {
	if prefix == "" || known == "" {
		return false
	}
	if prefix == known ||
		strings.HasPrefix(prefix, known+" ") ||
		strings.HasPrefix(known, prefix+" ") {
		return true
	}
	return squashSpaces(prefix) == squashSpaces(known)
}

func squashSpaces(s string) string { return strings.ReplaceAll(s, " ", "") }

// reAnimeEpisodeNumber is the anime episode number of reShowTitleStop alone ("Show - 05"):
// the rest of that pattern (resolution, "Complete", "Season") names no episode.
var reAnimeEpisodeNumber = regexp.MustCompile(`[\s._]+-[\s._]*\d{1,4}\b`)

// fileNamesEpisode reports whether a file's own name carries an episode marker the
// parsers read: SxxEyy, 1x02, an anime episode number or an air date. Only such a name
// says which show the file is; "unpack.mkv" or "<hash>.eztv.re.mkv" says nothing, and
// the release name (checked by showRef.owns) stands for it. Sonarr does the same on
// import: a file name that does not parse falls back to the release or folder name
// (AggregateEpisodes.GetBestEpisodeInfo), and MatchesFolderSpecification accepts a file
// with no parsed info ("No file ParsedEpisodeInfo, skipping check"). The folder is not
// read here: it is the release name, already checked.
func fileNamesEpisode(path string) bool {
	name := path
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	if reShowMarker.MatchString(name) || reAnimeEpisodeNumber.MatchString(name) {
		return true
	}
	if _, ep := library.ParseSeasonEpisode(name); ep > 0 {
		return true
	}
	if m := reTVAirDate.FindStringSubmatch(name); m != nil {
		if _, err := time.Parse("2006-01-02", m[1]+"-"+m[2]+"-"+m[3]); err == nil {
			return true
		}
	}
	return false
}

// showEvidence returns the prefix of the first file that is evidence about the show
// (fileNamesEpisode and a non-empty prefix), "" when none is.
func showEvidence(filenames []string) string {
	for _, f := range filenames {
		if !fileNamesEpisode(f) {
			continue
		}
		if p := showPrefixFromFilename(f); p != "" {
			return p
		}
	}
	return ""
}

// filesMatchShow reports whether a torrent's real contents belong to the show we
// asked for. Release titles are written by whoever uploaded them; the files
// inside are what ends up in the library, so those are what we check.
// Only a file whose name carries an episode marker (fileNamesEpisode) and a show
// prefix is evidence; a torrent with none is accepted rather than rejected on absent
// evidence, and its release name decides.
func filesMatchShow(filenames []string, knownTitles []string) (matched, decidable bool) {
	var normKnown []string
	for _, k := range knownTitles {
		if n := normalizeShowTitle(k); n != "" {
			normKnown = append(normKnown, n)
		}
	}
	if len(normKnown) == 0 {
		return true, false
	}

	for _, f := range filenames {
		if !fileNamesEpisode(f) {
			continue
		}
		prefix := showPrefixFromFilename(f)
		if prefix == "" {
			continue
		}
		decidable = true
		for _, k := range normKnown {
			if titlesMatch(prefix, k) {
				return true, true
			}
		}
	}
	return !decidable, decidable
}

// releaseTitleNamesShow reports whether a release title may be the show's: one of the known
// titles is among its words, or the title does not say which show it is.
func releaseTitleNamesShow(title string, knownTitles []string) bool {
	cut := releaseNameEnd(title)
	if cut < 0 {
		return true
	}
	// "&" and "and" are the same word here, which normalizeShowTitle does not know.
	norm := func(s string) string { return normalizeShowTitle(strings.ReplaceAll(s, "&", " and ")) }
	raw := firstLine(title)[:cut]
	name := norm(raw) // with its year: some shows are named after one
	bare := norm(reShowYear.ReplaceAllString(raw, " "))
	if bare == "" {
		return true
	}
	named := false
	for _, k := range knownTitles {
		known := norm(k)
		if known == "" {
			continue
		}
		named = true
		if titlesMatch(bare, known) || titlesMatch(name, known) || hasWordRun(bare, known) || hasWordRun(name, known) {
			return true
		}
	}
	return !named
}

// hasWordRun reports consecutive words of name that spell known, whatever the spaces:
// "group dandadan" holds "dan da dan", "the bears" does not hold "the bear".
func hasWordRun(name, known string) bool {
	words, want := strings.Fields(name), squashSpaces(known)
	for i := range words {
		run := ""
		for _, w := range words[i:] {
			if run += w; len(run) >= len(want) {
				break
			}
		}
		if run == want {
			return true
		}
	}
	return false
}

// releaseBelongsToShow is the sync's check on a torrent: its file names decide, and when
// they carry no show ("S01E09 Title.mkv") the release title does.
func (e *TVGoEngine) releaseBelongsToShow(ctx context.Context, files []FileStat, knownTitles []string, showName, releaseTitle string) bool {
	names := make([]string, 0, len(files))
	for _, f := range files {
		names = append(names, f.Path)
	}
	if _, decidable := filesMatchShow(names, knownTitles); !decidable && !releaseTitleNamesShow(releaseTitle, knownTitles) {
		e.logger.Printf("    [ShowMatch] %s: files name no show and the release is another's — %s",
			showName, firstLine(releaseTitle))
		return !tvShowMatchEnforce
	}
	return e.contentsBelongToShow(ctx, files, knownTitles, showName, releaseTitle)
}
