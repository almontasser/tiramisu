package usenet

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
)

var (
	rar4Sig = []byte("Rar!\x1a\x07\x00")
	rar5Sig = []byte("Rar!\x1a\x07\x01\x00")

	// ErrNotStreamable is a RAR set whose file cannot be read in place: compressed or encrypted.
	ErrNotStreamable = errors.New("usenet: the archive is compressed or encrypted")

	// ErrStrayArticle is an article that holds another place, or another file, than the one
	// asked for, on every server that answered with one: the posted article is on none of them.
	ErrStrayArticle = errors.New("usenet: a stray article")
)

// rarPart is the first file of one volume and where its bytes lie in the volume.
type rarPart struct {
	Name        string
	DataOffset  int64 // in the volume
	PackSize    int64 // bytes of the file in this volume
	UnpSize     int64 // the whole file
	SplitBefore bool
	SplitAfter  bool
}

// isRAR reports whether a volume starts like a RAR archive.
func isRAR(head []byte) bool { return bytes.HasPrefix(head, rar4Sig) || bytes.HasPrefix(head, rar5Sig) }

// parseRARHead walks a volume's headers, from its first bytes, to its first file. Only a stored
// (uncompressed), unencrypted file is returned: its bytes are the file's, in place.
func parseRARHead(head []byte) (rarPart, error) {
	switch {
	case bytes.HasPrefix(head, rar5Sig):
		return parseRAR5(head[len(rar5Sig):], int64(len(rar5Sig)))
	case bytes.HasPrefix(head, rar4Sig):
		return parseRAR4(head[len(rar4Sig):], int64(len(rar4Sig)))
	}
	return rarPart{}, fmt.Errorf("rar: no signature")
}

var errShortHead = errors.New("rar: headers run past the bytes read")

func parseRAR4(b []byte, base int64) (rarPart, error) {
	for pos := 0; ; {
		if pos+7 > len(b) {
			return rarPart{}, errShortHead
		}
		typ := b[pos+2]
		flags := binary.LittleEndian.Uint16(b[pos+3:])
		size := int(binary.LittleEndian.Uint16(b[pos+5:]))
		if size < 7 || pos+size > len(b) {
			return rarPart{}, errShortHead
		}
		h := b[pos : pos+size]
		switch typ {
		case 0x73: // archive
			if flags&0x0080 != 0 {
				return rarPart{}, fmt.Errorf("%w: the headers are encrypted", ErrNotStreamable)
			}
		case 0x74: // file
			if size < 32 {
				return rarPart{}, fmt.Errorf("rar: short file header")
			}
			pack := int64(binary.LittleEndian.Uint32(h[7:]))
			unp := int64(binary.LittleEndian.Uint32(h[11:]))
			method := h[25]
			nameLen := int(binary.LittleEndian.Uint16(h[26:]))
			nameAt := 32
			if flags&0x0100 != 0 { // large file: high 32 bits follow
				if size < 40 {
					return rarPart{}, fmt.Errorf("rar: short file header")
				}
				pack |= int64(binary.LittleEndian.Uint32(h[32:])) << 32
				unp |= int64(binary.LittleEndian.Uint32(h[36:])) << 32
				nameAt = 40
			}
			if nameAt+nameLen > size {
				return rarPart{}, fmt.Errorf("rar: file name runs past its header")
			}
			if flags&0x0004 != 0 {
				return rarPart{}, fmt.Errorf("%w: the file is encrypted", ErrNotStreamable)
			}
			if method != 0x30 {
				return rarPart{}, fmt.Errorf("%w: RAR4 method 0x%02x, not stored (0x30)", ErrNotStreamable, method)
			}
			name := h[nameAt : nameAt+nameLen]
			if i := bytes.IndexByte(name, 0); i >= 0 { // a Unicode name follows the ASCII one
				name = name[:i]
			}
			return rarPart{Name: string(name), DataOffset: base + int64(pos+size), PackSize: pack, UnpSize: unp,
				SplitBefore: flags&0x0001 != 0, SplitAfter: flags&0x0002 != 0}, nil
		case 0x7b: // end of archive
			return rarPart{}, fmt.Errorf("rar: no file in the volume")
		}
		next := size
		if flags&0x8000 != 0 && typ != 0x74 { // a block with data after its header
			if size < 11 {
				return rarPart{}, errShortHead
			}
			next += int(binary.LittleEndian.Uint32(h[7:]))
		}
		pos += next
	}
}

func vint(b []byte, p *int) (uint64, error) {
	var v uint64
	for shift := 0; shift < 64; shift += 7 {
		if *p >= len(b) {
			return 0, errShortHead
		}
		c := b[*p]
		*p++
		v |= uint64(c&0x7f) << shift
		if c&0x80 == 0 {
			return v, nil
		}
	}
	return 0, fmt.Errorf("rar: bad number")
}

