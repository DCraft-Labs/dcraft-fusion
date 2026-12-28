package upkeep

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/lake/laketest"
	"github.com/apache/iceberg-go"
)

func dated(typ iceberg.Type) iceberg.NestedField {
	return iceberg.NestedField{ID: 3, Name: "made_at", Type: typ}
}

func expired(model map[string]string, before int) (left map[string]string, gone int64) {
	left = maps.Clone(model)
	for id := range model {
		if n, _ := strconv.Atoi(id); n < before {
			delete(left, id)
			gone++
		}
	}
	return left, gone
}

func retainerOf(t *testing.T, tbl *lake.Table, before int) *retainer {
	t.Helper()
	r, err := newRetainer(testJob, testSettings(), tbl, retention{Column: "MADE_AT", Before: laketest.Day(before), Days: 30})
	if err != nil {
		t.Fatal(err)
	}
	r.allowed = func(context.Context) error { return nil }
	return r
}

func TestOldRowsLeave(t *testing.T) {
	for _, c := range []struct {
		version int
		typ     iceberg.Type
	}{{2, iceberg.PrimitiveTypes.Date}, {3, iceberg.PrimitiveTypes.TimestampTz}, {3, iceberg.PrimitiveTypes.TimestampNs}, {2, iceberg.PrimitiveTypes.Timestamp}} {
		t.Run(fmt.Sprint("v", c.version, " ", c.typ), func(t *testing.T) {
			t.Parallel()
			ctx, rnd := context.Background(), rand.New(rand.NewPCG(9, 9))
			w := laketest.New(t, c.version, dated(c.typ))
			if err := w.Batch(rnd, 100, 100); err != nil { // only old rows: this file leaves as a whole
				t.Fatal(err)
			}
			for range 6 {
				if err := w.Batch(rnd, 100, 400); err != nil {
					t.Fatal(err)
				}
			}
			r := retainerOf(t, w.Table(t), 150)
			var ids map[string]int64
			_, gone := expired(w.Model, 150)
			old, err := r.old(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var told int64
			for _, f := range old {
				told += f.rows
			}
			if told != gone {
				t.Fatalf("the preview says %d rows, there are %d", told, gone)
			}
			// A batch comes while files are written: once, before the first commit.
			asked := 0
			r.allowed = func(context.Context) error {
				if asked++; asked == 2 {
					if err := w.Batch(rnd, 60, 400); err != nil {
						t.Error(err)
					}
					_, ids = laketest.Contents(t, w.Table(t))
				}
				return nil
			}
			if err := r.run(ctx); err != nil {
				t.Fatal(err)
			}
			left, _ := expired(w.Model, 150)
			got, idsAfter := laketest.Contents(t, w.Table(t))
			if !maps.Equal(got, left) {
				t.Fatalf("%d rows, want %d: %+v", len(got), len(left), r.res)
			}
			for id, n := range idsAfter {
				if before, ok := ids[id]; ok && before != n {
					t.Fatalf("row %s has another row id", id)
				}
			}
			if r.res.Whole == 0 || r.res.Rewritten == 0 || r.res.Rows < gone || asked < 3 || len(r.res.Notes) > 0 {
				t.Fatalf("%+v, asked %d times", r.res, asked)
			}
			t.Logf("%+v", *r.res)
			// The sink goes on, and the next run finds only what is new.
			w.Model = got
			if err := w.Batch(rnd, 60, 400); err != nil {
				t.Fatal(err)
			}
			if got, _ := laketest.Contents(t, w.Table(t)); !maps.Equal(got, w.Model) {
				t.Fatal("the table and its writer do not agree any more")
			}
		})
	}
}

func TestHoldStopsRetention(t *testing.T) {
	rnd := rand.New(rand.NewPCG(9, 9))
	w := laketest.New(t, 3, dated(iceberg.PrimitiveTypes.Date))
	if err := w.Batch(rnd, 100, 100); err != nil {
		t.Fatal(err)
	}
	for when := 1; when <= 2; when++ { // at the start, and set while files were written
		r, asked := retainerOf(t, w.Table(t), 50), 0
		r.allowed = func(context.Context) error {
			if asked++; asked == when {
				return errors.New("a legal hold")
			}
			return nil
		}
		if err := r.run(context.Background()); err == nil || !strings.Contains(err.Error(), "legal hold") {
			t.Fatal(err)
		}
		if got, _ := laketest.Contents(t, w.Table(t)); !maps.Equal(got, w.Model) || r.res.Rows > 0 {
			t.Fatal("rows were deleted")
		}
	}
}

func TestRetentionRefuses(t *testing.T) {
	w := laketest.New(t, 3, dated(iceberg.PrimitiveTypes.Date))
	tbl, day := w.Table(t), 24*time.Hour
	for want, rule := range map[string]retention{
		"at least the chosen number": {Column: "made_at", Before: time.Now().Add(-29 * day), Days: 30},
		"is not in the table":        {Column: "gone", Before: time.Now().Add(-31 * day), Days: 30},
		"Only a date or a time":      {Column: "id", Before: time.Now().Add(-31 * day), Days: 30},
	} {
		if _, err := newRetainer(testJob, testSettings(), tbl, rule); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", want, err)
		}
	}
	w.Mark(t)
	if _, err := newRetainer(testJob, testSettings(), w.Table(t), retention{Column: "made_at", Before: time.Now().Add(-31 * day), Days: 30}); err == nil || !strings.Contains(err.Error(), "loaded again") {
		t.Error(err)
	}
}

func TestWaste(t *testing.T) {
	ctx, rnd := context.Background(), rand.New(rand.NewPCG(9, 9))
	w := laketest.New(t, 3)
	for range 6 {
		if err := w.Batch(rnd, 60, 200); err != nil {
			t.Fatal(err)
		}
	}
	before, err := wasteOf(ctx, w.Table(t), nil, testSettings())
	if err != nil {
		t.Fatal(err)
	}
	tbl, err := mergeFiles(ctx, testJob, w.Table(t), testSettings(), &compactResult{})
	if err != nil {
		t.Fatal(err)
	}
	folder := strings.TrimPrefix(tbl.Location(), "file://") + "/data/"
	for name, size := range map[string]int{"left-behind.parquet": 1234, "notes.txt": 11} {
		if err := os.WriteFile(folder+name, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	after, err := wasteOf(ctx, w.Table(t), nil, testSettings())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%+v\n%+v", *before, *after)
	if before.Small == 0 || before.Unused > 0 || after.Small > 0 || after.Old <= before.Old || after.Current >= before.Current {
		t.Error("merging turns small files into files of old versions")
	}
	if after.Waiting != 1234 || after.Unused != 0 || after.Other-before.Other != 11 {
		t.Error("young files wait, and foreign files are not ours")
	}
	long := time.Now().Add(-9 * 24 * time.Hour)
	if err := os.Chtimes(folder+"left-behind.parquet", long, long); err != nil {
		t.Fatal(err)
	}
	if after, err = wasteOf(ctx, w.Table(t), nil, testSettings()); err != nil || after.Unused != 1234 || after.UnusedFiles != 1 || after.Waiting != 0 {
		t.Errorf("%+v, %v", after, err)
	}
}
