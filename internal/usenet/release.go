package usenet

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"path"
	"strings"
	"sync"
)

// Volume is one posted file of a release: its decoded size, the size of every article but the
// last, and the articles in order.
type Volume struct {
	Name     string   `json:"name"`
	Size     int64    `json:"size"`
	PartSize int64    `json:"part_size"`
	IDs      []string `json:"ids"`
}

// Extent is a run of the release's file inside one volume.
type Extent struct {
	Volume int   `json:"volume"`
	Offset int64 `json:"offset"`
	Length int64 `json:"length"`
}

// Release is a file read from Usenet: a video posted as is (one extent, a whole volume), or
// stored in a RAR set (one extent per volume).
type Release struct {
	GUID    string   `json:"guid,omitempty"` // the indexer's guid of an NZB release; absent in older layouts
	Name    string   `json:"name"`
	Size    int64    `json:"size"`
	Volumes []Volume `json:"volumes"`
	Extents []Extent `json:"extents"`
}

// headSize is what Build reads of each volume to find its RAR headers: they precede the data.
const headSize = 64 << 10

// firstPart checks that an article is a file's first: a server serving another file's article
// under the ID makes way for the next server (withWant).
func firstPart(p Part) error {
	if p.Begin != 1 {
		return fmt.Errorf("usenet: a first article holds bytes %d-%d of %d (%w)", p.Begin, p.End, p.Size, ErrStrayArticle)
	}
	return nil
}

// fetcher reads one article; Servers.Part in production, a map in tests.
type fetcher func(ctx context.Context, id string) (Part, error)

// Build lays out a release from its volumes, in order (first volume first): each volume's first
// article gives its size and part size, and for a RAR set the headers that place the file. It
// refuses what cannot be read in place: a compressed or encrypted set, several files, a volume
// whose article count does not match its size, sizes that do not add up.
func Build(ctx context.Context, ss Servers, vols []NZBFile, names []string) (*Release, error) {
	return build(withParallel(ctx, ss.Parallel()), ss.Part, vols, names)
}

func build(ctx context.Context, fetch fetcher, vols []NZBFile, names []string) (*Release, error) {
	if len(vols) == 0 || len(vols) != len(names) {
		return nil, fmt.Errorf("usenet: %d volumes, %d names", len(vols), len(names))
	}
	r := &Release{Volumes: make([]Volume, len(vols))}
	heads := make([][]byte, len(vols))
	errs := make([]error, len(vols))
	sem := make(chan struct{}, parallelOf(ctx))
	var wg sync.WaitGroup
	for i := range vols {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if len(vols[i].IDs) == 0 {
				errs[i] = fmt.Errorf("usenet: %s has no articles", names[i])
				return
			}
			p, err := fetch(withWant(ctx, firstPart), vols[i].IDs[0])
			if err != nil {
				errs[i] = fmt.Errorf("usenet: first article of %s: %w", names[i], err)
				return
			}
			if p.Name != "" && !strings.EqualFold(p.Name, names[i]) {
				errs[i] = fmt.Errorf("usenet: volume %d is %s, not %s", i+1, p.Name, names[i])
				return
			}
			if r.Volumes[i], errs[i] = volumeOf(p, vols[i].IDs, names[i]); errs[i] != nil {
				return
			}
			heads[i] = p.Data[:min(len(p.Data), headSize)]
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	if !isRAR(heads[0]) {
		if len(vols) != 1 || !isVideo(names[0]) {
			return nil, fmt.Errorf("usenet: %s is neither a RAR set nor one video", names[0])
		}
		r.Name, r.Size = names[0], r.Volumes[0].Size
		r.Extents = []Extent{{Volume: 0, Offset: 0, Length: r.Size}}
		return r, nil
	}
	var sum int64
	for i, head := range heads {
		p, err := parseRARHead(head)
		if err != nil {
			return nil, fmt.Errorf("usenet: %s: %w", names[i], err)
		}
		switch {
		case i == 0:
			r.Name, r.Size = p.Name, p.UnpSize
			if p.SplitBefore || !isVideo(p.Name) {
				return nil, fmt.Errorf("usenet: the set starts with %q", p.Name)
			}
		case p.Name != r.Name || !p.SplitBefore:
			return nil, fmt.Errorf("usenet: %s holds %q, not the rest of %q: several files", names[i], p.Name, r.Name)
		}
		if p.SplitAfter != (i < len(heads)-1) {
			return nil, fmt.Errorf("usenet: %s does not continue as the volume list says", names[i])
		}
		if p.DataOffset+p.PackSize > r.Volumes[i].Size {
			return nil, fmt.Errorf("usenet: %s: the file runs past the volume", names[i])
		}
		r.Extents = append(r.Extents, Extent{Volume: i, Offset: p.DataOffset, Length: p.PackSize})
		sum += p.PackSize
	}
	if sum != r.Size {
		return nil, fmt.Errorf("usenet: the volumes hold %d bytes of %q, it has %d", sum, r.Name, r.Size)
	}
	return r, nil
}

// volumeOf is a posted file as its first article p describes it: the article must start the
// file, and the file must have as many articles as its size and the article size call for.
func volumeOf(p Part, ids []string, name string) (Volume, error) {
	part := p.End - p.Begin + 1
	if p.Begin != 1 || part <= 0 || (len(ids) > 1 && p.End == p.Size) {
		return Volume{}, fmt.Errorf("usenet: %s starts at byte %d", name, p.Begin)
	}
	if want := (p.Size + part - 1) / part; int64(len(ids)) != want {
		return Volume{}, fmt.Errorf("usenet: %s has %d articles, its size needs %d", name, len(ids), want)
	}
	return Volume{Name: name, Size: p.Size, PartSize: part, IDs: ids}, nil
}

func isVideo(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".mkv", ".mp4", ".m4v", ".avi", ".mov", ".ts", ".m2ts", ".wmv":
		return true
	}
	return false
}