func parseRAR5(b []byte, base int64) (rarPart, error) {
	for pos := 0; ; {
		p := pos + 4 // header CRC32
		hsize, err := vint(b, &p)
		if err != nil {
			return rarPart{}, err
		}
		end := p + int(hsize)
		if hsize == 0 || end > len(b) {
			return rarPart{}, errShortHead
		}
		typ, err := vint(b[:end], &p)
		if err != nil {
			return rarPart{}, err
		}
		flags, err := vint(b[:end], &p)
		if err != nil {
			return rarPart{}, err
		}
		var extraSize, dataSize uint64
		if flags&0x01 != 0 {
			if extraSize, err = vint(b[:end], &p); err != nil {
				return rarPart{}, err
			}
		}
		if flags&0x02 != 0 {
			if dataSize, err = vint(b[:end], &p); err != nil {
				return rarPart{}, err
			}
		}
		switch typ {
		case 4: // archive encryption
			return rarPart{}, fmt.Errorf("%w: the headers are encrypted", ErrNotStreamable)
		case 2: // file
			fflags, err := vint(b[:end], &p)
			if err != nil {
				return rarPart{}, err
			}
			unp, err := vint(b[:end], &p)
			if err != nil {
				return rarPart{}, err
			}
			if _, err = vint(b[:end], &p); err != nil { // attributes
				return rarPart{}, err
			}
			if fflags&0x02 != 0 {
				p += 4 // mtime
			}
			if fflags&0x04 != 0 {
				p += 4 // data CRC32
			}
			comp, err := vint(b[:end], &p)
			if err != nil {
				return rarPart{}, err
			}
			if _, err = vint(b[:end], &p); err != nil { // host OS
				return rarPart{}, err
			}
			nameLen, err := vint(b[:end], &p)
			if err != nil {
				return rarPart{}, err
			}
			if p+int(nameLen) > end {
				return rarPart{}, fmt.Errorf("rar: file name runs past its header")
			}
			name := string(b[p : p+int(nameLen)])
			if m := (comp >> 7) & 7; m != 0 {
				return rarPart{}, fmt.Errorf("%w: RAR5 method %d, not stored (0)", ErrNotStreamable, m)
			}
			if rar5Encrypted(b[end-int(extraSize) : end]) {
				return rarPart{}, fmt.Errorf("%w: the file is encrypted", ErrNotStreamable)
			}
			return rarPart{Name: name, DataOffset: base + int64(end), PackSize: int64(dataSize), UnpSize: int64(unp),
				SplitBefore: flags&0x08 != 0, SplitAfter: flags&0x10 != 0}, nil
		case 5: // end of archive
			return rarPart{}, fmt.Errorf("rar: no file in the volume")
		}
		pos = end + int(dataSize)
	}
}

// rar5Encrypted reports a file encryption record (type 1) in a file header's extra area.
func rar5Encrypted(extra []byte) bool {
	for p := 0; p < len(extra); {
		size, err := vint(extra, &p)
		if err != nil || size == 0 {
			return false
		}
		next := p + int(size)
		typ, err := vint(extra, &p)
		if err != nil {
			return false
		}
		if typ == 1 {
			return true
		}
		p = next
	}
	return false
}

// rar5VolumeNumber reads a RAR5 volume's place from its main archive header, the first
// header after the signature: the volume number field (1 for the second volume, 2 for the
// third), absent for the first (rarlab's RAR 5.0 archive format, main archive header).
func rar5VolumeNumber(head []byte) (int, bool) {
	if !bytes.HasPrefix(head, rar5Sig) {
		return 0, false
	}
	b := head[len(rar5Sig):]
	p := 4 // header CRC32
	hsize, err := vint(b, &p)
	if err != nil {
		return 0, false
	}
	end := p + int(hsize)
	if hsize == 0 || end > len(b) {
		return 0, false
	}
	typ, err := vint(b[:end], &p)
	if err != nil || typ != 1 {
		return 0, false
	}
	flags, err := vint(b[:end], &p)
	if err != nil {
		return 0, false
	}
	if flags&0x01 != 0 {
		if _, err = vint(b[:end], &p); err != nil {
			return 0, false
		}
	}
	if flags&0x02 != 0 {
		if _, err = vint(b[:end], &p); err != nil {
			return 0, false
		}
	}
	aflags, err := vint(b[:end], &p)
	if err != nil || aflags&0x01 == 0 { // not a volume
		return 0, false
	}
	if aflags&0x02 == 0 {
		return 0, true
	}
	n, err := vint(b[:end], &p)
	if err != nil {
		return 0, false
	}
	return int(n), true
}

// rar4VolumeNumber reads a RAR4 volume's number from the end-of-archive block that closes it
// (tail: the volume's last bytes), when the block stores one (flag 0x0008, after the data
// CRC of flag 0x0002; rarlab's technote, ENDARC_HEAD). The block is found by its type and
// confirmed by its header CRC (the low 16 bits of the CRC32 of the header from its type on).
func rar4VolumeNumber(tail []byte) (int, bool) {
	for i := len(tail) - 7; i >= 0 && i >= len(tail)-64; i-- {
		if tail[i+2] != 0x7b {
			continue
		}
		size := int(binary.LittleEndian.Uint16(tail[i+5:]))
		if size < 7 || i+size > len(tail) || len(tail)-(i+size) > 7 { // 7: EARC_REVSPACE
			continue
		}
		h := tail[i : i+size]
		if uint16(crc32.ChecksumIEEE(h[2:])) != binary.LittleEndian.Uint16(h) {
			continue
		}
		flags := binary.LittleEndian.Uint16(h[3:])
		if flags&0x0008 == 0 {
			return 0, false
		}
		at := 7
		if flags&0x0002 != 0 {
			at += 4
		}
		if at+2 > size {
			return 0, false
		}
		return int(binary.LittleEndian.Uint16(h[at:])), true
	}
	return 0, false
}
