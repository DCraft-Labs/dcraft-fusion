package upkeep

import (
	"context"
	"maps"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/lake/laketest"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
)

var testJob = &contract.Job{ID: "j", Kind: "compact"}

func testSettings() settings {
	return settings{TargetFileMB: 1, KeepSnapshots: 5, KeepDays: 0, MaxKeys: 1000}
}

func compactAll(t *testing.T, w *laketest.Writer) (*compactResult, *lake.Table) {
	t.Helper()
	ctx, res := context.Background(), &compactResult{}
	tbl, err := convertPositions(ctx, testJob, w.Table(t), res)
	if err == nil {
		tbl, err = convertDeletes(ctx, testJob, tbl, 1000, res)
	}
	if err == nil {
		tbl, err = mergeFiles(ctx, testJob, tbl, testSettings(), res)
	}
	if err == nil {
		tbl, err = mergeManifests(ctx, tbl, res)
	}
	if err != nil {
		t.Fatal(err)
	}
	return res, tbl
}

func TestMergeKeepsRowsAndIDs(t *testing.T) {
	w, r := laketest.New(t, 3), rand.New(rand.NewPCG(1, 2))
	for round := range 6 {
		for range 8 {
			if err := w.Batch(r, 60, 300); err != nil {
				t.Fatal(err)
			}
		}
		before, ids := laketest.Contents(t, w.Table(t))
		res, tbl := compactAll(t, w)
		after, idsAfter := laketest.Contents(t, tbl)
		if !maps.Equal(before, w.Model) || !maps.Equal(after, w.Model) || !maps.Equal(ids, idsAfter) {
			t.Fatalf("round %d: rows or row ids changed", round)
		}
		if res.FilesBefore < 5 || res.SkippedGroups > 0 {
			t.Fatalf("round %d: %+v", round, res)
		}
	}
}

// The sink writes vectors for the very files that are being merged.
func TestMergeWhileVectorsArrive(t *testing.T) {
	w, r := laketest.New(t, 3), rand.New(rand.NewPCG(3, 4))
	for range 10 {
		if err := w.Batch(r, 60, 300); err != nil {
			t.Fatal(err)
		}
	}
	stop, wg := make(chan struct{}), sync.WaitGroup{}
	var failed error
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(150 * time.Millisecond):
			}
			if failed = w.Batch(r, 40, 300); failed != nil {
				return
			}
		}
	})
	var total compactResult
	for end := time.Now().Add(40 * time.Second); time.Now().Before(end); {
		res, _ := compactAll(t, w)
		total.MovedDeletes += res.MovedDeletes
		total.FilesBefore += res.FilesBefore
		total.SkippedGroups += res.SkippedGroups
	}
	close(stop)
	wg.Wait()
	if failed != nil {
		t.Fatal(failed)
	}
	got, _ := laketest.Contents(t, w.Table(t))
	if !maps.Equal(got, w.Model) {
		t.Fatalf("%d rows, want %d, or other values", len(got), len(w.Model))
	}
	t.Logf("%d batches, %d of them retried, %+v", w.Rounds, w.Retries, total)
	if total.MovedDeletes == 0 || total.SkippedGroups > 0 {
		t.Fatal("no deletes had to follow their rows, or groups were skipped")
	}
}

