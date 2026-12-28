package upkeep

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"testing"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/lake/laketest"
)

// While a reload runs, a merge must not carry old rows over into files that look new.
func TestMergeDuringReload(t *testing.T) {
	for _, version := range []int{2, 3} {
		w, r := laketest.New(t, version), rand.New(rand.NewPCG(3, uint64(version)))
		batches := func(n int) {
			for range n {
				if err := w.Batch(r, 60, 300); err != nil {
					t.Fatal(err)
				}
			}
		}
		batches(8)
		mark := w.Mark(t)
		old := map[string]bool{}
		for _, f := range planned(t, w) {
			old[f.path] = true
		}
		batches(8)
		res, tbl := compactAll(t, w)
		if after, _ := laketest.Contents(t, tbl); !maps.Equal(after, w.Model) {
			t.Fatalf("format %d: rows changed", version)
		}
		if tbl.CurrentSnapshot().Summary.Properties["dcraft.reload"] != "" {
			t.Fatalf("format %d: a snapshot between the reload's own ones is not marked, so this one must not be", version)
		}
		if res.FilesBefore <= res.FilesAfter {
			t.Fatalf("format %d: the new files should be merged: %+v", version, res)
		}
		kept := 0
		for _, f := range planned(t, w) {
			switch {
			case old[f.path] && f.seq <= mark:
				kept++
			case old[f.path] || f.seq <= mark:
				t.Fatalf("format %d: %s changed sides", version, f.path)
			}
		}
		if kept == 0 {
			t.Fatalf("format %d: the old files are gone", version)
		}
	}
}

// The sink removes old rows only if every snapshot since the reload began is marked.
func TestStampDuringReload(t *testing.T) {
	w, r := laketest.New(t, 3), rand.New(rand.NewPCG(8, 9))
	batch := func() {
		if err := w.Batch(r, 60, 300); err != nil {
			t.Fatal(err)
		}
	}
	batch()
	want := fmt.Sprint(w.Mark(t))
	stamp := func() string { return w.Table(t).Stamp(&contract.Job{ID: "j", Kind: "compact"})["dcraft.reload"] }
	if got := stamp(); got != want {
		t.Fatalf("directly after the beginning: %q, want %q", got, want)
	}
	batch() // has no mark: it stands for another program
	if got := stamp(); got != "" {
		t.Fatalf("after another program: %q", got)
	}
}

type plannedFile struct {
	path string
	seq  int64
}

func planned(t *testing.T, w *laketest.Writer) (out []plannedFile) {
	t.Helper()
	tasks, err := w.Table(t).Scan().PlanFiles(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		out = append(out, plannedFile{task.File.FilePath(), *task.DataSequenceNumber})
	}
	return out
}
