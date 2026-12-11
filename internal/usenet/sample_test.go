package usenet

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

// Sample takes AltMount's shape per posted file: the first 3 and last 2 articles, and random
// ones between them up to max(5 %, 5); a file of 5 or fewer articles, or 100 %, whole.
func TestSampleIsAltMountsShape(t *testing.T) {
	ids := func(n int, p string) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("%s%d@x", p, i)
		}
		return out
	}
	rnd := rand.New(rand.NewPCG(1, 2))
	r := &Release{Volumes: []Volume{{IDs: ids(1000, "a")}, {IDs: ids(100, "b")}, {IDs: ids(4, "c")}}}
	got := r.Sample(5, rnd)
	if want := (3 + 2 + 50) + (3 + 2 + 5) + 4; len(got) != want {
		t.Fatalf("sample of %d articles; want %d", len(got), want)
	}
	seen := map[string]bool{}
	for _, id := range got {
		if seen[id] {
			t.Fatalf("%s sampled twice", id)
		}
		seen[id] = true
	}
	for _, id := range []string{"a0@x", "a1@x", "a2@x", "a998@x", "a999@x", "b0@x", "b99@x", "c0@x", "c3@x"} {
		if !seen[id] {
			t.Errorf("%s not in the sample", id)
		}
	}
	if all := r.Sample(100, rnd); len(all) != 1104 {
		t.Errorf("100 %%: %d articles; want all 1104", len(all))
	}
}
