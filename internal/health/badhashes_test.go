package health

import (
	"os"
	"path/filepath"
	"testing"
)

// The stack's bad-hashes.txt holds a comment line, then "<hash> <what the release holds>".
func TestBadHashesReadsTheFirstField(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bad-hashes.txt")
	body := "# info hash, then what the release really holds\n" +
		"04565D8329A4B62CA7DA9E65D4202C639A4E71FD The Final Days (1989), not the 2026 film\n" +
		"\n  36839fd94c0e36078e6b6e45d47c77fd5e8a93fe\tTrouble Man (1972)\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got := badHashes(p)
	want := []string{"04565d8329a4b62ca7da9e65d4202c639a4e71fd", "36839fd94c0e36078e6b6e45d47c77fd5e8a93fe"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for _, h := range want {
		if !got[h] {
			t.Errorf("%s missing from %v", h, got)
		}
	}
	if len(badHashes("")) != 0 || len(badHashes(filepath.Join(t.TempDir(), "none"))) != 0 {
		t.Error("no file must mean no bad hashes")
	}
}
