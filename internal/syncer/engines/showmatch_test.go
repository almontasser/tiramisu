package engines

import (
	"io"
	"log"
	"testing"
)

var doctorWho = []string{"Doctor Who"}

// Live 2026-12-04: single-episode Doctor Who S22 torrents whose video files carry
// obfuscated names were refused as another show's. A name with no episode marker says
// nothing about the show; the release name (already checked) decides.
func TestFilesMatchShowObfuscatedNamesFallBackToRelease(t *testing.T) {
	for _, files := range [][]string{
		{"Doctor.Who.s22e12.1080p.BluRay.DTSHD.MA2.0.H.264-NTb[TGx]/unpack.mkv"},
		{"unpack.mkv"},
		{"Doctor Who s22e13 1080p BluRay DTSHD MA2 0 H 264-NTb/59a88c4e6dd54ed8bc5be3e73f3089d0.eztv.re.mkv"},
		{"59a88c4e6dd54ed8bc5be3e73f3089d0.eztv.re.mkv"},
	} {
		matched, decidable := filesMatchShow(files, doctorWho)
		if !matched || decidable {
			t.Errorf("%v: matched=%v decidable=%v, want accepted and undecidable", files, matched, decidable)
		}
	}
}

// The check's purpose stays: files named for another show are refused.
func TestFilesMatchShowRefusesAnotherShow(t *testing.T) {
	for _, files := range [][]string{
		{"Black.Clover.S01E05.mkv", "Black.Clover.S01E06.mkv"},
		{"Black Clover 1x05.mkv"},
		{"Black Clover - 05 (1080p).mkv"},
		{"WWE.NXT.2026.11.17.1080p.mkv"},
		// an obfuscated file beside a named one: the named one decides
		{"unpack.mkv", "Black.Clover.S01E05.mkv"},
	} {
		matched, decidable := filesMatchShow(files, doctorWho)
		if matched || !decidable {
			t.Errorf("%v: matched=%v decidable=%v, want refused and decidable", files, matched, decidable)
		}
	}
}

func TestFilesMatchShowNamedFilesAsBefore(t *testing.T) {
	for _, files := range [][]string{
		{"Doctor.Who.S22E12.mkv"},
		{"Doctor.Who.1963.S22E12.1080p.mkv"},
		// a mixed torrent: the obfuscated sample is ignored, the named file decides
		{"sample/unpack.mkv", "Doctor.Who.S22E12.mkv"},
	} {
		matched, decidable := filesMatchShow(files, doctorWho)
		if !matched || !decidable {
			t.Errorf("%v: matched=%v decidable=%v, want matched and decidable", files, matched, decidable)
		}
	}
	// a bare episode name has no prefix: undecidable, as before
	if matched, decidable := filesMatchShow([]string{"E01.mkv", "S22E12.mkv"}, doctorWho); !matched || decidable {
		t.Errorf("bare names: matched=%v decidable=%v", matched, decidable)
	}
}

func TestShowMatcherAcceptsObfuscatedLiveTorrent(t *testing.T) {
	s := &ShowSearcher{engine: &TVGoEngine{logger: log.New(io.Discard, "", 0)}}
	release := "Doctor.Who.s22e12.1080p.BluRay.DTSHD.MA2.0.H.264-NTb[TGx]"
	check := s.ShowMatcher("Doctor Who", doctorWho, release)
	if err := check([]string{release + "/unpack.mkv", release + "/NTb.nfo"}); err != nil {
		t.Errorf("live torrent refused: %v", err)
	}
	if err := check([]string{"Black.Clover.S01E05.mkv"}); err == nil {
		t.Errorf("another show's file accepted")
	}
}
