package usenet

import (
	"bytes"
	"context"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// FromNZB lays out the release an indexer's NZB holds. Unlike a set Easynews lists, its files
// come in no known order and may be named at random (an obfuscated post), so each file's first
// article says what it is: par2, NFO, sample and subtitle files are left out by name, one video
// posted as is is the release, and RAR volumes are put in order by their names (name.partNN.rar,
// or name.rar then .r00 on). A set whose names give no order is refused: its middle volumes are
// alike, and a wrong guess would pass every check and play garbage. name is the release's name,
// given to a video posted under a random one.
func FromNZB(ctx context.Context, ss Servers, files []NZBFile, name string) (*Release, error) {
	return fromNZB(ctx, ss.Part, files, name)
}

// posted is one file of an NZB that may hold the release, with its first article.
type posted struct {
	file    NZBFile
	subject string // the file name the subject gives
	head    Part
}

// name is the file's name: the one yEnc carries, else the subject's.
func (p posted) name() string {
	if p.head.Name != "" {
		return p.head.Name
	}
	return p.subject
}

var (
	// reQuoted is the file name a subject quotes: [01/45] - "name.part01.rar" yEnc (1/123).
	reQuoted = regexp.MustCompile(`"([^"]+)"`)
	// reSkipped are the files a release posts beside the video: repair, checksum, text and
	// subtitle files, and samples.
	reSkipped = regexp.MustCompile(`(?i)\.(par2|nfo|sfv|srr|nzb|jpe?g|png|gif|txt|srt|sub|idx|ass|ssa|url|md5|sha1|exe|diz)$|(^|[.\-_ ])sample([.\-_ ]|$)`)
	// rePartVolume is name.partNN.rar; reOldVolume the old naming's .r00-.r99, .s00 and on.
	rePartVolume = regexp.MustCompile(`(?i)^(.*)\.part(\d+)\.rar$`)
	reOldVolume  = regexp.MustCompile(`(?i)^(.*)\.([r-z])(\d\d)$`)
)

// sevenZipSig starts a 7z archive, which is always compressed.
var sevenZipSig = []byte("7z\xbc\xaf\x27\x1c")

// subjectName is the file name a subject quotes, or the whole subject.
func subjectName(subject string) string {
	if m := reQuoted.FindStringSubmatch(subject); m != nil {
		return strings.TrimSpace(m[1])
	}
	return strings.TrimSpace(subject)
}

// rarVolume reads a volume's set and place (0 first) from its name.
func rarVolume(name string) (set string, n int, ok bool) {
	if m := rePartVolume.FindStringSubmatch(name); m != nil {
		n, err := strconv.Atoi(m[2])
		return strings.ToLower(m[1]), n - 1, err == nil && n >= 1
	}
	if strings.EqualFold(path.Ext(name), ".rar") {
		return strings.ToLower(strings.TrimSuffix(name, path.Ext(name))), 0, true
	}
	if m := reOldVolume.FindStringSubmatch(name); m != nil {
		num, _ := strconv.Atoi(m[3])
		return strings.ToLower(m[1]), 1 + int(strings.ToLower(m[2])[0]-'r')*100 + num, true
	}
	return "", 0, false
}

// videoExt is the extension a video's first bytes call for, "" for none.
func videoExt(head []byte) string {
	switch {
	case bytes.HasPrefix(head, []byte{0x1a, 0x45, 0xdf, 0xa3}):
		return ".mkv"
	case len(head) >= 8 && string(head[4:8]) == "ftyp":
		return ".mp4"
	case len(head) >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "AVI ":
		return ".avi"
	}
	return ""
}

func fromNZB(ctx context.Context, fetch fetcher, files []NZBFile, name string) (*Release, error) {
	var cand []posted
	for _, f := range files {
		sn := subjectName(f.Subject)
		if reSkipped.MatchString(sn) {
			continue
		}
		if f.Gap > 0 {
			return nil, fmt.Errorf("usenet: the NZB lacks part %d of %s", f.Gap, sn)
		}
		if len(f.IDs) == 0 {
			continue
		}
		cand = append(cand, posted{file: f, subject: sn})
	}
	if len(cand) == 0 {
		return nil, fmt.Errorf("usenet: the NZB holds no file but repair and text files")
	}
	// Every candidate's first article, as build reads them: they are kept for its fetch.
	heads := map[string]Part{}
	var mu sync.Mutex
	errs := make([]error, len(cand))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i := range cand {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			p, err := fetch(withWant(ctx, firstPart), cand[i].file.IDs[0])
			if err != nil {
				errs[i] = fmt.Errorf("usenet: first article of %s: %w", cand[i].subject, err)
				return
			}
			cand[i].head = p
			mu.Lock()
			heads[cand[i].file.IDs[0]] = p
			mu.Unlock()
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	cached := func(ctx context.Context, id string) (Part, error) {
		mu.Lock()
		p, ok := heads[id]
		mu.Unlock()
		if ok {
			return p, nil
		}
		return fetch(ctx, id)
	}

	var rars, videos []posted
	var other []string
	for _, c := range cand {
		switch {
		case isRAR(c.head.Data):
			rars = append(rars, c)
		case videoExt(c.head.Data) != "":
			videos = append(videos, c)
		case bytes.HasPrefix(c.head.Data, sevenZipSig):
			return nil, fmt.Errorf("usenet: %s is a 7z archive: compressed, it cannot be read in place", c.name())
		case bytes.HasPrefix(c.head.Data, []byte("PAR2\x00PKT")):
			// a repair file named at random
		default:
			other = append(other, c.name())
		}
	}
	switch {
	case len(rars) > 0:
		return rarSet(ctx, cached, rars)
	case len(videos) == 1:
		v := videos[0]
		vname := v.name()
		if !isVideo(vname) {
			vname = name + videoExt(v.head.Data) // posted under a random name
		}
		vol, err := volumeOf(v.head, v.file.IDs, vname)
		if err != nil {
			return nil, err
		}
		return &Release{Name: vname, Size: vol.Size, Volumes: []Volume{vol},
			Extents: []Extent{{Volume: 0, Offset: 0, Length: vol.Size}}}, nil
	case len(videos) > 1:
		return nil, fmt.Errorf("usenet: the NZB holds %d videos, not one", len(videos))
	}
	return nil, fmt.Errorf("usenet: the NZB holds neither a video nor a RAR set (%s)", strings.Join(other, ", "))
}

// rarSet orders the volumes of one RAR set by their names and lays the set out. The yEnc names
// are used when every one names a volume, else the subjects' names: an obfuscated post often
// randomizes one and not the other.
func rarSet(ctx context.Context, fetch fetcher, rars []posted) (*Release, error) {
	for _, pick := range []func(posted) string{
		func(p posted) string { return p.head.Name },
		func(p posted) string { return p.subject },
	} {
		order, ok := volumeOrder(rars, pick)
		if !ok {
			continue
		}
		vols := make([]NZBFile, len(order))
		names := make([]string, len(order))
		for i, p := range order {
			vols[i] = p.file
			// build compares the name with the article's own: give it that one.
			names[i] = p.name()
		}
		return build(ctx, fetch, vols, names)
	}
	sets := map[string]bool{}
	for _, p := range rars {
		if s, _, ok := rarVolume(p.name()); ok {
			sets[s] = true
		}
	}
	if len(sets) > 1 {
		return nil, fmt.Errorf("usenet: the NZB holds %d RAR sets, not one (a pack)", len(sets))
	}
	return nil, fmt.Errorf("usenet: the %d RAR volumes are named at random, so their order is unknown", len(rars))
}

// volumeOrder sorts the volumes by the place their names give, when the names are one set's
// and their places are exactly 0..n-1.
func volumeOrder(rars []posted, pick func(posted) string) ([]posted, bool) {
	type placed struct {
		n int
		p posted
	}
	var set string
	var out []placed
	for _, p := range rars {
		s, n, ok := rarVolume(pick(p))
		if !ok || (set != "" && s != set) {
			return nil, false
		}
		set = s
		out = append(out, placed{n, p})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].n < out[j].n })
	order := make([]posted, len(out))
	for i, o := range out {
		if o.n != i {
			return nil, false
		}
		order[i] = o.p
	}
	return order, true
}
