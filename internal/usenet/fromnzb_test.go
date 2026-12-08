package usenet

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// postAs posts files under the given subject and yEnc names, split into articles of partSize.
func postAs(t *testing.T, files [][]byte, subjects, ynames []string, partSize int) ([]NZBFile, fetcher) {
	t.Helper()
	arts := map[string]Part{}
	var out []NZBFile
	for i, v := range files {
		f := NZBFile{Subject: fmt.Sprintf(`[%d/%d] - "%s" yEnc (1/%d)`, i+1, len(files), subjects[i], (len(v)+partSize-1)/partSize)}
		for off := 0; off < len(v); off += partSize {
			id := fmt.Sprintf("f%d.p%d@test", i, off/partSize)
			end := min(off+partSize, len(v))
			arts[id] = Part{Begin: int64(off) + 1, End: int64(end), Size: int64(len(v)), Name: ynames[i], Data: v[off:end]}
			f.IDs = append(f.IDs, id)
		}
		out = append(out, f)
	}
	return out, func(_ context.Context, id string) (Part, error) {
		p, ok := arts[id]
		if !ok {
			return Part{}, ErrNoArticle
		}
		return p, nil
	}
}

func filmVolumes(file []byte) [][]byte {
	chunks := [][]byte{file[:3000], file[3000:6000], file[6000:]}
	var vols [][]byte
	for i, c := range chunks {
		vols = append(vols, rar5Volume("Film.2024.1080p.mkv", len(file), c, i > 0, i < len(chunks)-1, 0))
	}
	return vols
}

func TestFromNZBOrdersANamedSetAndSkipsTheRest(t *testing.T) {
	file := make([]byte, 7000)
	rand.New(rand.NewSource(4)).Read(file)
	vols := filmVolumes(file)
	par2 := append([]byte("PAR2\x00PKT"), bytes.Repeat([]byte{1}, 300)...)
	// The NZB lists the volumes out of order, between a par2, an NFO and a sample.
	posted := [][]byte{vols[2], par2, vols[0], []byte("nfo text"), vols[1], {0x1a, 0x45, 0xdf, 0xa3, 9}}
	subjects := []string{"Film.2024.1080p.part3.rar", "Film.2024.1080p.par2", "Film.2024.1080p.part1.rar",
		"Film.2024.1080p.nfo", "Film.2024.1080p.part2.rar", "Film.2024.1080p-sample.mkv"}
	files, fetch := postAs(t, posted, subjects, subjects, 256)
	files[1].Gap, files[1].IDs = 2, nil // a par2 the NZB lacks a part of: nobody reads it
	r, err := fromNZB(context.Background(), fetch, files, "Film.2024.1080p")
	if err != nil {
		t.Fatal(err)
	}
	if r.Name != "Film.2024.1080p.mkv" || r.Size != int64(len(file)) || len(r.Volumes) != 3 {
		t.Fatalf("%s %d bytes, %d volumes", r.Name, r.Size, len(r.Volumes))
	}
	if got := readAll(t, r, fetch, 0, -1); !bytes.Equal(got, file) {
		t.Fatal("the file read back differs")
	}
}

func TestFromNZBOrdersBySubjectWhenYEncNamesAreRandom(t *testing.T) {
	file := make([]byte, 7000)
	rand.New(rand.NewSource(5)).Read(file)
	vols := filmVolumes(file)
	posted := [][]byte{vols[1], vols[0], vols[2]}
	subjects := []string{"Film.r00", "Film.rar", "Film.r01"}
	random := []string{"q8Zk2", "Lm03x", "aa91B"}
	files, fetch := postAs(t, posted, subjects, random, 512)
	r, err := fromNZB(context.Background(), fetch, files, "Film.2024.1080p")
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, r, fetch, 0, -1); !bytes.Equal(got, file) {
		t.Fatal("the file read back differs")
	}
}

func TestFromNZBNamesAVideoPostedUnderARandomName(t *testing.T) {
	file := append([]byte{0x1a, 0x45, 0xdf, 0xa3}, make([]byte, 5000)...)
	rand.New(rand.NewSource(6)).Read(file[4:])
	par2 := append([]byte("PAR2\x00PKT"), bytes.Repeat([]byte{1}, 100)...)
	files, fetch := postAs(t, [][]byte{par2, file}, []string{"kR2pQ9", "Zx81mW"}, []string{"kR2pQ9", "Zx81mW"}, 700)
	r, err := fromNZB(context.Background(), fetch, files, "Show.S01E02.1080p.WEB-DL-GRP")
	if err != nil {
		t.Fatal(err)
	}
	if r.Name != "Show.S01E02.1080p.WEB-DL-GRP.mkv" || r.Size != int64(len(file)) {
		t.Fatalf("%s %d bytes", r.Name, r.Size)
	}
	if got := readAll(t, r, fetch, 1000, 2000); !bytes.Equal(got, file[1000:3000]) {
		t.Fatal("a range read back differs")
	}
}

