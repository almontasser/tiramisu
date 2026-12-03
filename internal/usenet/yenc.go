package usenet

import (
	"bytes"
	"fmt"
	"hash/crc32"
	"strconv"
)

// Part is one decoded article: bytes [Begin, End] (1-based, as yEnc counts) of a file of Size.
type Part struct {
	Begin, End int64
	Size       int64
	Name       string // the file's name, from =ybegin
	Data       []byte
}

// decodeYEnc decodes an article body (lines ending in \n, dot-unstuffed). It fails unless the
// data is as long as its =ypart range says and matches its CRC: a damaged part must not be
// served as the file.
func decodeYEnc(body []byte) (Part, error) {
	begin := bytes.Index(body, []byte("=ybegin "))
	if begin < 0 {
		return Part{}, fmt.Errorf("yenc: no =ybegin")
	}
	body = body[begin:]
	line, rest := cutLine(body)
	size, ok := yencInt(line, "size")
	if !ok {
		return Part{}, fmt.Errorf("yenc: =ybegin without size")
	}
	p := Part{Begin: 1, End: size, Size: size}
	if i := bytes.Index(line, []byte(" name=")); i >= 0 {
		p.Name = string(bytes.TrimSpace(line[i+len(" name="):]))
	}
	if bytes.HasPrefix(rest, []byte("=ypart ")) {
		line, rest = cutLine(rest)
		b, ok1 := yencInt(line, "begin")
		e, ok2 := yencInt(line, "end")
		if !ok1 || !ok2 || b < 1 || e < b || e > size {
			return Part{}, fmt.Errorf("yenc: bad =ypart %q", line)
		}
		p.Begin, p.End = b, e
	}
	end := bytes.LastIndex(rest, []byte("\n=yend"))
	var trailer []byte
	switch {
	case end >= 0:
		trailer, _ = cutLine(rest[end+1:])
		rest = rest[:end]
	case bytes.HasPrefix(rest, []byte("=yend")):
		trailer, rest = cutLine(rest)
		rest = nil
	default:
		return Part{}, fmt.Errorf("yenc: no =yend")
	}
	want := p.End - p.Begin + 1
	data := make([]byte, 0, want)
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		switch c {
		case '\r', '\n':
			continue
		case '=':
			i++
			if i == len(rest) {
				return Part{}, fmt.Errorf("yenc: escape at the end of the data")
			}
			c = rest[i] - 64
		}
		data = append(data, c-42)
	}
	if int64(len(data)) != want {
		return Part{}, fmt.Errorf("yenc: %d bytes decoded, the part says %d", len(data), want)
	}
	// pcrc32 covers the part; crc32 the whole file, which a single part is.
	key := "pcrc32"
	if yencField(trailer, key) == nil && p.Begin == 1 && p.End == size {
		key = "crc32"
	}
	if yencField(trailer, key) != nil {
		crc, ok := yencHex(trailer, key)
		if !ok || crc32.ChecksumIEEE(data) != crc {
			return Part{}, fmt.Errorf("yenc: %s mismatch", key)
		}
	}
	p.Data = data
	return p, nil
}

func cutLine(b []byte) (line, rest []byte) {
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		return bytes.TrimRight(b[:i], "\r"), b[i+1:]
	}
	return bytes.TrimRight(b, "\r"), nil
}

// yencField returns the value of key=value in a header line. name= runs to the end of the
// line, so it is never looked up here.
func yencField(line []byte, key string) []byte {
	for _, f := range bytes.Fields(line) {
		if v, ok := bytes.CutPrefix(f, []byte(key+"=")); ok {
			return v
		}
		if bytes.HasPrefix(f, []byte("name=")) {
			break
		}
	}
	return nil
}

func yencInt(line []byte, key string) (int64, bool) {
	n, err := strconv.ParseInt(string(yencField(line, key)), 10, 64)
	return n, err == nil
}

func yencHex(line []byte, key string) (uint32, bool) {
	n, err := strconv.ParseUint(string(yencField(line, key)), 16, 32)
	return uint32(n), err == nil
}
