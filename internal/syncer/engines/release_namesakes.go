package engines

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"tiramisu/internal/catalog/tmdb"
)

// A show is ambiguous when TMDB lists another show of the same name, years aside (Doctor Who
// 1963, 2005 and 2023; The Office US and UK; Dark Matter 2015 and 2024): its namesakes. An
// indexer may tag every release of the name with one id, so neither the id nor the name tells
// them apart. On 2026-12-04 NZBgeek answered tvdbid=76107 (Doctor Who, 1963) S02E06 with the
// 2023 series' "Doctor.Who.S02E06.The.Interstellar.Song.Contest" and the 2005 series'
// "Doctor.Who.S02E06.The.Age.Of.Steel", all tagged 76107, and two 2025 episodes were filed as
// Doctor Who (1963) S02E06 and S02E07. Sonarr has no equivalent (it relies on scene mappings):
// this rule is ours.
//
// For an ambiguous show, a release showRef.owns accepts, by id or by name, whose show name does
// not carry the show's first-air year is checked further:
//   - its season, and its episode when it is one (the first of "S01E01-E02"), are read after
//     the show name; a release with no season number is left as before;
//   - when no namesake has that season (a pack) or that episode (TMDB's episode_count), the
//     number tells them apart ("Doctor.Who.s22e05": only the 1963 show has a season 22);
//   - otherwise it is accepted only when it names an episode title that matches this show's
//     TMDB title for the episode (episodeTitleMatch at namesakeTitleMatch or more) better than
//     every namesake's for the same numbers. A pack, or an episode without a title, is refused.
//
// A refusal, or a TMDB lookup that failed, leaves the search not Strict, as the year rule's
// does (showRef.wrongYear): the release refused may be the show's own.

// namesake is another show of the same name: its TMDB id and its seasons' episode counts.
type namesake struct {
	id      int
	seasons map[int]int
}

// namesakeCache keeps a show's namesakes for the process, by TMDB id. A failed lookup is not
// kept.
var namesakeCache sync.Map // tmdb id -> []namesake

// showNamesakes is the rule's state for one search of one show.
type showNamesakes struct {
	self     int
	siblings []namesake
	// episodes lists a season of a show (this one or a namesake), false when TMDB did not answer.
	episodes func(tmdbID, season int) ([]tmdb.Episode, bool)
	// failed: a TMDB lookup failed (the namesakes, or an episode list), so a release may have
	// been accepted or refused without the rule's evidence.
	failed  atomic.Bool
	refused atomic.Int32
	mu      sync.Mutex
	example string
}

// showNamesakes finds the show's namesakes on TMDB: one name search, then each namesake's
// details, once per process. Nil without TMDB.
func (e *TVGoEngine) showNamesakes(ctx context.Context, tmdbID int, details *tmdb.TVDetail) *showNamesakes {
	if e.tmdb == nil || tmdbID <= 0 || details == nil {
		return nil
	}
	ns := &showNamesakes{self: tmdbID}
	ns.episodes = func(id, season int) ([]tmdb.Episode, bool) {
		if season > 0 {
			n := e.seasonNumbering(ctx, id, season)
			if n == nil {
				return nil, false
			}
			return n.aired, true
		}
		eps, err := e.tmdb.TVSeasonEpisodes(ctx, id, season)
		return eps, err == nil
	}
	if v, ok := namesakeCache.Load(tmdbID); ok {
		ns.siblings = v.([]namesake)
		return ns
	}
	names := map[string]bool{}
	for _, n := range []string{details.Name, details.OriginalName} {
		if c := cleanShowTitle(n, true); c != "" {
			names[c] = true
		}
	}
	query := details.Name
	if query == "" {
		query = details.OriginalName
	}
	if query == "" {
		return ns
	}
	found, err := e.tmdb.SearchTV(ctx, query, "")
	if err != nil {
		ns.failed.Store(true)
		e.logger.Printf("    [ShowMatch] %s: TMDB namesake search failed (%v): the search is not conclusive", query, err)
		return ns
	}
	var siblings []namesake
	for _, r := range found {
		if r.ID == tmdbID || !names[cleanShowTitle(r.Name, true)] && !names[cleanShowTitle(r.OriginalName, true)] {
			continue
		}
		// TVDetails reads an error answer (401, 429) as details of nothing: a namesake with no
		// seasons, which would turn the rule off for the process.
		d, err := e.tmdb.TVDetails(ctx, r.ID)
		if err == nil && d.ID != r.ID {
			err = errors.New("TMDB answered no show")
		}
		if err != nil {
			ns.failed.Store(true)
			e.logger.Printf("    [ShowMatch] %s: TMDB details of its namesake %d failed (%v): the search is not conclusive", query, r.ID, err)
			return ns
		}
		sib := namesake{id: r.ID, seasons: map[int]int{}}
		for _, sd := range d.Seasons {
			if sd.SeasonNumber >= 0 && sd.EpisodeCount > 0 {
				sib.seasons[sd.SeasonNumber] = sd.EpisodeCount
			}
		}
		siblings = append(siblings, sib)
	}
	namesakeCache.Store(tmdbID, siblings)
	ns.siblings = siblings
	return ns
}

