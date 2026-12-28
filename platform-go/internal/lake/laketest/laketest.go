// Package laketest is a small writer for tests of the packages that work on lake tables. It stands for
// the sink: it changes rows by key all the time, and knows what the table should hold.
package laketest

import (
	"context"
	"encoding/json"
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
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/catalog/hadoop"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
	"github.com/apache/iceberg-go/table/dv"
	"github.com/google/uuid"
)

// Writer changes rows. Each batch deletes rows by deletion vector on format 3, by equality delete on format 2, and adds rows.
type Writer struct {
	Model    map[string]string // val by id
	Rounds   int
	Retries  int
	Skip     string // an id that no batch touches
	Equality bool   // write equality deletes on format 3 too, as the sink does when it runs out of memory

	cat    catalog.Catalog
	id     table.Identifier
	schema *arrow.Schema
}

// New makes an empty table s.t in a temporary folder, or on S3 when LAKE_TEST_S3 is set.
func New(t *testing.T, version int, more ...iceberg.NestedField) *Writer {
	t.Helper()
	ctx := context.Background()
	dir, props := t.TempDir(), iceberg.Properties{}
	if s3 := os.Getenv("LAKE_TEST_S3"); s3 != "" { // as JSON properties; for a look at the tables with another program
		if err := json.Unmarshal([]byte(s3), &props); err != nil {
			t.Fatal(err)
		}
		props["allow-unsafe-commits"], dir = "true", fmt.Sprintf("%s/%s-%d", props["warehouse"], t.Name(), time.Now().UnixNano())
	}
	cat, err := hadoop.NewCatalog(ctx, "test", dir, props)
	if err != nil {
		t.Fatal(err)
	}
	return On(t, cat, "s", version, more...)
}

// On makes an empty table <namespace>.t in this catalog. One more column, a date or a time, gets the day Day(id).
func On(t *testing.T, cat catalog.Catalog, namespace string, version int, more ...iceberg.NestedField) *Writer {
	t.Helper()
	ctx := context.Background()
	if err := cat.CreateNamespace(ctx, table.Identifier{namespace}, nil); err != nil {
		t.Fatal(err)
	}
	schema := iceberg.NewSchema(0, append([]iceberg.NestedField{{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64, Required: true},
		{ID: 2, Name: "val", Type: iceberg.PrimitiveTypes.String}}, more...)...)
	w := &Writer{cat: cat, id: table.Identifier{namespace, "t"}, Model: map[string]string{}}
	_, err := cat.CreateTable(ctx, w.id, schema, catalog.WithProperties(iceberg.Properties{"format-version": fmt.Sprint(version)}))
	if err != nil {
		t.Fatal(err)
	}
	if w.schema, err = table.SchemaToArrowSchema(schema, nil, true, false); err != nil {
		t.Fatal(err)
	}
	return w
}

// Day is the date of a row.
func Day(id int) time.Time { return time.Date(2020, 1, 1+id, 0, 0, 0, 0, time.UTC) }

// Table loads the table as it is now.
func (w *Writer) Table(t *testing.T) *lake.Table {
	t.Helper()
	tbl, err := w.cat.LoadTable(context.Background(), w.id)
	if err != nil {
		t.Fatal(err)
	}
	return lake.NewTable(w.cat, tbl, lake.Settings{})
}

// Mark does what the sink does before the first row of a reload, and returns the sequence number.
func (w *Writer) Mark(t *testing.T) int64 {
	t.Helper()
	tbl := w.Table(t)
	before := tbl.Metadata().LastSequenceNumber()
	tx := tbl.NewTransaction()
	if err := tx.SetProperties(iceberg.Properties{"dcraft.reload": fmt.Sprintf("1-0 %d", before)}); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	return before
}

