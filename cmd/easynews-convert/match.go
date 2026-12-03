package main

import (
	"context"
	"regexp"
	"strings"

	"tiramisu/internal/usenetstore"
)

// solrSyntax is query syntax to Easynews' search engine, replaced by spaces as the fork does
// (internal/easynews solrSyntax on nzbgeek-indexer).
var solrSyntax = strings.NewReplacer(":", " ", `"`, " ", "(", " ", ")", " ", "[", " ", "]", " ", "{", " ", "}", " ",
	"^", " ", "~", " ", "*", " ", "?", " ", `\`, " ", "!", " ", "+", " ", "&", " ", "|", " ", "/", " ")

func solrClean(q string) string {
	return strings.Join(strings.Fields(solrSyntax.Replace(q)), " ")
}

var (
	reBracketed = regexp.MustCompile(`\[[^\]]*\]|\{[^}]*\}`)
	// reTrailingGroup is the release group (or a tracker tag) a name ends with: "-SiGMA".
	reTrailingGroup = regexp.MustCompile(`[-.\s]*-[A-Za-z0-9]+$`)
)

// shortQuery is a name without its bracketed parts and its trailing group, and without any
// word starting with a dash: the search reads "-SiGMA" as "not SiGMA", so a name such as
// "Show - S03E16 - Title - [WEBDL-1080p] [72389]-SiGMA" finds nothing, itself included.
func shortQuery(name string) string {
	s := reBracketed.ReplaceAllString(name, " ")
	s = strings.TrimRight(s, " ")
	s = reTrailingGroup.ReplaceAllString(s, "")
	var words []string
	for _, w := range strings.Fields(solrClean(s)) {
		if w = strings.TrimLeft(w, "-"); w != "" {
			words = append(words, w)
		}
	}
	return strings.Join(words, " ")
}

// match picks the post among a search's rows: the row with its hash, else one with its exact
// name, extension and size (Easynews may list the same post under another hash string).
func match(rows []row, p usenetstore.Post) (row, string, bool) {
	for _, r := range rows {
		if strings.EqualFold(r.Hash, p.Hash) {
			return r, "hash", true
		}
	}
	for _, r := range rows {
		if strings.EqualFold(r.Filename, p.Filename) && strings.EqualFold(r.Ext, p.Ext) && r.Size == p.Size && !r.Passwd && !r.Virus {
			return r, "name+size", true
		}
	}
	return row{}, "", false
}

// find searches Easynews for the post by its name; a search that lists nothing is tried once
// more with shortQuery. ok false with no error: the post is not listed.
func find(ctx context.Context, en *easynews, p usenetstore.Post) (r row, how string, ok bool, err error) {
	rows, err := en.search(ctx, p.Filename)
	if err != nil {
		return row{}, "", false, err
	}
	if r, how, ok := match(rows, p); ok {
		return r, how, true, nil
	}
	if len(rows) > 0 {
		return row{}, "", false, nil
	}
	short := shortQuery(p.Filename)
	if short == "" || short == solrClean(p.Filename) {
		return row{}, "", false, nil
	}
	rows, err = en.search(ctx, short)
	if err != nil {
		return row{}, "", false, err
	}
	if r, how, ok := match(rows, p); ok {
		return r, "short query, " + how, true, nil
	}
	return row{}, "", false, nil
}
