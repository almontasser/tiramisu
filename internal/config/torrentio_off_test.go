package config

import "testing"

// An empty torrentio_url turns Torrentio off, so it must stay empty through a load, a patch and
// a save; a document without the key keeps the default.
func TestEmptyTorrentioURLSurvives(t *testing.T) {
	c, err := Resolve([]byte(`{}`), Env{})
	if err != nil {
		t.Fatal(err)
	}
	if c.TorrentioURL == "" {
		t.Fatal("a document without torrentio_url must keep the default URL")
	}
	next, err := c.Patch([]byte(`{"torrentio_url":""}`))
	if err != nil {
		t.Fatal(err)
	}
	if next.TorrentioURL != "" {
		t.Fatalf("patch: got %q", next.TorrentioURL)
	}
	doc, err := Document(next)
	if err != nil {
		t.Fatal(err)
	}
	back, err := Resolve(doc, Env{})
	if err != nil {
		t.Fatal(err)
	}
	if back.TorrentioURL != "" {
		t.Fatalf("saved and loaded: got %q", back.TorrentioURL)
	}
	if again, _ := Canonical(doc); string(again) != string(doc) {
		t.Error("the canonical form changed the document")
	}
}
