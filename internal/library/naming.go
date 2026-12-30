// Package library holds the stub-file format and filename conventions shared by the
// sync engines and by the external /api/library endpoints. Both must agree: a stub
// created through the API under a different name would be a duplicate of the same
// title on disk, and a TV episode filed under a different registry key is deleted by
// the next sync as orphaned.
package library

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var (
	reHDR   = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])hdr(?:$|[^A-Za-z0-9])|hdr10\+?`)
	reDV    = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])dv(?:$|[^A-Za-z0-9])|dovi|dolby.?vision`)
	reAtmos = regexp.MustCompile(`(?i)atmos`)
	re51    = regexp.MustCompile(`(?i)5\.1|dts|ddp5|ddp|dd\+|eac3|ac3`)
	// No separator required before the word: "BDRemux" and "UHDRemux" are common
	// spellings, and requiring one dropped the tag from names that announce it.
	reRemux     = regexp.MustCompile(`(?i)remux(?:$|[^A-Za-z0-9])`)
	reTitleYear = regexp.MustCompile(`(.+?)[._\s]\(?((?:19|20)\d{2})\)?`)

	reMovieUnsafe = regexp.MustCompile(`[^a-zA-Z0-9._-]`)
	reUnderscores = regexp.MustCompile(`_+`)
	reShowUnsafe  = regexp.MustCompile(`[<>:"/\\|?*'"&]`)
	reSpaces      = regexp.MustCompile(`\s+`)
	reNonWord     = regexp.MustCompile(`[^a-z0-9]`)
	reEpSxxExx    = regexp.MustCompile(`[Ss](\d+)[ ._-]?[Ee](\d+)`) // also s04.e01
	// 1x05 or 01x01, but not a resolution or an audio layout: "1920x1080" filed a
	// batch's largest 1080p file as S1920E1080, and "AAC 2.0x2" would read as S00E02.
	// So the season is one or two digits after a separator, never after "<digit>.".
	reEpNxN = regexp.MustCompile(`(?:^|[^0-9A-Za-z.]|[^0-9]\.)(\d{1,2})x(\d{1,4})(?:[^0-9]|$)`)
	// A file holding several episodes: S01E01-E02, S01E01E02, S01E01-02, s01.e01-e02, 1x01-02.
	reEpRange = regexp.MustCompile(`(?i)s(\d+)[ ._-]?e(\d+)(?:-?e|-)(\d+)(p?)|(?:^|[^0-9a-z.]|[^0-9]\.)(\d{1,2})x(\d{1,4})-(\d+)(p?)`)
	// Season 0 in a file name (not the "0x264" of "AAC2.0x264"), or the folder of the specials.
	reSpecial    = regexp.MustCompile(`[Ss]0+[ ._-]*[Ee]\d|(?:^|\D)0+x\d{1,2}(?:\D|$)`)
	reSpecialDir = regexp.MustCompile(`(?i)^(?:specials|(?:season|s)[ ._-]?0+)$`)
)

// MovieName is everything the movie filename is built from. ReleaseTitle is the raw
// release name the quality tags are read out of; Hash is the full info hash.
type MovieName struct {
	Title        string
	ReleaseDate  string
	ReleaseTitle string
	Is4K         bool
	Hash         string
}

func SanitizeMovieName(s string) string {
	s = reMovieUnsafe.ReplaceAllString(s, "_")
	s = reUnderscores.ReplaceAllString(s, "_")
	return strings.Trim(s, "_")
}

// BuildMovieFilename returns the stub name for a movie. The trailing 8 chars are the
// tail of the info hash: that suffix is how an already-present title is recognised.
func BuildMovieFilename(n MovieName) string {
	year := ""
	if len(n.ReleaseDate) >= 4 {
		year = n.ReleaseDate[:4]
	} else if m := reTitleYear.FindStringSubmatch(n.Title); len(m) > 2 {
		year = m[2]
	}

	base := SanitizeMovieName(n.Title)
	if year != "" {
		base = fmt.Sprintf("%s_%s", base, year)
	}

	if n.Is4K {
		base += "_2160p"
	} else {
		base += "_1080p"
	}

	if reDV.MatchString(n.ReleaseTitle) {
		base += "_DV"
	} else if reHDR.MatchString(n.ReleaseTitle) {
		base += "_HDR"
	}

	if reAtmos.MatchString(n.ReleaseTitle) {
		base += "_Atmos"
	} else if re51.MatchString(n.ReleaseTitle) {
		base += "_5.1"
	}

	if reRemux.MatchString(n.ReleaseTitle) {
		base += "_REMUX"
	}

	return fmt.Sprintf("%s_%s.mkv", base, HashSuffix(n.Hash))
}