func TestFromNZBRefusesWhatItCannotPlaceOrRead(t *testing.T) {
	file := make([]byte, 7000)
	vols := filmVolumes(file)
	mkv := append([]byte{0x1a, 0x45, 0xdf, 0xa3}, make([]byte, 600)...)
	cases := map[string]struct {
		posted   [][]byte
		subjects []string
		ynames   []string
		gap      int // index of a file the NZB lacks a part of, -1 for none
		want     string
	}{
		"random volume names": {vols, []string{"a1", "b2", "c3"}, []string{"a1", "b2", "c3"}, -1, "named at random"},
		"two sets": {append(append([][]byte{}, vols...), vols[0]), []string{"A.part1.rar", "A.part2.rar", "A.part3.rar", "B.part1.rar"},
			[]string{"A.part1.rar", "A.part2.rar", "A.part3.rar", "B.part1.rar"}, -1, "2 RAR sets"},
		"a volume lacks a part": {vols, []string{"F.part1.rar", "F.part2.rar", "F.part3.rar"},
			[]string{"F.part1.rar", "F.part2.rar", "F.part3.rar"}, 1, "lacks part"},
		"two videos": {[][]byte{mkv, mkv}, []string{"x1", "x2"}, []string{"x1", "x2"}, -1, "2 videos"},
		"a 7z":       {[][]byte{append([]byte("7z\xbc\xaf\x27\x1c"), make([]byte, 50)...)}, []string{"r4nd"}, []string{"r4nd"}, -1, "7z archive"},
		"a missing volume": {vols[:2], []string{"F.part1.rar", "F.part2.rar"}, []string{"F.part1.rar", "F.part2.rar"}, -1,
			"continue"},
	}
	for name, c := range cases {
		files, fetch := postAs(t, c.posted, c.subjects, c.ynames, 256)
		if c.gap >= 0 {
			files[c.gap].Gap, files[c.gap].IDs = 2, nil
		}
		_, err := fromNZB(context.Background(), fetch, files, "Film")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error with %q", name, err, c.want)
		}
	}
}

func TestParseNZBFilesMarksAGap(t *testing.T) {
	nzb := `<?xml version="1.0" encoding="utf-8"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">
<file subject="&quot;a.par2&quot;"><segments><segment number="1">a1@x</segment><segment number="3">a3@x</segment></segments></file>
<file subject="&quot;a.mkv&quot;"><segments><segment number="2">&lt;b2@x&gt;</segment><segment number="1">b1@x</segment></segments></file>
</nzb>`
	files, err := ParseNZBFiles(strings.NewReader(nzb))
	if err != nil || len(files) != 2 || files[0].Gap != 2 || files[0].IDs != nil ||
		strings.Join(files[1].IDs, ",") != "b1@x,b2@x" || files[1].Gap != 0 {
		t.Fatalf("%v %+v", err, files)
	}
	if _, err := ParseNZB(strings.NewReader(nzb)); err == nil {
		t.Fatal("ParseNZB took a file with a gap")
	}
}

// Volumes named at random in both the yEnc names and the subjects are ordered by the numbers
// their own headers give: a RAR5 main header, a RAR4 end-of-archive block (in the volume's
// last article). A set whose headers number nothing stays refused.
func TestFromNZBOrdersRandomNamesByTheHeaders(t *testing.T) {
	file := make([]byte, 7000)
	rand.New(rand.NewSource(31)).Read(file)
	chunks := [][]byte{file[:3000], file[3000:6000], file[6000:]}
	random := []string{"q8Zk2", "Lm03x", "aa91B"}
	for _, kind := range []string{"rar5", "rar4", "none"} {
		var vols [][]byte
		for i, c := range chunks {
			before, after := i > 0, i < len(chunks)-1
			switch kind {
			case "rar5":
				vols = append(vols, rar5VolumeAt("Film.2024.1080p.mkv", len(file), c, before, after, 0, i))
			case "rar4":
				vols = append(vols, rar4VolumeAt("Film.2024.1080p.mkv", len(file), c, before, after, 0x30, i))
			default:
				vols = append(vols, rar5Volume("Film.2024.1080p.mkv", len(file), c, before, after, 0))
			}
		}
		posted := [][]byte{vols[2], vols[0], vols[1]}
		names := []string{random[2], random[0], random[1]}
		files, fetch := postAs(t, posted, []string{"x1", "x2", "x3"}, names, 512)
		r, err := fromNZB(context.Background(), fetch, files, "Film.2024.1080p")
		if kind == "none" {
			if err == nil || !strings.Contains(err.Error(), "named at random") {
				t.Fatalf("unnumbered volumes: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		if got := readAll(t, r, fetch, 0, -1); !bytes.Equal(got, file) {
			t.Fatalf("%s: the file read back differs", kind)
		}
	}
}
