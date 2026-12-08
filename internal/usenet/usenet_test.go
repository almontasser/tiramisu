package usenet

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math/rand"
	"strings"
	"sync/atomic"
	"testing"
)

// yencPart encodes bytes [begin, begin+len(data)) of a file of size, as a poster would.
func yencPart(name string, data []byte, begin, size int64) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "=ybegin part=1 line=128 size=%d name=%s\n=ypart begin=%d end=%d\n", size, name, begin, begin+int64(len(data))-1)
	col := 0
	for _, c := range data {
		e := c + 42
		switch e {
		case 0, '\n', '\r', '=', '\t', '.':
			b.WriteByte('=')
			e += 64
			col++
		}
		b.WriteByte(e)
		if col++; col >= 128 {
			b.WriteByte('\n')
			col = 0
		}
	}
	fmt.Fprintf(&b, "\n=yend size=%d part=1 pcrc32=%08x\n", len(data), crc32.ChecksumIEEE(data))
	return b.Bytes()
}

func TestYEncRoundTripAndChecks(t *testing.T) {
	data := make([]byte, 5000)
	rand.New(rand.NewSource(1)).Read(data)
	p, err := decodeYEnc(yencPart("f.rar", data, 1001, 99999))
	if err != nil || p.Begin != 1001 || p.End != 6000 || p.Size != 99999 || !bytes.Equal(p.Data, data) {
		t.Fatalf("decode: %v %d-%d/%d", err, p.Begin, p.End, p.Size)
	}
	bad := yencPart("f.rar", data, 1, 5000)
	at := bytes.Index(bad, []byte("end=5000\n")) + 20 // a data character
	if bad[at] == 'A' {
		bad[at] = 'B'
	} else {
		bad[at] = 'A'
	}
	if _, err := decodeYEnc(bad); err == nil {
		t.Fatal("a damaged data byte must fail the CRC")
	}
	garbled := bytes.Replace(yencPart("f.rar", data, 1, 5000), []byte("pcrc32="), []byte("pcrc32=zz"), 1)
	if _, err := decodeYEnc(garbled); err == nil {
		t.Fatal("an unreadable CRC must fail, not skip the check")
	}
	short := bytes.Replace(yencPart("f.rar", data, 1, 5000), []byte("end=5000"), []byte("end=5001"), 1)
	if _, err := decodeYEnc(short); err == nil {
		t.Fatal("data shorter than its range must fail")
	}
}

func le16(b []byte, v int) { binary.LittleEndian.PutUint16(b, uint16(v)) }
func le32(b []byte, v int) { binary.LittleEndian.PutUint32(b, uint32(v)) }

func rar4Volume(name string, unp int, chunk []byte, before, after bool, method byte) []byte {
	return rar4VolumeAt(name, unp, chunk, before, after, method, -1)
}

// rar4VolumeAt is rar4Volume whose end-of-archive block stores the volume number vol (after a
// data CRC, as RAR 3 writes it), with its header CRC; vol < 0 stores none.
func rar4VolumeAt(name string, unp int, chunk []byte, before, after bool, method byte, vol int) []byte {
	var b bytes.Buffer
	b.Write(rar4Sig)
	main := make([]byte, 13)
	main[2] = 0x73
	le16(main[3:], 0x0001)
	le16(main[5:], 13)
	b.Write(main)
	flags := 0x8000
	if before {
		flags |= 1
	}
	if after {
		flags |= 2
	}
	h := make([]byte, 32+len(name))
	h[2] = 0x74
	le16(h[3:], flags)
	le16(h[5:], len(h))
	le32(h[7:], len(chunk))
	le32(h[11:], unp)
	h[25] = method
	le16(h[26:], len(name))
	copy(h[32:], name)
	b.Write(h)
	b.Write(chunk)
	end := make([]byte, 7)
	if vol >= 0 {
		end = make([]byte, 13)
		le16(end[3:], 0x0001|0x0002|0x0008)
		le16(end[11:], vol)
	}
	end[2] = 0x7b
	le16(end[5:], len(end))
	le16(end, int(uint16(crc32.ChecksumIEEE(end[2:]))))
	b.Write(end)
	return b.Bytes()
}

func putVint(b *bytes.Buffer, v uint64) {
	for v >= 0x80 {
		b.WriteByte(byte(v) | 0x80)
		v >>= 7
	}
	b.WriteByte(byte(v))
}

func rar5Header(b *bytes.Buffer, body []byte) {
	b.Write([]byte{0, 0, 0, 0}) // CRC32, not checked
	putVint(b, uint64(len(body)))
	b.Write(body)
}

func rar5Volume(name string, unp int, chunk []byte, before, after bool, method uint64) []byte {
	return rar5VolumeAt(name, unp, chunk, before, after, method, -1)
}