// HashSuffix is the last 8 hash chars used in movie filenames.
func HashSuffix(hash string) string {
	if len(hash) <= 8 {
		return hash
	}
	return hash[len(hash)-8:]
}

// HashPrefix is the first 8 hash chars used in episode filenames.
func HashPrefix(hash string) string {
	if len(hash) <= 8 {
		return hash
	}
	return hash[:8]
}

// SanitizeShowName turns a show name into one safe directory component. Titles reach
// here from HTTP requests, so a name made of dots must not survive as "." or "..".
func SanitizeShowName(name string) string {
	clean := reShowUnsafe.ReplaceAllString(name, "")
	clean = reSpaces.ReplaceAllString(clean, "_")
	clean = reUnderscores.ReplaceAllString(clean, "_")
	clean = strings.Trim(clean, "_")
	clean = strings.TrimLeft(clean, ".")
	if clean == "" {
		return "untitled"
	}
	return clean
}

func ShowFolderName(showName, firstAirDate string) string {
	clean := SanitizeShowName(showName)
	if len(firstAirDate) >= 4 {
		return fmt.Sprintf("%s (%s)", clean, firstAirDate[:4])
	}
	return clean
}

func EpisodeFilename(show string, season, episode int, hash8 string) string {
	return EpisodeRangeFilename(show, season, episode, episode, hash8)
}

// EpisodeRangeFilename names the stub of a file holding episodes first to last.
// Jellyfin reads "S01E01-E02" as one item spanning both, so a two-part pilot
// released as one file shows as both parts instead of leaving part 2 a hole that
// the gap fill files with the same pilot again.
func EpisodeRangeFilename(show string, season, first, last int, hash8 string) string {
	ep := fmt.Sprintf("S%02dE%02d", season, first)
	if last > first {
		ep += fmt.Sprintf("-E%02d", last)
	}
	return fmt.Sprintf("%s_%s_%s.mkv", SanitizeShowName(show), ep, hash8)
}

// ShowDir is the show's folder under root. A folder that differs only in case is
// reused: TMDB names the show "One Piece" where the migration filed "ONE PIECE", and on
// a case-sensitive disk a second folder is a second series in Jellyfin.
func ShowDir(root, showName, firstAirDate string) string {
	name := ShowFolderName(showName, firstAirDate)
	found := name
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if e.Name() == name {
			return filepath.Join(root, name)
		}
		if e.IsDir() && strings.EqualFold(e.Name(), name) {
			found = e.Name()
		}
	}
	return filepath.Join(root, found)
}

// ShowKey is the show half of an episode's registry key: the show folder's name,
// lowercased, with everything but letters and digits removed. The folder carries the
// year, so a remake is not the original: keyed on the title alone, ONE PIECE (2023) and
// ONE PIECE (1999) shared "onepiece_s01e01", and filing either deleted the other's.
func ShowKey(show, firstAirDate string) string {
	return reNonWord.ReplaceAllString(strings.ToLower(ShowFolderName(show, firstAirDate)), "")
}

// EpisodeKey is the TV registry key. The sync deletes every stub under the TV dir whose
// path is not registered, so an API-created episode must use this exact form. metadb
// rebuilds the same form from a stub's folder when it migrates older keys.
func EpisodeKey(show, firstAirDate string, season, episode int) string {
	return fmt.Sprintf("%s_s%02de%02d", ShowKey(show, firstAirDate), season, episode)
}

// ParseSeasonEpisode reads S01E05 (also s01.e05) or 1x05 out of a filename, returning 0,0 when the
// name carries neither.
func ParseSeasonEpisode(filename string) (int, int) {
	for _, re := range []*regexp.Regexp{reEpSxxExx, reEpNxN} {
		if m := re.FindStringSubmatch(filename); len(m) >= 3 {
			season, _ := strconv.Atoi(m[1])
			episode, _ := strconv.Atoi(m[2])
			return season, episode
		}
	}
	return 0, 0
}

