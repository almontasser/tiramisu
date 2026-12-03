package usenet

import (
	"encoding/xml"
	"fmt"
	"io"
	"sort"
	"strings"

	"golang.org/x/text/encoding/charmap"
)

// NZBFile is one posted file: its subject and its articles in part order.
type NZBFile struct {
	Subject string
	IDs     []string
	Gap     int // ParseNZBFiles: the first part the NZB lacks (IDs then nil), 0 for none
}

// ParseNZB reads an NZB. A file whose part numbers are not 1..n without a gap is refused:
// the missing part would be a hole in the file.
func ParseNZB(r io.Reader) ([]NZBFile, error) {
	files, err := ParseNZBFiles(r)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if f.Gap > 0 {
			return nil, fmt.Errorf("nzb: %s lacks part %d", f.Subject, f.Gap)
		}
	}
	return files, nil
}

// ParseNZBFiles reads an NZB, marking each file with a gap in its parts rather than refusing
// the NZB: an indexer's NZB often lacks a part of a par2 or sample nobody reads.
func ParseNZBFiles(r io.Reader) ([]NZBFile, error) {
	var doc struct {
		Files []struct {
			Subject  string `xml:"subject,attr"`
			Segments []struct {
				Number int    `xml:"number,attr"`
				ID     string `xml:",chardata"`
			} `xml:"segments>segment"`
		} `xml:"file"`
	}
	dec := xml.NewDecoder(r)
	// NZBs from Easynews declare iso-8859-1; the subjects may carry its bytes.
	dec.CharsetReader = func(label string, in io.Reader) (io.Reader, error) {
		switch strings.ToLower(label) {
		case "iso-8859-1", "latin1", "latin-1", "us-ascii":
			return charmap.ISO8859_1.NewDecoder().Reader(in), nil
		}
		return nil, fmt.Errorf("nzb: charset %s", label)
	}
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("nzb: %w", err)
	}
	var out []NZBFile
	for _, f := range doc.Files {
		segs := f.Segments
		sort.Slice(segs, func(i, j int) bool { return segs[i].Number < segs[j].Number })
		file := NZBFile{Subject: f.Subject, IDs: make([]string, len(segs))}
		for i, s := range segs {
			if s.Number != i+1 {
				file.Gap, file.IDs = i+1, nil
				break
			}
			file.IDs[i] = strings.Trim(strings.TrimSpace(s.ID), "<>")
		}
		out = append(out, file)
	}
	return out, nil
}