// piece is a run of the file within one article.
type piece struct {
	vol, seg int
	lo, hi   int64 // within the article's data
}

// pieces lists the article runs that hold [off, end) of the file, in order.
func (r *Release) pieces(off, end int64) []piece {
	var out []piece
	var start int64 // the file offset of the extent
	for _, e := range r.Extents {
		if off >= start+e.Length {
			start += e.Length
			continue
		}
		v := r.Volumes[e.Volume]
		for pos := max(off, start); pos < end && pos < start+e.Length; {
			vo := e.Offset + (pos - start) // offset in the volume
			seg := int(vo / v.PartSize)
			lo := vo % v.PartSize
			n := min(v.PartSize-lo, start+e.Length-pos, end-pos)
			out = append(out, piece{vol: e.Volume, seg: seg, lo: lo, hi: lo + n})
			pos += n
		}
		start += e.Length
		if start >= end {
			break
		}
	}
	return out
}

// ahead is how many articles a read fetches at once, in order: one article is ~700 KB, and a
// single NNTP connection delivers one in ~0.1 s.
// ponytail: fixed window; adapt it to the bitrate if 4K remuxes stall.
const ahead = 8

// Copy writes [off, off+length) of the file into w (length -1: to the end), fetching up to
// ahead articles at once and writing them in order. Every article must decode to the bytes its
// position in the volume calls for, or the read fails.
func (r *Release) Copy(ctx context.Context, ss Servers, cache *Cache, off, length int64, w io.Writer) error {
	return r.copyWith(ctx, cache.wrap(ss.Part), off, length, w)
}