// inconclusive reports a search the rule refused a release in, or whose TMDB lookups failed.
func (ns *showNamesakes) inconclusive() bool {
	return ns != nil && (ns.failed.Load() || ns.refused.Load() > 0)
}

// report logs the rule's refusals of one search, one line with one example.
func (ns *showNamesakes) report(logf func(string, ...any), showName string) {
	if ns == nil || ns.refused.Load() == 0 {
		return
	}
	ns.mu.Lock()
	ex := ns.example
	ns.mu.Unlock()
	logf("    [ShowMatch] %s: %d release(s) refused as a namesake's (TMDB lists another show of this name), such as %q: the search is not conclusive",
		showName, ns.refused.Load(), ex[:min(90, len(ex))])
}

func (ns *showNamesakes) refuse(name string) bool {
	if ns.refused.Add(1) == 1 {
		ns.mu.Lock()
		ns.example = name
		ns.mu.Unlock()
	}
	return false
}

// title is TMDB's title of an episode of a show, "" when TMDB lists no such episode; false when
// TMDB did not answer.
func (ns *showNamesakes) title(id, season, ep int) (string, bool) {
	eps, ok := ns.episodes(id, season)
	if !ok {
		ns.failed.Store(true)
		return "", false
	}
	for _, e := range eps {
		if e.EpisodeNumber == ep {
			return e.Name, true
		}
	}
	return "", true
}

// accepts reports whether a release the show owns by id or name survives the rule.
func (ns *showNamesakes) accepts(name string, year int) bool {
	if ns == nil || len(ns.siblings) == 0 {
		return true
	}
	start, cuts := showNameCuts(name)
	end := len(name)
	if len(cuts) > 0 {
		end = slices.Min(cuts)
	}
	if year > 0 && slices.Contains(reShowYear.FindAllString(name[start:end], -1), strconv.Itoa(year)) {
		return true // "Doctor.Who.1963.S02E06": the show's own year names it
	}
	tail := name[end:]
	lo, hi, ep, numbered := releaseSeasonNumbers(tail)
	if !numbered {
		return true // no season to compare: as before
	}
	var rivals []int
	for _, sib := range ns.siblings {
		for season := lo; season <= hi; season++ {
			if count, ok := sib.seasons[season]; ok && (ep == 0 || ep <= count) {
				rivals = append(rivals, sib.id)
				break
			}
		}
	}
	if len(rivals) == 0 {
		return true // the number itself tells them apart
	}
	if ep == 0 {
		return ns.refuse(name) // a pack of a season a namesake has too
	}
	words := episodeTitleWords(releaseEpisodeTitle(tail))
	if len(words) == 0 {
		return ns.refuse(name)
	}
	own, ok := ns.title(ns.self, lo, ep)
	if !ok {
		return ns.refuse(name)
	}
	best := episodeTitleMatch(words, episodeTitleWords(own))
	if best < namesakeTitleMatch {
		return ns.refuse(name)
	}
	for _, id := range rivals {
		t, ok := ns.title(id, lo, ep)
		if !ok || episodeTitleMatch(words, episodeTitleWords(t)) >= best {
			return ns.refuse(name)
		}
	}
	return true
}

