package easynews

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"tiramisu/internal/usenet"
)

var (
	// reOldVolume is the old RAR volume naming: .rar, then .r00-.r99, .s00 and on.
	reOldVolume = regexp.MustCompile(`^\.[r-z]\d\d$`)
	// reNewVolume is name.partNN.rar.
	reNewVolume = regexp.MustCompile(`(?i)^(.*)\.part(\d+)$`)
	// reDiscSet is a disc image or a whole-season archive: many files, not one film in a file.
	reDiscSet = regexp.MustCompile(`(?i)complete[.\-_ ]*(uhd[.\-_ ]*)?blu-?ray|\bbdmv\b|\bremux[.\-_ ]*iso\b|\bcomplete[.\-_ ]series\b`)
)

// volumeKey reads a volume's release name and its place in the set (0 first).
func volumeKey(filename, ext string) (base string, n int, ok bool) {
	if m := reNewVolume.FindStringSubmatch(filename); m != nil && ext == ".rar" {
		n, err := strconv.Atoi(m[2])
		return m[1], n - 1, err == nil && n >= 1
	}
	switch {
	case ext == ".rar":
		return filename, 0, true
	case reOldVolume.MatchString(ext):
		num, _ := strconv.Atoi(ext[2:])
		return filename, 1 + int(ext[1]-'r')*100 + num, true
	}
	return "", 0, false
}

// setItems groups a page's RAR volumes into sets, keeping those listed whole: every volume
// from the first, the last one shorter than the first (a set cut at a full volume would look
// whole too, so it is left out). Disc images and passworded sets are left out.
func setItems(pg *searchPage) []Item {
	type vol struct {
		n   int
		row searchRow
	}
	groups := map[string][]vol{}
	bad := map[string]bool{}
	for _, row := range pg.Rows {
		if row.Type != "" && row.Type != "ARCHIVE" {
			continue
		}
		base, n, ok := volumeKey(row.Filename, row.Ext)
		if !ok {
			continue
		}
		key := strings.ToLower(base)
		if row.Passwd || row.Virus || reDiscSet.MatchString(base) {
			bad[key] = true
		}
		groups[key] = append(groups[key], vol{n, row})
	}
	var out []Item
	for key, vols := range groups {
		if bad[key] {
			continue
		}
		sort.Slice(vols, func(i, j int) bool { return vols[i].n < vols[j].n })
		whole := true
		for i, v := range vols {
			if v.n != i || v.row.RawSize <= 0 {
				whole = false
				break
			}
		}
		if !whole || (len(vols) > 1 && vols[len(vols)-1].row.RawSize >= vols[0].row.RawSize) {
			continue
		}
		base, _, _ := volumeKey(vols[0].row.Filename, vols[0].row.Ext)
		it := Item{Kind: KindSet, Hash: vols[0].row.Hash, Filename: base, Ext: ".mkv"}
		for _, v := range vols {
			it.Vols = append(it.Vols, Vol{Hash: v.row.Hash, Filename: v.row.Filename, Ext: v.row.Ext, Sig: v.row.Sig, Size: v.row.RawSize})
			it.Size += v.row.RawSize
		}
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Filename < out[j].Filename })
	return out
}

// searchArchives is one page of archive posts, as many as Easynews lists at once.
func (c *Client) searchArchives(ctx context.Context, query string) (*searchPage, error) {
	return c.solr(ctx, query, url.Values{"fty[]": {"ARCHIVE"}, "pby": {"1000"}})
}

// SearchSets returns the RAR sets matching query that the page lists whole.
func (c *Client) SearchSets(ctx context.Context, query string) ([]Item, error) {
	pg, err := c.searchArchives(ctx, query)
	if err != nil {
		return nil, err
	}
	return setItems(pg), nil
}

// refreshSet lists a set again by its exact name: a broad search may have shown only part of
// it, and the volumes' signatures are what the NZB request needs.
func (c *Client) refreshSet(ctx context.Context, it Item) (Item, error) {
	pg, err := c.searchArchives(ctx, it.Filename)
	if err != nil {
		return Item{}, err
	}
	for _, s := range setItems(pg) {
		if strings.EqualFold(s.Filename, it.Filename) && s.Hash == it.Hash {
			return s, nil
		}
	}
	return Item{}, fmt.Errorf("easynews: %s is no longer listed whole", it.Filename)
}

// nzb asks Easynews for the set's NZB and returns its volumes' articles, in the set's order.
// Each volume is named by its hash, its name and extension (base64, unpadded) and, as the
// key's suffix, its signature: without the signature the NZB comes back empty.
func (c *Client) nzb(ctx context.Context, it Item) ([]usenet.NZBFile, error) {
	b64 := func(s string) string { return strings.TrimRight(base64.StdEncoding.EncodeToString([]byte(s)), "=") }
	var body strings.Builder
	body.WriteString("autoNZB=1")
	for i, v := range it.Vols {
		key := strconv.Itoa(i)
		if v.Sig != "" {
			key += "&sig=" + v.Sig
		}
		fmt.Fprintf(&body, "&%s=%s", url.QueryEscape(key), url.QueryEscape(v.Hash+"|"+b64(v.Filename)+":"+b64(v.Ext)))
	}
	body.WriteString("&nameZipQ0=" + url.QueryEscape(it.Filename))
	ctx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, membersURL+"/2.0/api/dl-nzb", strings.NewReader(body.String()))
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(c.user, c.pass)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("easynews nzb: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("easynews nzb: %s", resp.Status)
	}
	files, err := usenet.ParseNZB(resp.Body)
	if err != nil {
		return nil, err
	}
	out := make([]usenet.NZBFile, len(it.Vols))
	for i, v := range it.Vols {
		name := strings.ToLower(v.Filename + v.Ext)
		for _, f := range files {
			if strings.Contains(strings.ToLower(f.Subject), name) {
				out[i] = f
				break
			}
		}
		if out[i].IDs == nil {
			// Subjects that do not name the files: the NZB lists them in the order asked.
			// usenet.Build checks each volume's own name, so a wrong guess fails there.
			if len(files) != len(it.Vols) {
				return nil, fmt.Errorf("easynews nzb: %s is not in the NZB (%d files)", v.Filename+v.Ext, len(files))
			}
			return files, nil
		}
	}
	return out, nil
}
