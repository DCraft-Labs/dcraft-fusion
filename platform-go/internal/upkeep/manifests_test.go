package upkeep

import (
	"maps"
	"math/rand/v2"
	"testing"

	"dcraft/platform/internal/lake/laketest"
)

// The small manifests are joined before the other steps, and what those steps leave behind is still joined after them.
func TestManifestsAreMergedEarly(t *testing.T) {
	w, r := laketest.New(t, 2), rand.New(rand.NewPCG(5, 6))
	for range manyManifests + 5 {
		if err := w.Batch(r, 5, 200); err != nil {
			t.Fatal(err)
		}
	}
	first := &compactResult{}
	early, err := mergeManifests(t.Context(), w.Table(t), first)
	if err != nil || first.MergedManifests < manyManifests {
		t.Fatalf("%d manifests merged, %v", first.MergedManifests, err)
	}
	if rows, _ := laketest.Contents(t, early); !maps.Equal(rows, w.Model) {
		t.Fatal("rows changed")
	}
	if _, tbl := compactAll(t, w); tbl == nil {
		t.Fatal("no table")
	} else if rows, _ := laketest.Contents(t, tbl); !maps.Equal(rows, w.Model) {
		t.Fatal("rows changed by the steps after it")
	}
}