// Format 2 position deletes become vectors after the upgrade, and the sink goes on with vectors.
func TestUpgradeConvertsPositionDeletes(t *testing.T) {
	ctx := context.Background()
	w, r := laketest.New(t, 2), rand.New(rand.NewPCG(5, 6))
	for range 8 {
		if err := w.Batch(r, 60, 300); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := convertDeletes(ctx, testJob, w.Table(t), 1000, &compactResult{}); err != nil {
		t.Fatal(err)
	}
	if s, _, err := w.Table(t).Files(ctx); err != nil || len(s.PerFile) == 0 || len(s.Equality) > 0 {
		t.Fatal("format 2 should have position deletes now", err)
	}
	tbl, err := w.Table(t).Commit(ctx, func(_ context.Context, _ *lake.Table, tx *table.Transaction) error { return tx.UpgradeFormatVersion(3) })
	if err != nil {
		t.Fatal(err)
	}
	res := &compactResult{}
	if tbl, err = convertPositions(ctx, testJob, tbl, res); err != nil {
		t.Fatal(err)
	}
	s, _, err := tbl.Files(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for path, files := range s.PerFile {
		if len(files) != 1 || !lake.IsVector(files[0]) {
			t.Fatalf("%s has %d delete files after the conversion", path, len(files))
		}
	}
	for range 5 {
		if got, _ := laketest.Contents(t, w.Table(t)); !maps.Equal(got, w.Model) {
			t.Fatal("rows changed")
		}
		if err := w.Batch(r, 60, 300); err != nil {
			t.Fatal(err)
		}
	}
	after, _ := compactAll(t, w)
	if got, _ := laketest.Contents(t, w.Table(t)); !maps.Equal(got, w.Model) || after.SkippedGroups > 0 || after.FilesBefore == 0 {
		t.Fatalf("after merging: %+v", after)
	}
}

// Batches always arrive between reading the files and replacing them, also for files that were merged before.
func TestDeletesFollowTheirRows(t *testing.T) {
	ctx := context.Background()
	w, r := laketest.New(t, 3), rand.New(rand.NewPCG(7, 8))
	moved := 0
	for round := range 8 {
		for range 6 {
			if err := w.Batch(r, 60, 300); err != nil {
				t.Fatal(err)
			}
		}
		tbl := w.Table(t)
		base, _, err := tbl.Files(ctx)
		if err != nil {
			t.Fatal(err)
		}
		groups, _, err := groupsToMerge(tbl, base, testSettings())
		if err != nil {
			t.Fatal(err)
		}
		var ready []merged
		for _, g := range groups {
			out, err := table.ExecuteCompactionGroup(ctx, tbl.Table, g.CompactionTaskGroup, table.WithCompactionTargetFileSize(1<<20))
			if err != nil {
				t.Fatal(err)
			}
			ready = append(ready, merged{out, movesOf(base, g.CompactionTaskGroup, out)})
		}
		for range 3 {
			if err := w.Batch(r, 50, 300); err != nil {
				t.Fatal(err)
			}
		}
		_, ids := laketest.Contents(t, w.Table(t))
		res := &compactResult{}
		tbl, err = swapFiles(ctx, testJob, tbl, base, base.Settled(), ready, res, nil)
		if err != nil {
			t.Fatal(err)
		}
		got, idsAfter := laketest.Contents(t, tbl)
		if !maps.Equal(got, w.Model) || !maps.Equal(ids, idsAfter) || res.SkippedGroups > 0 || res.FilesBefore == 0 {
			t.Fatalf("round %d: %d rows, want %d, or other values or ids: %+v", round, len(got), len(w.Model), res)
		}
		moved += res.MovedDeletes
	}
	if moved < 8 {
		t.Fatalf("deletes followed their rows %d times", moved)
	}
}

// The sink fell back to equality deletes and then went on with vectors, while the former are converted.
func TestConvertWhileVectorsArrive(t *testing.T) {
	ctx := context.Background()
	w, r := laketest.New(t, 3), rand.New(rand.NewPCG(9, 10))
	late := 0
	for round := range 8 {
		for i := range 6 {
			w.Equality = i%2 == 1
			if err := w.Batch(r, 60, 300); err != nil {
				t.Fatal(err)
			}
		}
		w.Equality = false
		tbl := w.Table(t)
		s, store, err := tbl.Files(ctx)
		if err != nil {
			t.Fatal(err)
		}
		batch, _ := oldestDeletes(s.Equality, s.Seq, 100_000)
		files, err := resolve(ctx, tbl, s, store.(iceio.WriteFileIO), batch, lake.DefaultRoom)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := w.Batch(r, 40, 300); err != nil {
				t.Fatal(err)
			}
		}
		now, _, err := w.Table(t).Files(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if !now.SameDeletes(f.target.FilePath(), f.old) {
				late++
			}
		}
		if tbl, err = swapDeletes(ctx, testJob, tbl, s, batch, files, &compactResult{}); err != nil {
			t.Fatal(err)
		}
		if s, _, err = tbl.Files(ctx); err != nil || len(s.Equality) > 0 {
			t.Fatal("equality deletes are left", err)
		}
		if got, _ := laketest.Contents(t, tbl); !maps.Equal(got, w.Model) {
			t.Fatalf("round %d: %d rows, want %d, or other values", round, len(got), len(w.Model))
		}
	}
	if late == 0 {
		t.Fatal("no vector arrived for a file that was being converted")
	}
}