// Batch changes n random keys. The delete finds the rows by reading the whole table, which a real sink does not.
func (w *Writer) Batch(r *rand.Rand, n, keys int) error {
	w.Rounds++
	b := array.NewRecordBuilder(memory.DefaultAllocator, w.schema)
	defer b.Release()
	touched, next := map[string]bool{}, maps.Clone(w.Model)
	for _, k := range r.Perm(keys)[:n] {
		name := fmt.Sprint(k)
		if name == w.Skip {
			continue
		}
		touched[name] = true
		if _, there := next[name]; there && r.IntN(3) == 0 {
			delete(next, name)
			continue
		}
		next[name] = fmt.Sprintf("v%d", w.Rounds)
		b.Field(0).(*array.Int64Builder).Append(int64(k))
		b.Field(1).(*array.StringBuilder).Append(next[name])
		if len(b.Fields()) == 3 {
			text := Day(k).Format(time.DateOnly)
			if at, ok := w.schema.Field(2).Type.(*arrow.TimestampType); ok && at.TimeZone != "" {
				text += "T00:00:00Z"
			}
			if err := b.Field(2).AppendValueFromString(text); err != nil {
				return err
			}
		}
	}
	rows := b.NewRecordBatch()
	defer rows.Release()
	for {
		err := w.commit(touched, rows)
		if err == nil {
			w.Model = next
			return nil
		}
		if !errors.Is(err, table.ErrCommitFailed) && !strings.Contains(err.Error(), "do not belong to the table") {
			return err
		}
		w.Retries++
	}
}

func (w *Writer) commit(touched map[string]bool, rows arrow.RecordBatch) error {
	ctx := context.Background()
	plain, err := w.cat.LoadTable(ctx, w.id)
	if err != nil {
		return err
	}
	// One attempt per load, as in the sink.
	t := table.New(w.id, plain.Metadata(), plain.MetadataLocation(), plain.FS, once{w.cat})
	tx := t.NewTransaction()
	delta := tx.NewRowDelta(iceberg.Properties{"cdc.epoch": "1", "cdc.safe_pos": fmt.Sprintf("[%d]", w.Rounds)})
	if t.Metadata().FormatVersion() >= 3 && !w.Equality {
		err = w.vectors(ctx, t, delta, touched)
	} else {
		err = w.equality(ctx, tx, delta, touched)
	}
	if err != nil {
		return err
	}
	if rows.NumRows() > 0 {
		rows.Retain()
		reader := func(yield func(arrow.RecordBatch, error) bool) { yield(rows, nil) }
		for df, err := range table.WriteRecords(ctx, t, w.schema, reader) {
			if err != nil {
				return err
			}
			delta.AddRows(df)
		}
	}
	if err := delta.Commit(ctx); err != nil {
		return err
	}
	_, err = tx.Commit(ctx)
	return err
}

func (w *Writer) equality(ctx context.Context, tx *table.Transaction, delta *table.RowDelta, touched map[string]bool) error {
	b := array.NewRecordBuilder(memory.DefaultAllocator, arrow.NewSchema(w.schema.Fields()[:1], nil))
	defer b.Release()
	for key := range touched {
		if err := b.Field(0).AppendValueFromString(key); err != nil {
			return err
		}
	}
	keys := b.NewRecordBatch()
	files, err := tx.WriteEqualityDeletes(ctx, []int{1}, func(yield func(arrow.RecordBatch, error) bool) { yield(keys, nil) })
	delta.AddDeletes(files...)
	return err
}