// rar5VolumeAt is rar5Volume whose main header numbers it vol (no field for the first, as
// RAR 5 writes it); vol < 0 numbers none.
func rar5VolumeAt(name string, unp int, chunk []byte, before, after bool, method uint64, vol int) []byte {
	var b bytes.Buffer
	b.Write(rar5Sig)
	var main bytes.Buffer
	putVint(&main, 1) // type: main
	putVint(&main, 0) // header flags
	if vol > 0 {
		putVint(&main, 1|2) // archive flags: volume, volume number present
		putVint(&main, uint64(vol))
	} else {
		putVint(&main, 1) // archive flags: volume
	}
	rar5Header(&b, main.Bytes())
	var f bytes.Buffer
	putVint(&f, 2) // type: file
	hflags := uint64(0x02)
	if before {
		hflags |= 0x08
	}
	if after {
		hflags |= 0x10
	}
	putVint(&f, hflags)
	putVint(&f, uint64(len(chunk))) // data size
	putVint(&f, 0)                  // file flags
	putVint(&f, uint64(unp))
	putVint(&f, 0)         // attributes
	putVint(&f, method<<7) // compression info
	putVint(&f, 1)         // host OS
	putVint(&f, uint64(len(name)))
	f.WriteString(name)
	rar5Header(&b, f.Bytes())
	b.Write(chunk)
	var end bytes.Buffer
	putVint(&end, 5)
	putVint(&end, 0)
	putVint(&end, 0)
	rar5Header(&b, end.Bytes())
	return b.Bytes()
}

// post splits volumes into articles of partSize and serves them from memory.
func post(vols [][]byte, partSize int) ([]NZBFile, fetcher, *atomic.Int64) {
	arts := map[string]Part{}
	var files []NZBFile
	calls := &atomic.Int64{}
	for i, v := range vols {
		var f NZBFile
		for off := 0; off < len(v); off += partSize {
			id := fmt.Sprintf("v%d.p%d@test", i, off/partSize)
			end := min(off+partSize, len(v))
			arts[id] = Part{Begin: int64(off) + 1, End: int64(end), Size: int64(len(v)), Name: names(len(vols))[i], Data: v[off:end]}
			f.IDs = append(f.IDs, id)
		}
		files = append(files, f)
	}
	return files, func(_ context.Context, id string) (Part, error) {
		calls.Add(1)
		p, ok := arts[id]
		if !ok {
			return Part{}, ErrNoArticle
		}
		return p, nil
	}, calls
}

func names(n int) []string {
	out := []string{"x.rar"}
	for i := 1; i < n; i++ {
		out = append(out, fmt.Sprintf("x.r%02d", i-1))
	}
	return out
}

func readAll(t *testing.T, r *Release, fetch fetcher, off, n int64) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := r.copyWith(context.Background(), fetch, off, n, &b); err != nil {
		t.Fatalf("copy(%d, %d): %v", off, n, err)
	}
	return b.Bytes()
}

func TestRARSetsReadBackExactly(t *testing.T) {
	file := make([]byte, 7000)
	rand.New(rand.NewSource(2)).Read(file)
	chunks := [][]byte{file[:3000], file[3000:6000], file[6000:]}
	for _, kind := range []string{"rar4", "rar5"} {
		var vols [][]byte
		for i, c := range chunks {
			before, after := i > 0, i < len(chunks)-1
			if kind == "rar4" {
				vols = append(vols, rar4Volume("Film.2024.1080p.mkv", len(file), c, before, after, 0x30))
			} else {
				vols = append(vols, rar5Volume("Film.2024.1080p.mkv", len(file), c, before, after, 0))
			}
		}
		files, fetch, _ := post(vols, 256)
		r, err := build(context.Background(), fetch, files, names(3))
		if err != nil {
			t.Fatalf("%s: build: %v", kind, err)
		}
		if r.Name != "Film.2024.1080p.mkv" || r.Size != int64(len(file)) || len(r.Extents) != 3 {
			t.Fatalf("%s: %s %d bytes, %d extents", kind, r.Name, r.Size, len(r.Extents))
		}
		if got := readAll(t, r, fetch, 0, -1); !bytes.Equal(got, file) {
			t.Fatalf("%s: the whole file differs", kind)
		}
		rnd := rand.New(rand.NewSource(3))
		for range 50 {
			off := rnd.Int63n(int64(len(file)))
			n := rnd.Int63n(1500)
			want := file[off:min(off+n, int64(len(file)))]
			if got := readAll(t, r, fetch, off, n); !bytes.Equal(got, want) {
				t.Fatalf("%s: [%d, +%d) differs", kind, off, n)
			}
		}
	}
}

