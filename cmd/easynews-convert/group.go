package main

import (
	"regexp"
	"strconv"
	"strings"

	"tiramisu/internal/usenetstore"
)

// Episode markers a show's post names carry after the show's title.
var (
	// reSeasonEp is S03E16, s01e01, S02E04(16).
	reSeasonEp = regexp.MustCompile(`(?i)^(.*?)[\s._\-\[(]*\bS(\d{1,3})[\s._-]*E\d{1,4}`)
	// reDateYMD is an air date, year first: 2024.07.02, 2024-08-23.
	reDateYMD = regexp.MustCompile(`^(.*?)[\s._\-(]*\b((?:19|20)\d{2})[\s._-](\d{2})[\s._-]\d{2}\b`)
	// reDateMDY is an air date, year last: 01.31.2016.
	reDateMDY = regexp.MustCompile(`^(.*?)[\s._\-(]*\b(\d{2})[\s._-]\d{2}[\s._-]((?:19|20)\d{2})\b`)
	// reAnimeEp is an anime episode: "Show - 12", "Show - 103v2".
	reAnimeEp = regexp.MustCompile(`^(.*?)\s+-\s+\d{1,4}(?:v\d)?(?:\s|$|[\[(])`)
)

// Date-named shows are grouped by the year of the air date, or by its year and month.
const (
	dateByYear  = "year"
	dateByMonth = "month"
)

// group is the posts of one show season (or one year or month of a date-named show) in this
// run, found with one search.
type group struct {
	query string
	posts []usenetstore.Post
}

// groupQuery is the search a post shares with the other episodes of its show season: the
// words before its episode marker, plus the season ("S03") or the air date's year (and month).
// "" for a post with no marker: a film, searched alone.
func groupQuery(name, dateBy string) string {
	if m := reSeasonEp.FindStringSubmatch(name); m != nil {
		n, _ := strconv.Atoi(m[2])
		return queryWords(m[1], "S"+pad2(n))
	}
	if m := reDateYMD.FindStringSubmatch(name); m != nil {
		if dateBy == dateByMonth {
			return queryWords(m[1], m[2], m[3])
		}
		return queryWords(m[1], m[2])
	}
	if m := reDateMDY.FindStringSubmatch(name); m != nil {
		if dateBy == dateByMonth {
			return queryWords(m[1], m[2], m[3])
		}
		return queryWords(m[1], m[3])
	}
	if m := reAnimeEp.FindStringSubmatch(name); m != nil {
		return queryWords(m[1])
	}
	return ""
}

func pad2(n int) string {
	if n < 10 {
		return "0" + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}

// queryWords is title's words, dots and underscores read as spaces, without query syntax and
// without any word starting with a dash (the search reads "-x" as "not x"), then extra. ""
// when the title has no word: a marker alone names no show.
func queryWords(title string, extra ...string) string {
	title = strings.NewReplacer(".", " ", "_", " ").Replace(title)
	var words []string
	for _, w := range strings.Fields(solrClean(title)) {
		if w = strings.Trim(w, "-"); w != "" {
			words = append(words, w)
		}
	}
	if len(words) == 0 {
		return ""
	}
	return strings.Join(append(words, extra...), " ")
}

// groupPosts puts this run's posts with the same group query together, in the order each
// group's first post comes. A post alone in its group, or with no group query, is a group of
// its own with no query: it is searched alone, as before, never twice.
func groupPosts(posts []usenetstore.Post, dateBy string) []group {
	var out []group
	at := map[string]int{}
	for _, p := range posts {
		q := groupQuery(p.Filename, dateBy)
		key := strings.ToLower(q)
		if q == "" {
			out = append(out, group{posts: []usenetstore.Post{p}})
			continue
		}
		if i, ok := at[key]; ok {
			out[i].posts = append(out[i].posts, p)
			continue
		}
		at[key] = len(out)
		out = append(out, group{query: q, posts: []usenetstore.Post{p}})
	}
	for i := range out {
		if len(out[i].posts) == 1 {
			out[i].query = ""
		}
	}
	return out
}
