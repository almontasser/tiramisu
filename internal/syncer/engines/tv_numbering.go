package engines

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/library"
)

// seasonNumbers is TMDB's numbering of one season: the numbers it files episodes under and
// their air dates. absolute: TMDB numbers the season past its own count (ONE PIECE S23 runs
// 1157 on, Detective Conan S01 1 to 1221), so a release numbered from 1 is another episode.
type seasonNumbers struct {
	numbers  map[int]bool
	byDate   map[string]int // air date (2006-01-02) -> episode
	aired    []tmdb.Episode
	absolute bool
}

// accepts reports whether a release's episode number names an episode of the season: one of
// TMDB's numbers. In an absolute season those are all past the relative count, so S23E07 is
// refused and S23E1157 taken (design Q3).
func (n *seasonNumbers) accepts(ep int) bool { return n != nil && n.numbers[ep] }

// every reports whether have holds for each episode of the season: TMDB's own numbers when it
// numbers the season absolutely, else 1 to count.
func (n *seasonNumbers) every(count int, have func(ep int) bool) bool {
	if n == nil || !n.absolute {
		return everyEpisode(count, have)
	}
	for ep := range n.numbers {
		if !have(ep) {
			return false
		}
	}
	return true
}

// acceptsAired is accepts for an episode that has aired: in a relative season within aired, the
// count of aired episodes; in any season not dated after now by TMDB.
func (n *seasonNumbers) acceptsAired(ep, aired int, now time.Time) bool {
	if !n.accepts(ep) || (!n.absolute && ep > aired) {
		return false
	}
	for _, a := range n.aired {
		if a.EpisodeNumber == ep && a.AirDate != "" {
			d, err := time.Parse("2006-01-02", a.AirDate)
			return err != nil || !d.After(now)
		}
	}
	return true
}

// seasonNumbering fetches and caches TMDB's numbering of a season; nil when TMDB cannot say.
func (e *TVGoEngine) seasonNumbering(ctx context.Context, tmdbID, season int) *seasonNumbers {
	if e.tmdb == nil || tmdbID == 0 || season <= 0 {
		return nil
	}
	key := [2]int{tmdbID, season}
	e.numbersMu.Lock()
	if n, ok := e.numbers[key]; ok {
		e.numbersMu.Unlock()
		return n
	}
	e.numbersMu.Unlock()
	eps, err := e.tmdb.TVSeasonEpisodes(ctx, tmdbID, season)
	var n *seasonNumbers
	if err != nil {
		e.logger.Printf("    [Numbering] TMDB season %d of %d unavailable: %v", season, tmdbID, err)
	} else {
		n = newSeasonNumbers(eps)
	}
	e.numbersMu.Lock()
	if e.numbers == nil {
		e.numbers = map[[2]int]*seasonNumbers{}
	}
	if err == nil {
		e.numbers[key] = n
	}
	e.numbersMu.Unlock()
	return n
}

// resetNumbering forgets the TMDB numberings and release files read: once per run, so a run
// sees TMDB's and the library's current state.
func (e *TVGoEngine) resetNumbering() {
	e.numbersMu.Lock()
	e.numbers, e.sourceFiles = nil, nil
	e.numbersMu.Unlock()
	e.otherShows = nil
}

func newSeasonNumbers(eps []tmdb.Episode) *seasonNumbers {
	n := &seasonNumbers{numbers: map[int]bool{}, byDate: map[string]int{}, aired: eps}
	for _, ep := range eps {
		if ep.EpisodeNumber <= 0 {
			continue
		}
		n.numbers[ep.EpisodeNumber] = true
		if ep.AirDate != "" {
			n.byDate[ep.AirDate] = ep.EpisodeNumber
		}
		n.absolute = n.absolute || ep.EpisodeNumber > len(eps)
	}
	return n
}

// reTVAirDate reads the air date a daily show's release is named by: "WWE.NXT.2026.11.17".
var reTVAirDate = regexp.MustCompile(`(?:^|[^0-9])((?:19|20)\d{2})[ ._-](\d{2})[ ._-](\d{2})(?:[^0-9]|$)`)

// releaseAirDate is the air date a release without SxxEyy is named by, "" when none.
func releaseAirDate(title string) string {
	first := firstLine(title)
	if reTVEpNum.MatchString(first) {
		return ""
	}
	m := reTVAirDate.FindStringSubmatch(first)
	if m == nil {
		return ""
	}
	d := m[1] + "-" + m[2] + "-" + m[3]
	if _, err := time.Parse("2006-01-02", d); err != nil {
		return ""
	}
	return d
}