func TestBuildRefusesWhatCannotBeReadInPlace(t *testing.T) {
	file := bytes.Repeat([]byte("x"), 1000)
	cases := map[string][][]byte{
		"compressed rar4": {rar4Volume("a.mkv", 1000, file, false, false, 0x33)},
		"compressed rar5": {rar5Volume("a.mkv", 1000, file, false, false, 3)},
		"two files":       {rar4Volume("a.mkv", 1000, file[:500], false, true, 0x30), rar4Volume("b.mkv", 500, file[500:], true, false, 0x30)},
		"sizes differ":    {rar4Volume("a.mkv", 1200, file, false, false, 0x30)},
		"not a video":     {rar4Volume("a.iso", 1000, file, false, false, 0x30)},
		"missing volume":  {rar4Volume("a.mkv", 1000, file[:500], false, true, 0x30)},
	}
	for name, vols := range cases {
		files, fetch, _ := post(vols, 256)
		if _, err := build(context.Background(), fetch, files, names(len(vols))); err == nil {
			t.Errorf("%s: built", name)
		} else if strings.HasPrefix(name, "compressed") && !errors.Is(err, ErrNotStreamable) {
			t.Errorf("%s: %v", name, err)
		} else if name == "compressed rar4" && !strings.Contains(err.Error(), "method 0x33") {
			t.Errorf("%s: %v does not name the method", name, err)
		} else if name == "compressed rar5" && !strings.Contains(err.Error(), "method 3") {
			t.Errorf("%s: %v does not name the method", name, err)
		}
	}
}

func TestBuildRefusesAVolumeNamedOtherwise(t *testing.T) {
	file := bytes.Repeat([]byte("x"), 1000)
	files, fetch, _ := post([][]byte{rar4Volume("a.mkv", 500, file[:500], false, true, 0x30), rar4Volume("a.mkv", 500, file[500:], true, false, 0x30)}, 256)
	files[0], files[1] = files[1], files[0] // the NZB's order was a guess, and a wrong one
	if _, err := build(context.Background(), fetch, files, names(2)); err == nil {
		t.Fatal("volumes out of order were built")
	}
}

func TestAMisplacedArticleFailsTheRead(t *testing.T) {
	file := make([]byte, 2000)
	files, fetch, _ := post([][]byte{rar4Volume("a.mkv", len(file), file, false, false, 0x30)}, 256)
	r, err := build(context.Background(), fetch, files, names(1))
	if err != nil {
		t.Fatal(err)
	}
	// Article 3 answers with article 4's bytes: the read must stop, not serve them.
	swapped := func(ctx context.Context, id string) (Part, error) {
		if id == "v0.p2@test" {
			id = "v0.p3@test"
		}
		return fetch(ctx, id)
	}
	var b bytes.Buffer
	if err := r.copyWith(context.Background(), swapped, 0, -1, &b); err == nil {
		t.Fatal("a read through a misplaced article succeeded")
	}
}

func TestCacheSharesArticles(t *testing.T) {
	file := make([]byte, 3000)
	files, fetch, calls := post([][]byte{rar4Volume("a.mkv", len(file), file, false, false, 0x30)}, 256)
	r, _ := build(context.Background(), fetch, files, names(1))
	c := NewCache(1 << 20)
	calls.Store(0)
	cached := c.wrap(fetch)
	readAll(t, r, cached, 0, -1)
	first := calls.Load()
	readAll(t, r, cached, 0, -1)
	if first == 0 || calls.Load() != first {
		t.Fatalf("fetches: %d, then %d after a second read", first, calls.Load())
	}
}

func TestParseNZBRefusesAGap(t *testing.T) {
	ok := `<?xml version="1.0" encoding="iso-8859-1"?>
<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb"><file subject="a.rar"><segments>
<segment bytes="1" number="2">b@x</segment><segment bytes="1" number="1">a@x</segment></segments></file></nzb>`
	files, err := ParseNZB(strings.NewReader(ok))
	if err != nil || len(files) != 1 || strings.Join(files[0].IDs, ",") != "a@x,b@x" {
		t.Fatalf("%v %v", files, err)
	}
	gap := strings.Replace(ok, `number="2"`, `number="3"`, 1)
	if _, err := ParseNZB(strings.NewReader(gap)); err == nil {
		t.Fatal("a part number gap must fail")
	}
}

// Check refuses a release with an article on no server, without asking about the rest.
func TestCheckStopsAtTheFirstMissingArticle(t *testing.T) {
	r := &Release{Volumes: []Volume{{IDs: make([]string, 400)}}}
	for i := range r.Volumes[0].IDs {
		r.Volumes[0].IDs[i] = fmt.Sprintf("a%d@x", i)
	}
	if err := r.Check(context.Background(), nil, 50, 0); err == nil {
		t.Fatal("no server has anything: Check passed")
	}
}