func (w *Writer) vectors(ctx context.Context, t *table.Table, delta *table.RowDelta, touched map[string]bool) error {
	snap := t.CurrentSnapshot()
	if snap == nil {
		return nil
	}
	store, err := t.FS(ctx)
	if err != nil {
		return err
	}
	manifests, err := snap.Manifests(ctx, store)
	if err != nil {
		return err
	}
	var data []iceberg.DataFile
	old := map[string]iceberg.DataFile{}
	for _, m := range manifests {
		for e, err := range m.Entries(ctx, store, true) {
			if err != nil {
				return err
			}
			switch df := e.DataFile(); {
			case df.ContentType() == iceberg.EntryContentData:
				data = append(data, df)
			case table.IsDeletionVector(df):
				old[*df.ReferencedDataFile()] = df
			}
		}
	}
	out := dv.NewDVWriter(store.(iceio.WriteFileIO), func(id int32) *iceberg.PartitionSpec { return t.Metadata().PartitionSpecByID(int(id)) })
	any := false
	for _, df := range data {
		hit, err := positions(ctx, t, df, touched)
		if err != nil {
			return err
		}
		if before := old[df.FilePath()]; before != nil {
			known, err := dv.ReadDV(ctx, store, before)
			if err != nil {
				return err
			}
			if hit.Or(known); hit.Cardinality() == known.Cardinality() {
				continue
			}
			delta.RemoveDeletes(before)
		}
		if !hit.IsEmpty() {
			out.Load(df.FilePath(), hit, df.SpecID(), df.Partition())
			any = true
		}
	}
	if !any {
		return nil
	}
	added, err := out.Flush(ctx, t.Location()+"/data/"+uuid.NewString()+".puffin")
	delta.AddDeletes(added...)
	return err
}

func positions(ctx context.Context, t *table.Table, df iceberg.DataFile, touched map[string]bool) (*dv.RoaringPositionBitmap, error) {
	hit, pos := dv.NewRoaringPositionBitmap(), uint64(0)
	scan := t.Scan(table.WithSelectedFields("id"), table.WithMaxConcurrency(1))
	defer scan.Close()
	_, recs, err := scan.ReadTasks(ctx, []table.FileScanTask{{File: df, Length: df.FileSizeBytes()}})
	if err != nil {
		return nil, err
	}
	for rec, err := range recs {
		if err != nil {
			return nil, err
		}
		for i := range int(rec.NumRows()) {
			if touched[rec.Column(0).ValueStr(i)] {
				hit.Set(pos)
			}
			pos++
		}
		rec.Release()
	}
	return hit, nil
}

type once struct{ catalog.Catalog }

func (once) LoadTable(context.Context, table.Identifier) (*table.Table, error) {
	return nil, table.ErrCommitFailed
}

// Contents returns val and row id by key.
func Contents(t *testing.T, tbl *lake.Table) (vals map[string]string, ids map[string]int64) {
	t.Helper()
	vals, ids = map[string]string{}, map[string]int64{}
	fields := []string{"id", "val"}
	if tbl.Metadata().FormatVersion() >= 3 {
		fields = append(fields, iceberg.RowIDColumnName)
	}
	_, recs, err := tbl.Scan(table.WithSelectedFields(fields...)).ToArrowRecords(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	used := map[int64]bool{}
	for rec, err := range recs {
		if err != nil {
			t.Fatal(err)
		}
		cols := make([]arrow.Array, len(fields))
		for i, f := range fields {
			cols[i] = rec.Column(rec.Schema().FieldIndices(f)[0])
		}
		for i := range int(rec.NumRows()) {
			key := cols[0].ValueStr(i)
			if _, twice := vals[key]; twice {
				t.Fatalf("key %s is in the table twice", key)
			}
			vals[key] = cols[1].ValueStr(i)
			if len(cols) == 3 {
				id := cols[2].(*array.Int64)
				if id.IsNull(i) {
					continue // a file from before the upgrade
				}
				if used[id.Value(i)] {
					t.Fatalf("row id %d is used twice", id.Value(i))
				}
				used[id.Value(i)], ids[key] = true, id.Value(i)
			}
		}
		rec.Release()
	}
	if os.Getenv("LAKE_TEST_S3") != "" {
		sum := 0
		for id := range vals {
			n, _ := strconv.Atoi(id)
			sum += n
		}
		t.Logf("now %d rows, sum of id %d, v%d, %s", len(vals), sum, tbl.Metadata().FormatVersion(), tbl.MetadataLocation())
	}
	return vals, ids
}
