package upkeep

import (
	"context"
	"encoding/binary"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"testing"
	"time"

	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/lake/laketest"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
)

func small(t *testing.T, bytes int64) {
	before := sortBytes
	sortBytes = bytes
	t.Cleanup(func() { sortBytes = before })
}

func overlapOf(t *testing.T, tbl *lake.Table) (files, sorted, most int) {
	t.Helper()
	live, _, err := tbl.Files(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	tasks := live.Tasks()
	for _, f := range tasks {
		if id := f.File.SortOrderID(); id != nil && *id != 0 {
			sorted++
		}
	}
	return len(tasks), sorted, overlap(tasks, 1, comparerOf(iceberg.PrimitiveTypes.Int64))
}

// A cold table ends up in files whose ranges do not overlap, and holds the same rows with the same row ids.
func TestColdFilesAreSorted(t *testing.T) {
	small(t, 8<<10)
	for _, version := range []int{2, 3} {
		t.Run(fmt.Sprint("v", version), func(t *testing.T) {
			t.Parallel()
			ctx, r := context.Background(), rand.New(rand.NewPCG(3, 4))
			w := laketest.New(t, version)
			for range 12 {
				if err := w.Batch(r, 900, 6000); err != nil {
					t.Fatal(err)
				}
			}
			tbl := w.Table(t)
			_, ids := laketest.Contents(t, tbl)
			cfg := testSettings()
			cfg.SortBy, cfg.ColdBefore = []string{"ID"}, tbl.Metadata().LastSequenceNumber()
			res := &compactResult{}
			var err error
			if tbl, err = convertPositions(ctx, testJob, tbl, res); err != nil {
				t.Fatal(err)
			}
			if tbl, err = convertDeletes(ctx, testJob, tbl, cfg.MaxKeys, res); err != nil {
				t.Fatal(err)
			}
			if tbl, err = arrange(ctx, testJob, tbl, cfg, res); err != nil {
				t.Fatal(err)
			}
			files, sorted, most := overlapOf(t, tbl)
			t.Logf("%d files, %d sorted, at most %d overlap; %+v", files, sorted, most, res)
			if files == 0 || sorted != files || most > 2 || len(res.Notes) > 0 {
				t.Fatal("the files are not in order")
			}
			got, idsAfter := laketest.Contents(t, tbl)
			if !maps.Equal(got, w.Model) || (version == 3 && !maps.Equal(ids, idsAfter)) {
				t.Fatal("the rows changed")
			}
			if tbl.Metadata().DefaultSortOrder() != table.UnsortedSortOrderID {
				t.Fatal("the order became the table's default, so the sink would sort every batch")
			}
			// The next run has nothing to do.
			again := &compactResult{}
			cfg.ColdBefore = tbl.Metadata().LastSequenceNumber()
			if _, err = arrange(ctx, testJob, tbl, cfg, again); err != nil || again.FilesBefore > 0 {
				t.Fatalf("rewrote %d files again: %v", again.FilesBefore, err)
			}
			if err := w.Batch(r, 100, 6000); err != nil { // the sink still works
				t.Fatal(err)
			}
		})
	}
}

// While rows arrive only small files are merged, each in order.
func TestHotFilesAreNotRewrittenForTheOrder(t *testing.T) {
	ctx, r := context.Background(), rand.New(rand.NewPCG(5, 6))
	w := laketest.New(t, 3)
	cfg := testSettings()
	cfg.SortBy = []string{"id"}
	total := 0
	for round := range 3 {
		for range 6 {
			if err := w.Batch(r, 300, 30000); err != nil {
				t.Fatal(err)
			}
		}
		tbl, res := w.Table(t), &compactResult{}
		cfg.ColdBefore = tbl.Metadata().LastSequenceNumber() - 3 // the newest files are younger
		tbl, err := arrange(ctx, testJob, tbl, cfg, res)
		if err != nil {
			t.Fatal(err)
		}
		if res.SortedFiles == 0 || res.FilesBefore > 7 {
			t.Fatalf("round %d: %+v", round, res)
		}
		if got, _ := laketest.Contents(t, tbl); !maps.Equal(got, w.Model) {
			t.Fatal("the rows changed")
		}
		total += res.FilesBefore
	}
	if total > 21 {
		t.Fatal("too many files were rewritten")
	}
}

func TestOrderThatCannotBeMade(t *testing.T) {
	ctx, r := context.Background(), rand.New(rand.NewPCG(5, 6))
	w := laketest.New(t, 3)
	for range 6 {
		if err := w.Batch(r, 50, 300); err != nil {
			t.Fatal(err)
		}
	}
	cfg := testSettings()
	cfg.SortBy = []string{"gone"}
	res := &compactResult{}
	tbl, err := arrange(ctx, testJob, w.Table(t), cfg, res)
	if err != nil || len(res.Notes) != 1 || res.FilesBefore == 0 || res.SortedFiles > 0 {
		t.Fatalf("%+v, %v", res, err)
	}
	if got, _ := laketest.Contents(t, tbl); !maps.Equal(got, w.Model) {
		t.Fatal("the rows changed")
	}
}

func TestCompareBounds(t *testing.T) {
	i32 := func(v int32) []byte { return binary.LittleEndian.AppendUint32(nil, uint32(v)) }
	i64 := func(v int64) []byte { return binary.LittleEndian.AppendUint64(nil, uint64(v)) }
	f64 := func(v float64) []byte { return i64(int64(math.Float64bits(v))) }
	dec := func(v int64) []byte {
		b, err := iceberg.DecimalLiteral{Val: decimal128.FromI64(v), Scale: 2}.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	money, err := iceberg.DecimalTypeOf(12, 2)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		typ  iceberg.Type
		a, b []byte
	}{
		{iceberg.PrimitiveTypes.Int32, i32(-5), i32(3)}, {iceberg.PrimitiveTypes.Int64, i32(-5), i64(1 << 40)},
		{iceberg.PrimitiveTypes.Float64, f64(-2.5), f64(1)}, {iceberg.PrimitiveTypes.String, []byte("a"), []byte("b")},
		{money, dec(-70000), dec(-3)}, {money, dec(5), dec(70000)},
		{money, dec(-1), dec(0)},
	} {
		if f := comparerOf(c.typ); f(c.a, c.b) >= 0 || f(c.b, c.a) <= 0 || f(c.a, c.a) != 0 {
			t.Errorf("%s: %x and %x", c.typ, c.a, c.b)
		}
	}
	if comparerOf(iceberg.PrimitiveTypes.Bool) != nil || comparerOf(iceberg.PrimitiveTypes.Binary) != nil {
		t.Error("types without a useful order")
	}
}

func TestSnapshotLimit(t *testing.T) {
	var all []table.Snapshot
	for i := range 100 { // one a minute
		all = append(all, table.Snapshot{SnapshotID: int64(i), TimestampMs: time.Now().Add(-time.Duration(i) * time.Minute).UnixMilli()})
	}
	day := 24 * time.Hour
	if at := (settings{KeepSnapshots: 5}).cutAt(all, day); at != day {
		t.Error("without a limit nothing changes", at)
	}
	if at := (settings{KeepSnapshots: 5, MaxSnapshots: 200}).cutAt(all, day); at != day {
		t.Error("below the limit nothing changes", at)
	}
	if at := (settings{KeepSnapshots: 5, MaxSnapshots: 30}).cutAt(all, day); at < 29*time.Minute || at > 30*time.Minute {
		t.Error("the 30 newest stay", at)
	}
	if at := (settings{KeepSnapshots: 50, MaxSnapshots: 30}).cutAt(all, day); at < 49*time.Minute || at > 50*time.Minute {
		t.Error("keep_snapshots wins", at)
	}
	if at := (settings{KeepSnapshots: 5, MaxSnapshots: 30}).cutAt(all, time.Minute); at != time.Minute {
		t.Error("the age is never longer than keep_days", at)
	}
}
