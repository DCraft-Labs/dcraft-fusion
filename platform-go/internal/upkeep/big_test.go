package upkeep

import (
	"context"
	"encoding/binary"
	"fmt"
	"iter"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"dcraft/platform/internal/lake"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/catalog/hadoop"
	"github.com/apache/iceberg-go/table"
)

// TestBig measures a table that the sink filled: every commit adds rows with new and old keys in no order, and an equality
// delete for each of them. LAKE_TEST_BIG is the number of commits, LAKE_TEST_BIG_ROWS the rows in each (100,000).
func TestBig(t *testing.T) {
	commits, _ := strconv.Atoi(os.Getenv("LAKE_TEST_BIG"))
	if commits == 0 {
		t.Skip("LAKE_TEST_BIG is not set")
	}
	rows := 100_000
	if n, _ := strconv.Atoi(os.Getenv("LAKE_TEST_BIG_ROWS")); n > 0 {
		rows = n
	}
	ctx := context.Background()
	debug.SetMemoryLimit(1500 << 20)
	cat, err := hadoop.NewCatalog(ctx, "big", t.TempDir(), iceberg.Properties{})
	if err != nil {
		t.Fatal(err)
	}
	tbl, living := fill(t, cat, commits, rows)
	measured := func(what string, fn func()) {
		runtime.GC()
		var peak atomic.Uint64
		stop, ended := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(ended)
			var m runtime.MemStats
			for {
				runtime.ReadMemStats(&m)
				peak.Store(max(peak.Load(), m.HeapInuse+m.StackInuse))
				select {
				case <-stop:
					return
				case <-time.After(50 * time.Millisecond):
				}
			}
		}()
		start := time.Now()
		fn()
		took := time.Since(start)
		close(stop)
		<-ended
		files, _, err := tbl.Files(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: %s, at most %d MB in use; now %d data files, %d equality deletes, %d data manifests", what, took.Round(time.Millisecond), peak.Load()>>20, len(files.Data), len(files.Equality), files.Manifests)
	}
	count := func() {
		files, _, err := tbl.Files(ctx)
		if err != nil {
			t.Fatal(err)
		}
		tasks, n := files.Tasks(), int64(0)
		all, err := tbl.Rows(ctx, files, tasks, lake.DefaultRoom)
		if err != nil {
			t.Fatal(err)
		}
		if err := all.Each(ctx, tasks, nil, func(rec arrow.RecordBatch) error { n += rec.NumRows(); return nil }); err != nil {
			t.Fatal(err)
		}
		if n != living {
			t.Fatalf("%d rows, want %d", n, living)
		}
	}
	t.Logf("%d commits with %d rows each, %d living rows", commits, rows, living)
	measured("read", count)
	cfg, res := settings{TargetFileMB: 256, KeepSnapshots: 1, MaxKeys: defaultMaxKeys}, &compactResult{}
	step := func(run func() (*lake.Table, error)) func() {
		return func() {
			if tbl, err = run(); err != nil {
				t.Fatal(err)
			}
		}
	}
	measured("replace deletes", step(func() (*lake.Table, error) { return convertDeletes(ctx, testJob, tbl, cfg.MaxKeys, res) }))
	measured("merge files", step(func() (*lake.Table, error) { return mergeFiles(ctx, testJob, tbl, cfg, res) }))
	measured("merge manifests", step(func() (*lake.Table, error) { return mergeManifests(ctx, tbl, res) }))
	measured("read again", count)
}

// fill commits rows whose keys look like MongoDB's: a third of them came in an earlier commit.
func fill(t *testing.T, cat catalog.Catalog, commits, rows int) (*lake.Table, int64) {
	t.Helper()
	ctx := context.Background()
	sc := iceberg.NewSchema(0, iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.String, Required: true},
		iceberg.NestedField{ID: 2, Name: "val", Type: iceberg.PrimitiveTypes.Int64})
	if err := cat.CreateNamespace(ctx, table.Identifier{"s"}, nil); err != nil {
		t.Fatal(err)
	}
	id := table.Identifier{"s", "big"}
	tbl, err := cat.CreateTable(ctx, id, sc, catalog.WithProperties(iceberg.Properties{"format-version": "2", "write.parquet.compression-codec": "zstd"}))
	if err != nil {
		t.Fatal(err)
	}
	as, err := table.SchemaToArrowSchema(tbl.Schema(), nil, true, false)
	if err != nil {
		t.Fatal(err)
	}
	keyOnly := arrow.NewSchema(as.Fields()[:1], nil)
	next, fresh := 0, rows*2/3
	start := time.Now()
	for c := range commits {
		b, k := array.NewRecordBuilder(memory.DefaultAllocator, as), array.NewRecordBuilder(memory.DefaultAllocator, keyOnly)
		for i := range rows {
			n := next + i
			if i >= fresh && next > 0 { // spread over all earlier keys, each at most once per commit
				n = int((uint64(i-fresh)*uint64(next)/uint64(rows-fresh) + uint64(c)*7919) % uint64(next))
			} else if i >= fresh {
				n = i
			}
			var raw [12]byte
			binary.BigEndian.PutUint64(raw[:], uint64(n)*0x9e3779b97f4a7c15)
			binary.BigEndian.PutUint32(raw[8:], uint32(n))
			key := fmt.Sprintf("%x", raw)
			b.Field(0).(*array.StringBuilder).Append(key)
			b.Field(1).(*array.Int64Builder).Append(int64(c))
			k.Field(0).(*array.StringBuilder).Append(key)
		}
		one := func(rec arrow.RecordBatch) iter.Seq2[arrow.RecordBatch, error] {
			return func(yield func(arrow.RecordBatch, error) bool) { yield(rec, nil) }
		}
		tx := tbl.NewTransaction()
		delta := tx.NewRowDelta(iceberg.Properties{})
		for df, err := range table.WriteRecords(ctx, tbl, as, one(b.NewRecordBatch())) {
			if err != nil {
				t.Fatal(err)
			}
			delta.AddRows(df)
		}
		deletes, err := tx.WriteEqualityDeletes(ctx, []int{1}, one(k.NewRecordBatch()))
		if err != nil {
			t.Fatal(err)
		}
		if err := delta.AddDeletes(deletes...).Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if tbl, err = cat.LoadTable(ctx, id); err != nil { // what this catalog returns for a commit keeps all earlier states in memory
			t.Fatal(err)
		}
		if c == 0 {
			next = rows
		} else {
			next += fresh
		}
	}
	t.Logf("written in %s", time.Since(start).Round(time.Second))
	return lake.NewTable(cat, tbl, lake.Settings{}), int64(next)
}