// ParseEpisodeRange reads the episodes a filename holds: first and last are equal
// for one episode, and last is past first for "S01E01-E02". An end more than four
// past the start is not a range ("S01E01-1080p").
func ParseEpisodeRange(filename string) (season, first, last int) {
	season, first = ParseSeasonEpisode(filename)
	last = first
	if m := reEpRange.FindStringSubmatch(filename); m != nil {
		g := m[1:5]
		if m[1] == "" {
			g = m[5:9]
		}
		s, _ := strconv.Atoi(g[0])
		f, _ := strconv.Atoi(g[1])
		l, _ := strconv.Atoi(g[2])
		if s == season && f == first && g[3] == "" && l > f && l <= f+4 {
			last = l
		}
	}
	return season, first, last
}

// PackEpisode is the episode a pack's file names; season 0 is a special. Not ok when it names
// none, or only looks like season 0 ("AAC2.0x264").
func PackEpisode(path string) (season, episode int, ok bool) {
	name := filepath.Base(path)
	season, episode = ParseSeasonEpisode(name)
	return season, episode, episode > 0 && (season > 0 || reSpecial.MatchString(name))
}

// isSpecial reports a file of season 0, by its name or its folder, as opposed to one that names
// no season. A name with a regular season and episode wins over the folder.
func isSpecial(path string) bool {
	name := filepath.Base(path)
	if season, episode := ParseSeasonEpisode(name); season > 0 && episode > 0 {
		return false
	}
	return reSpecial.MatchString(name) || reSpecialDir.MatchString(filepath.Base(filepath.Dir(path)))
}

func IsVideoFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mkv", ".mp4", ".avi", ".mov", ".m4v":
		return true
	}
	return false
}

// reExtrasDir matches a directory of bonus material. Packs keep podcasts and
// featurettes there under names such as "S00E40 - Inside the Episode", which
// parse as episodes.
var reExtrasDir = regexp.MustCompile(`(?i)(^|/)(specials?|extras?|featurettes?|bonus|behind[ ._-]the[ ._-]scenes|deleted[ ._-]scenes|interviews?|trailers?|samples?)(/|$)`)

// IsExtrasPath reports whether a torrent file sits in a bonus-material directory.
func IsExtrasPath(path string) bool {
	return reExtrasDir.MatchString(filepath.ToSlash(filepath.Dir(path)))
}

var (
	reApostrophe = regexp.MustCompile(`['’]`)
	reNotAlnum   = regexp.MustCompile(`[^\p{L}\p{N}]+`)
	reYear       = regexp.MustCompile(`^(19|20)\d{2}$`)
)

// MovieFile picks the file that holds a movie in a torrent's file list, or returns
// nil when the list does not show which one it is. A torrent can be a pack of
// films, and filing a pack's largest file filed 13 movies as other films from their
// packs: Interstellar played a film from "Imdb top 263 movies".
//
// Samples, trailers and bonus folders are never the feature. Of the rest, the file
// named for the movie wins; with no such file, a torrent holding one feature is that
// feature, and one large file beside small ones counts as one feature.
func MovieFile(files []FileStat, title string, year int) *FileStat {
	var features, named []*FileStat
	for i := range files {
		f := &files[i]
		base := filepath.Base(f.Path)
		if !IsVideoFile(f.Path) || IsExtrasPath(f.Path) || junkFor(base, title) {
			continue
		}
		features = append(features, f)
		if namesMovie(base, title, year) || MovieLeads(base, []string{title}, year) {
			named = append(named, f)
		}
	}
	if len(named) > 0 {
		return onlyFeature(named)
	}
	return onlyFeature(features)
}

// junkFor reports whether a file name marks a sample or bonus video of the movie. A junk
// word the title carries is not one, as many times as the title carries it: the feature
// "ET.The.Extra-Terrestrial.1982.mkv" was dropped as an extra, and its torrent refused.
// "ET.The.Extra-Terrestrial.1982.Extra.mkv" and "...1982-sample.mkv" stay junk.
func junkFor(name, title string) bool {
	inTitle := map[string]int{}
	for _, w := range reJunk.FindAllString(title, -1) {
		inTitle[strings.Join(words(w), " ")]++
	}
	for _, w := range reJunk.FindAllString(name, -1) {
		k := strings.Join(words(w), " ")
		if inTitle[k] == 0 {
			return true
		}
		inTitle[k]--
	}
	return false
}

// onlyFeature returns the one file, or the largest when every other file is under
// 1 GiB and a fifth of its size. Anything else is several films.
func onlyFeature(files []*FileStat) *FileStat {
	if len(files) == 0 {
		return nil
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Length > files[j].Length })
	for _, f := range files[1:] {
		if f.Length >= 1<<30 || f.Length*5 >= files[0].Length {
			return nil
		}
	}
	return files[0]
}