var (
	// reNamesakeSeason is a season named without an episode: "S02", "Season 2".
	reNamesakeSeason = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:s|season[\s._-]*)(\d{1,2})(?:[^0-9]|$)`)
	// reEpisodeMarker is an SxxEyy marker and the episodes it runs on to ("S01E01-E02").
	reEpisodeMarker = regexp.MustCompile(`(?i)s(\d{1,2})e(\d{1,4})(?:[\s._-]*e\d{1,4})*`)
	// reEpisodeTitleStop is where an episode title ends: the first resolution, source, codec or
	// release tag after it.
	reEpisodeTitleStop = regexp.MustCompile(`(?i)(?:^|[\s._\-\[(])(?:\d{3,4}[pi]|4k|uhd|sd|hdr|web[\s._-]?(?:dl|rip)|blu[\s._-]?ray|b[dr]rip|dvd(?:[\s._-]?rip)?|hdtv|pdtv|sdtv|xvid|divx|[xh][\s._]?26[45]|hevc|avc|remux|proper|repack|internal|multi|dubbed|subbed|amzn|nf|dsnp|hmax|atvp|pcok|ntsc|10bit|ddp?[\s._]?[257][\s._]?[01]|aac|dts|ac3|mkv|mp4|avi)(?:$|[\s._\-\])])`)
	// reReleaseGroup is a trailing "-GROUP".
	reReleaseGroup = regexp.MustCompile(`-[A-Za-z0-9]+$`)
)

// releaseSeasonNumbers reads the seasons (lo..hi) and the episode (0 for a pack) a release is
// numbered by, from the part of its name after the show name. numbered is false when it names
// no season.
func releaseSeasonNumbers(tail string) (lo, hi, ep int, numbered bool) {
	if span := (*TVGoEngine)(nil).extractSeasonSpan(tail); span != nil {
		return span[0], span[1], 0, true
	}
	if m := reEpisodeMarker.FindStringSubmatch(tail); m != nil {
		s, _ := strconv.Atoi(m[1])
		e, _ := strconv.Atoi(m[2])
		return s, s, e, true
	}
	if m := reNamesakeSeason.FindStringSubmatch(tail); m != nil {
		s, _ := strconv.Atoi(m[1])
		return s, s, 0, true
	}
	return 0, 0, 0, false
}

// releaseEpisodeTitle is the episode title a release names: the words between its SxxEyy marker
// and the first quality, source or resolution tag. "" when it names none.
func releaseEpisodeTitle(tail string) string {
	loc := reEpisodeMarker.FindStringIndex(tail)
	if loc == nil {
		return ""
	}
	rest := tail[loc[1]:]
	if m := reEpisodeTitleStop.FindStringIndex(rest); m != nil {
		rest = rest[:m[0]]
	} else {
		rest = reReleaseGroup.ReplaceAllString(rest, "")
	}
	return rest
}

// episodeTitleStop are words an episode title is matched without.
var episodeTitleStop = map[string]bool{"the": true, "a": true, "an": true, "of": true, "and": true, "or": true, "in": true, "on": true, "to": true}

// partNumbers are the numbers after "Part": "Part 1", "Part One", "Part II".
var partNumbers = map[string]bool{"one": true, "two": true, "three": true, "four": true, "five": true, "six": true,
	"seven": true, "eight": true, "nine": true, "ten": true, "i": true, "ii": true, "iii": true, "iv": true, "v": true,
	"vi": true, "vii": true, "viii": true, "ix": true, "x": true}

// episodeTitleWords is a title as the words it is matched by: lowercase, accents and
// punctuation dropped (normalizeShowTitle), without stop words and without "Part" and its
// number. "The Crusade (Part 1)" and "The.Crusade.Part.One" are both [crusade].
func episodeTitleWords(s string) []string {
	ws := strings.Fields(normalizeShowTitle(s))
	var out []string
	for i := 0; i < len(ws); i++ {
		w := ws[i]
		if w == "part" {
			if i+1 < len(ws) {
				if _, err := strconv.Atoi(ws[i+1]); err == nil || partNumbers[ws[i+1]] {
					i++
				}
			}
			continue
		}
		if !episodeTitleStop[w] {
			out = append(out, w)
		}
	}
	return out
}

// namesakeTitleMatch is the least episodeTitleMatch a release's episode title needs with the
// show's TMDB title: half of the TMDB title's words. "The.Interstellar.Song.Contest" against
// "The Interstellar Song Contest" is 1 (equal), against "The Crusade (Part 1)" 0; a release
// that drops or misspells one word of a two-word title ("Wish.Wrld" for "Wish World") still
// reaches it; a single shared word of a four-word title does not.
const namesakeTitleMatch = 0.5

// episodeTitleMatch is how well a release's episode title (rel) matches a TMDB title (tm), both
// as episodeTitleWords: 1 when one is the other or holds it whole, else the share of the TMDB
// title's words the release names. Counting the TMDB title's words, not the release's, keeps a
// tag left in the release's title from lowering it. An empty title matches nothing.
func episodeTitleMatch(rel, tm []string) float64 {
	if len(rel) == 0 || len(tm) == 0 {
		return 0
	}
	r, t := " "+strings.Join(rel, " ")+" ", " "+strings.Join(tm, " ")+" "
	if strings.Contains(r, t) || strings.Contains(t, r) {
		return 1
	}
	words := map[string]bool{}
	for _, w := range tm {
		words[w] = true
	}
	shared := 0
	for w := range words {
		if slices.Contains(rel, w) {
			shared++
		}
	}
	return float64(shared) / float64(len(words))
}