// numberingSuspect reports a season whose numbering must be read from TMDB before a release is
// accepted in it: a release or a registry row numbered past TMDB's count, or TMDB's own last or
// next episode numbered so.
func numberingSuspect(details *tmdb.TVDetail, season int) bool {
	if details == nil {
		return false
	}
	count := seasonCount(details, season)
	if n := details.NextEpisodeToAir; n != nil && n.SeasonNumber == season && n.EpisodeNumber > count {
		return true
	}
	if l := details.LastEpisodeToAir; l != nil && l.SeasonNumber == season && l.EpisodeNumber > count {
		return true
	}
	return false
}

// seasonCount is TMDB's episode count of a season, 0 when it lists none.
// tmdbSeasons is the set of season numbers TMDB lists for a show, specials included; nil when
// TMDB lists none, so nothing is refused for want of a list.
func tmdbSeasons(details *tmdb.TVDetail) map[int]bool {
	if details == nil || len(details.Seasons) == 0 {
		return nil
	}
	set := make(map[int]bool, len(details.Seasons))
	for _, s := range details.Seasons {
		set[s.SeasonNumber] = true
	}
	return set
}

// tmdbSeason reports a season TMDB lists for the show being searched, or any season when the
// list is unknown.
func (e *TVGoEngine) tmdbSeason(season int) bool {
	return e.showSeasons == nil || e.showSeasons[season]
}

func seasonCount(details *tmdb.TVDetail, season int) int {
	if details == nil {
		return 0
	}
	for _, s := range details.Seasons {
		if s.SeasonNumber == season {
			return s.EpisodeCount
		}
	}
	return 0
}

// registryPastCount reports a season whose registry holds an episode numbered past count: the
// season is numbered absolutely somewhere, by TMDB or by the rows (getCompleteSeasons' old
// signal).
func (e *TVGoEngine) registryPastCount(showKey string, season, count int) bool {
	if count <= 0 {
		return false
	}
	prefix := fmt.Sprintf("%s_s%02de", showKey, season)
	for key := range e.registry {
		if strings.HasPrefix(key, prefix) {
			if ep, err := strconv.Atoi(key[len(prefix):]); err == nil && ep > count {
				return true
			}
		}
	}
	return false
}

// mapAirDate numbers a release named by air date with the TMDB episode of that date, among the
// searched seasons, the latest first. A Usenet one must have aired after the show's last
// Usenet search (usenetDatedAfter): no backfill. False when none matches.
func (e *TVGoEngine) mapAirDate(c *TVStream, start, end int, nb tvNumbering) bool {
	if nb.numbering == nil {
		return false
	}
	for s := end; s >= start; s-- {
		n, done := e.showNumbers[s]
		if !done {
			n = nb.numbering(s)
			e.showNumbers[s] = n
		}
		if ep, ok := n.episodeOn(c.AirDate); ok {
			e.datedSeen = true // the show's releases are named by date: a daily show
			if c.Source == "usenet" && !airedSince(c.AirDate, e.usenetDatedAfter) {
				return false
			}
			c.Season, c.EpisodeNum = s, ep
			return true
		}
	}
	return false
}

// airedSince reports an air date on or after the day of since; never for a zero since.
func airedSince(day string, since time.Time) bool {
	d, err := time.Parse("2006-01-02", day)
	if err != nil || since.IsZero() {
		return false
	}
	return !d.Before(since.UTC().Truncate(24 * time.Hour))
}

// episodeOn is the episode TMDB dates on day, false when none.
func (n *seasonNumbers) episodeOn(day string) (int, bool) {
	if n == nil {
		return 0, false
	}
	ep, ok := n.byDate[day]
	return ep, ok
}

// refileSeasons holds, per show folder, the seasons the sync leaves for a hand re-file and why:
// their incumbents disagree with TMDB's numbering or carry none (owner decision 3, no learned
// offsets). The Library page's series drawer lists them (RefileSeasons). Kept in memory: every
// run that looks at a season sets or clears it again.
var refileSeasons = struct {
	sync.Mutex
	m map[string]map[int]string // folder name -> season -> reason
}{m: map[string]map[int]string{}}