func (r *Release) copyWith(ctx context.Context, fetch fetcher, off, length int64, w io.Writer) error {
	end := r.Size
	if length >= 0 && off+length < end {
		end = off + length
	}
	if off < 0 || off >= end {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		data []byte
		err  error
	}
	pieces := r.pieces(off, end)
	queue := make(chan chan result, ahead-1)
	go func() {
		defer close(queue)
		for _, pc := range pieces {
			done := make(chan result, 1)
			select {
			case queue <- done:
			case <-ctx.Done():
				return
			}
			go func() {
				data, err := r.article(ctx, fetch, pc.vol, pc.seg)
				if err == nil {
					data = data[pc.lo:pc.hi]
				}
				done <- result{data, err}
			}()
		}
	}()
	for done := range queue {
		var res result
		select {
		case res = <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
		if res.err != nil {
			return res.err
		}
		if _, err := w.Write(res.data); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// article returns the decoded data of a volume's article seg, checked against its place.
func (r *Release) article(ctx context.Context, fetch fetcher, vol, seg int) ([]byte, error) {
	v := r.Volumes[vol]
	begin := int64(seg)*v.PartSize + 1
	placed := func(p Part) error {
		if p.Begin != begin || p.Size != v.Size || p.End != min(begin+v.PartSize-1, v.Size) {
			return fmt.Errorf("usenet: article %d of %s holds bytes %d-%d of %d, not from %d (%w)", seg+1, v.Name, p.Begin, p.End, p.Size, begin, ErrStrayArticle)
		}
		return nil
	}
	// The check goes down to the servers, so a stray article on one makes way for the next;
	// and again here, for a fetch that does not apply it.
	p, err := fetch(withWant(ctx, placed), v.IDs[seg])
	if err != nil {
		return nil, err
	}
	if err := placed(p); err != nil {
		return nil, err
	}
	return p.Data, nil
}

// Check asks the servers for a sample of the articles: the first and last of every volume and
// perVolume more, spread out, or percent of the volume's articles when that is more. It fails
// if any is on no server: a hole stops playback, and a set taken down in part is usually
// missing far more than the sample finds.
func (r *Release) Check(ctx context.Context, ss Servers, perVolume, percent int) error {
	var ids []string
	for _, v := range r.Volumes {
		n := len(v.IDs)
		step := max(1, n/(max(perVolume, n*percent/100)+1))
		for i := 0; i < n; i += step {
			ids = append(ids, v.IDs[i])
		}
		ids = append(ids, v.IDs[n-1])
	}
	return CheckArticles(ctx, ss, ids)
}

// Sample is AltMount's health-check sample of the release's articles (javi11/altmount at
// 874e247, internal/usenet/validation.go:345-400): per posted file, the first 3 articles
// (where a takedown shows first) and the last 2 (an upload cut short), and random ones
// between them up to max(articles*percent/100, 5); every article at 100 or more.
func (r *Release) Sample(percent int, rnd *rand.Rand) []string {
	var ids []string
	for _, v := range r.Volumes {
		ids = append(ids, sampleIDs(v.IDs, percent, rnd)...)
	}
	return ids
}

func sampleIDs(all []string, percent int, rnd *rand.Rand) []string {
	n := len(all)
	if percent >= 100 || n <= sampleHead+sampleTail {
		return append([]string{}, all...)
	}
	picked := map[int]bool{}
	for i := range sampleHead {
		picked[i] = true
	}
	for i := n - sampleTail; i < n; i++ {
		picked[i] = true
	}
	want := max(n*percent/100, sampleMin)
	middle := n - sampleHead - sampleTail
	for _, i := range rnd.Perm(middle)[:min(want, middle)] {
		picked[sampleHead+i] = true
	}
	out := make([]string, 0, len(picked))
	for i := range n {
		if picked[i] {
			out = append(out, all[i])
		}
	}
	return out
}

// AltMount's sample shape (validation.go:345-400): first and last articles, and at least
// sampleMin between them.
const (
	sampleHead = 3
	sampleTail = 2
	sampleMin  = 5
)

// CheckArticles asks the servers for each article (STAT), filing's parallel count at a time,
// and fails if any is on no server.
func CheckArticles(ctx context.Context, ss Servers, ids []string) error {
	if _, set := ctx.Value(parallelKey{}).(int); !set {
		ctx = withParallel(ctx, ss.Parallel())
	}
	// One article on no server is enough to refuse, so the first stops the rest: a set taken
	// down in part would otherwise wait on every slow server for every missing article.
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	var missing string
	var why error
	checked := 0
	sem := make(chan struct{}, parallelOf(ctx))
	var wg sync.WaitGroup
	for _, id := range ids {
		select {
		case sem <- struct{}{}:
		case <-cctx.Done():
		}
		if cctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			ok, err := ss.Has(cctx, id)
			mu.Lock()
			defer mu.Unlock()
			checked++
			if !ok && cctx.Err() == nil && missing == "" {
				missing, why = id, err
				cancel()
			}

		}()
	}
	wg.Wait()
	switch {
	case missing != "" && why != nil:
		// A server failed to answer: the article may well be there. Refused all the same,
		// but not as missing.
		return fmt.Errorf("usenet: could not check article <%s>: %w", missing, why)
	case missing != "":
		return fmt.Errorf("usenet: article <%s> is on no server (%w), %d of %d sampled checked", missing, ErrNoArticle, checked, len(ids))
	case ctx.Err() != nil:
		return ctx.Err()
	}
	return nil
}