// namesMovie reports whether a file name carries the title, either as words or with
// the separators squeezed out ("Spiderman 3" for "Spider-Man 3"), and no year but the
// movie's: "The Dark Knight Rises (2012)" also carries the words of The Dark Knight.
func namesMovie(name, title string, year int) bool {
	nameWords := words(strings.TrimSuffix(name, filepath.Ext(name)))
	titleWords := words(title)
	if len(titleWords) == 0 {
		return false
	}
	if year > 0 {
		for _, w := range nameWords {
			if reYear.MatchString(w) && w != strconv.Itoa(year) {
				return false
			}
		}
	}
	have := map[string]bool{}
	for _, w := range nameWords {
		have[w] = true
	}
	all := true
	for _, w := range titleWords {
		all = all && have[w]
	}
	// Squeezing a short title matches inside unrelated words: "up" is in "1080p.bluray.x264-SUPERB".
	squeezed := strings.Join(titleWords, "")
	return all || (len(squeezed) >= 8 && strings.Contains(strings.Join(nameWords, ""), squeezed))
}

// words lowercases s and splits it on anything but letters and digits, dropping
// apostrophes first so that "World's" and "Worlds" agree.
func words(s string) []string {
	var out []string
	for _, w := range reNotAlnum.Split(reApostrophe.ReplaceAllString(strings.ToLower(s), ""), -1) {
		if w != "" {
			out = append(out, w)
		}
	}
	return out
}

// StubChanged is called with the path of every stub or stub directory written or
// removed, so the media server can refresh just that folder. WriteStub calls it; the
// removals call it from main, where they go through the FUSE layer's invalidation.
// main sets it before anything writes a stub.
var StubChanged = func(path string) {}

// WriteStub writes the virtual .mkv: a small JSON file the FUSE layer exposes at the
// declared size.
func WriteStub(path, streamURL string, size int64, magnet, imdbID string) error {
	data, err := json.Marshal(map[string]interface{}{
		"url":    streamURL,
		"size":   size,
		"magnet": magnet,
		"imdb":   imdbID,
	})
	if err != nil {
		return err
	}
	if err := mkdirAllOwned(filepath.Dir(path)); err != nil {
		return err
	}
	return WriteStubData(path, data)
}

// WriteStubData writes a stub only when its content changes, through a rename. The stub's mtime
// is the virtual file's mtime: rewriting identical content made Plex re-analyse the file, and an
// in-place write let a concurrent lookup read truncated JSON and answer ENOENT. A written stub
// takes the configured owner and is reported through StubChanged.
func WriteStubData(path string, data []byte) error {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return nil
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp") // one per writer
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmp, 0644)
	}
	if werr != nil {
		os.Remove(tmp)
		return werr
	}
	chownPath(tmp)
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	StubChanged(path)
	notifyStub(path)
	return nil
}

// DuplicateStub returns another stub under root that already serves the same torrent file as
// streamURL (same link and index). Two names for one torrent file share one FUSE inode, so the
// second name inherits the first one's path for playback state, webhooks and removal. Episode
// names end with the hash's first 8 characters, so only those stubs are read.
func DuplicateStub(root, path, streamURL string) (string, bool) {
	link, idx, ok := stubTarget(streamURL)
	if !ok || len(link) < 8 {
		return "", false
	}
	h8 := strings.ToLower(link[:8])
	for _, pat := range []string{"*_" + h8 + ".mkv", "*/*_" + h8 + ".mkv", "*/*/*_" + h8 + ".mkv"} {
		matches, _ := filepath.Glob(filepath.Join(root, pat))
		for _, m := range matches {
			if m == path {
				continue
			}
			data, err := os.ReadFile(m)
			if err != nil {
				continue
			}
			var st struct {
				URL string `json:"url"`
			}
			if json.Unmarshal(data, &st) != nil {
				continue
			}
			if l, i, ok := stubTarget(st.URL); ok && strings.EqualFold(l, link) && i == idx {
				return m, true
			}
		}
	}
	return "", false
}

func stubTarget(streamURL string) (link string, index int, ok bool) {
	u, err := url.Parse(streamURL)
	if err != nil {
		return "", 0, false
	}
	q := u.Query()
	link = q.Get("link")
	index, err = strconv.Atoi(q.Get("index"))
	return link, index, link != "" && err == nil
}