// RefileSeasons returns the seasons of a show folder that the TV sync leaves for a hand
// re-file, with the reason for each.
func RefileSeasons(folder string) map[int]string {
	refileSeasons.Lock()
	defer refileSeasons.Unlock()
	out := make(map[int]string, len(refileSeasons.m[folder]))
	for s, why := range refileSeasons.m[folder] {
		out[s] = why
	}
	return out
}

// noteRefile records a season's verdict: why it is left for a hand re-file, "" to clear it.
func noteRefile(folder string, season int, why string) {
	refileSeasons.Lock()
	defer refileSeasons.Unlock()
	if why == "" {
		delete(refileSeasons.m[folder], season)
		if len(refileSeasons.m[folder]) == 0 {
			delete(refileSeasons.m, folder)
		}
		return
	}
	if refileSeasons.m[folder] == nil {
		refileSeasons.m[folder] = map[int]string{}
	}
	refileSeasons.m[folder][season] = why
}

// seasonNumberingDiffers reports why the incumbents of a season cannot be trusted to number
// the missing episodes, "" when they can: a row whose own file name carries another number
// than its key, or none, or a key TMDB does not list (nums, when known). Such a season gets
// no automatic filing: two numberings are in use, and one group's S04E03 is another's S04E04
// (design Q3). A row whose release cannot be read says nothing.
func (e *TVGoEngine) seasonNumberingDiffers(showKey string, season int, nums *seasonNumbers) string {
	if e.releaseFiles == nil && nums == nil {
		return ""
	}
	prefix := fmt.Sprintf("%s_s%02de", showKey, season)
	var keys []string
	for key := range e.registry {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		ep, err := strconv.Atoi(key[len(prefix):])
		if err != nil {
			continue
		}
		if nums != nil && !nums.accepts(ep) {
			return fmt.Sprintf("S%02dE%02d is not one of TMDB's episode numbers", season, ep)
		}
		s, n, day, known := e.sourceNumber(e.registry[key].FilePath)
		switch {
		case !known:
		case day != "":
			// A daily show's file is named by air date: it agrees unless TMDB dates another
			// episode that day.
			if got, ok := nums.episodeOn(day); ok && got != ep {
				return fmt.Sprintf("S%02dE%02d's file is dated %s, TMDB's S%02dE%02d", season, ep, day, season, got)
			}
		case n == 0:
			return fmt.Sprintf("S%02dE%02d's file carries no episode number", season, ep)
		case s != season || n != ep:
			return fmt.Sprintf("S%02dE%02d's file is numbered S%02dE%02d", season, ep, s, n)
		}
	}
	return ""
}

// sourceNumber is the season and episode a stub's file carries in its own name (P13b's
// source_se): SxxEyy or 1x05, else a fan-sub " - NN" read as an episode of the key's season,
// else the air date of a daily show's file (day). A file named neither way in a release of one
// video is read by the release's name, as the single-episode add took it. n is 0 and day ""
// for a name with no number; known is false when the release cannot be read.
func (e *TVGoEngine) sourceNumber(stubPath string) (season, n int, day string, known bool) {
	if e.releaseFiles == nil {
		return 0, 0, "", false
	}
	hash, index := stubTarget(stubPath)
	if hash == "" {
		return 0, 0, "", false
	}
	rel := e.cachedRelease(hash)
	videos := 0
	for _, f := range rel.files {
		if library.IsVideoFile(f.Path) {
			videos++
		}
	}
	for _, f := range rel.files {
		if f.ID != index {
			continue
		}
		names := []string{filepath.Base(f.Path)}
		if videos == 1 && rel.name != "" {
			names = append(names, rel.name)
		}
		for _, name := range names {
			if s, ep := library.ParseSeasonEpisode(name); s > 0 && ep > 0 {
				return s, ep, "", true
			}
			if ep, ok := library.BatchEpisodeNumber(name); ok {
				return seasonFromStubDir(stubPath), ep, "", true
			}
			if d := releaseAirDate(name); d != "" {
				return 0, 0, d, true
			}
		}
		return 0, 0, "", true
	}
	return 0, 0, "", false
}

// cachedRelease reads a release's name and files once a run; the caller checked releaseFiles.
func (e *TVGoEngine) cachedRelease(hash string) releaseFilesOf {
	e.numbersMu.Lock()
	rel, cached := e.sourceFiles[hash]
	e.numbersMu.Unlock()
	if cached {
		return rel
	}
	name, files, ok := e.releaseFiles(hash)
	if !ok {
		files = nil
	}
	rel = releaseFilesOf{name: name, files: files}
	e.numbersMu.Lock()
	if e.sourceFiles == nil {
		e.sourceFiles = map[string]releaseFilesOf{}
	}
	e.sourceFiles[hash] = rel
	e.numbersMu.Unlock()
	return rel
}

// releaseFilesOf is a release's own name and files, as releaseFiles reads them.
type releaseFilesOf struct {
	name  string
	files []FileStat
}

// seasonFromStubDir reads the season out of a stub's Season.NN folder.
func seasonFromStubDir(path string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(filepath.Base(filepath.Dir(path)), "Season."))
	return n
}

// stubTarget reads the release a stub points at: link=<hash> and index=<n> of its URL.
func stubTarget(path string) (hash string, index int) {
	url := readStubURL(path)
	if m := reTVHashURL.FindStringSubmatch(url); len(m) > 1 {
		hash = strings.ToLower(m[1])
	}
	if m := reStubIndex.FindStringSubmatch(url); len(m) > 1 {
		index, _ = strconv.Atoi(m[1])
	}
	return hash, index
}

var reStubIndex = regexp.MustCompile(`[?&]index=(\d+)`)

// readStubURL returns the stream URL a stub holds, "" when it cannot be read.
func readStubURL(path string) string {
	data, err := os.ReadFile(path)
	if err != nil || len(data) > 10240 {
		return ""
	}
	var obj struct {
		URL string `json:"url"`
	}
	if json.Unmarshal(data, &obj) != nil {
		return ""
	}
	return obj.URL
}

// dailyState is what the TV sync keeps per daily (date-numbered) show: that it is one, and when
// its Usenet search last answered. Only the episodes aired since are searched on Usenet: no
// backfill (design Q6, owner decision 6).
type dailyState struct {
	Dated bool      `json:"dated,omitempty"`
	Last  time.Time `json:"last,omitzero"`
}

// dailyKeep is how long the state is read back: the state DB's upstream cache drops rows
// after 7 days, and a show not searched for that long starts again with no backfill.
const dailyKeep = 7 * 24 * time.Hour

func dailyKey(tmdbID int) string { return "tv_daily:" + strconv.Itoa(tmdbID) }

func (e *TVGoEngine) loadDaily(tmdbID int) dailyState {
	var st dailyState
	if e.db != nil {
		if b, ok := e.db.CacheGet(dailyKey(tmdbID), dailyKeep); ok {
			_ = json.Unmarshal(b, &st)
		}
		return st
	}
	e.numbersMu.Lock()
	defer e.numbersMu.Unlock()
	return e.daily[tmdbID]
}

func (e *TVGoEngine) saveDaily(tmdbID int, st dailyState) {
	if e.db != nil {
		if b, err := json.Marshal(st); err == nil {
			e.db.CachePut(dailyKey(tmdbID), b)
		}
		return
	}
	e.numbersMu.Lock()
	defer e.numbersMu.Unlock()
	if e.daily == nil {
		e.daily = map[int]dailyState{}
	}
	e.daily[tmdbID] = st
}

// dailyShowType reports a TMDB show type whose episodes are named by air date.
func dailyShowType(t string) bool { return t == "Talk Show" || t == "News" }

// usenetGateFor decides what of a show's search may reach the Usenet indexers (P12 item 1).
// None when Usenet is off for the show (usenet.tv or usenet.anime, prowlarr.usenet). A daily
// show gets the episodes aired since its last Usenet search, none on the first one (no
// backfill, owner decision 6); any other show the seasons with absent episodes (fewer rows
// than aired, a dead one counting as absent) or episodes the health job marks unhealthy, and
// every season a health job search asks for (its replacements and upgrades). The daily state
// comes back for recordDaily; nil for a show Usenet is off for.
func (e *TVGoEngine) usenetGateFor(ctx context.Context, show tmdb.TVShow, details *tmdb.TVDetail, showKey string, start, end int, skip map[int]bool) (usenetGate, *dailyState) {
	if e.usenet == nil || !e.prowlarr.UsenetOn() || !e.usenet(e.isAnimeShow(show)) {
		return usenetGate{off: true}, nil
	}
	st := e.loadDaily(show.ID)
	if dailyShowType(details.Type) || st.Dated {
		st.Dated = true
		if st.Last.IsZero() {
			return usenetGate{off: true}, &st
		}
		now := time.Now()
		var dates []time.Time
		for s := end; s >= start; s-- {
			if skip[s] {
				continue
			}
			n := e.seasonNumbering(ctx, show.ID, s)
			if n == nil {
				continue
			}
			older := len(n.aired) > 0
			for _, a := range n.aired {
				d, err := time.Parse("2006-01-02", a.AirDate)
				if err != nil {
					continue
				}
				if airedSince(a.AirDate, st.Last) {
					older = false
					if !d.After(now) && !e.episodePresent(showKey, s, a.EpisodeNumber) {
						dates = append(dates, d)
					}
				}
			}
			if older {
				break // every episode of this season aired before the last search: so did the earlier ones
			}
		}
		if len(dates) == 0 {
			return usenetGate{off: true}, &st
		}
		sort.Slice(dates, func(i, j int) bool { return dates[i].Before(dates[j]) })
		return usenetGate{seasons: []int{}, daily: dates}, &st
	}
	aired := map[int]int{}
	for _, sd := range details.Seasons {
		aired[sd.SeasonNumber] = sd.EpisodeCount
	}
	if next := details.NextEpisodeToAir; next != nil && next.EpisodeNumber > 0 && next.EpisodeNumber-1 < aired[next.SeasonNumber] {
		aired[next.SeasonNumber] = next.EpisodeNumber - 1
	}
	want := []int{}
	for s := start; s <= end; s++ {
		if skip[s] {
			continue
		}
		// The health job asks for the seasons it searches: its upgrades are complete, healthy
		// seasons, and without Usenet they would compare torrents alone.
		if e.hp != nil || e.seasonRows(showKey, s) < aired[s] || len(unhealthyEpisodes(showKey, s)) > 0 {
			want = append(want, s)
		}
	}
	return usenetGate{seasons: want}, &st
}

// seasonRows counts a season's live registry rows (a dead one is absent).
func (e *TVGoEngine) seasonRows(showKey string, season int) int {
	prefix := fmt.Sprintf("%s_s%02de", showKey, season)
	n := 0
	for key := range e.registry {
		if strings.HasPrefix(key, prefix) && !e.isDeadEpisode(key) {
			n++
		}
	}
	return n
}

// episodePresent reports a live registry row for the episode.
func (e *TVGoEngine) episodePresent(showKey string, season, episode int) bool {
	key := fmt.Sprintf("%s_s%02de%02d", showKey, season, episode)
	_, ok := e.registry[key]
	return ok && !e.isDeadEpisode(key)
}

// recordDaily keeps what the search taught about a daily show: that its releases are named by
// air date, and when its Usenet search last answered in full. The first time, the time is now:
// nothing before it is searched on Usenet.
func (e *TVGoEngine) recordDaily(tmdbID int, st *dailyState, gate usenetGate, searched map[int]seasonSearch) {
	if st == nil {
		return
	}
	before := *st
	st.Dated = st.Dated || e.datedSeen
	if st.Dated {
		strict := len(searched) > 0
		for _, s := range searched {
			strict = strict && s.Strict
		}
		if st.Last.IsZero() || (len(gate.daily) > 0 && strict) {
			st.Last = time.Now().UTC()
		}
	}
	if *st != before {
		e.saveDaily(tmdbID, *st)
	}
}

// namesShowExactly reports whether a release's name is one of the show's titles, years aside
// (fork af3585a, widened to every release: showTitleEnd, with the show's year unknown). The
// torrent contents check (filesMatchShow) also takes a title extended with more words ("lucky
// 2026 extended").
func namesShowExactly(name string, known []string) bool {
	end, _ := showTitleEnd(name, known, 0)
	return end >= 0
}

// usenetAddFailed is Sonarr's grab loop for a Usenet release the add could not file
// (ProcessDownloadDecisions.cs, 03f822c782, lines 51-114 and 196-227; fork 3e13757): Usenet
// unavailable stops the show's Usenet tries for the run; anything else is the release's, which
// stays out for usenetRefusedTTL while the next one is tried.
func (e *TVGoEngine) usenetAddFailed(id, title string, err error) {
	if usenetUnavailable(err) {
		e.logger.Printf("    %s: Usenet unavailable, no other Usenet release tried: %v", title, err)
		e.usenetDown = true
		return
	}
	e.logger.Printf("    %s: Usenet release %s refused: %v", firstLine(title), id[:min(8, len(id))], err)
	if e.usenetRefused == nil {
		e.usenetRefused = map[string]time.Time{}
	}
	e.usenetRefused[strings.ToLower(id)] = time.Now()
}
