package delta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/RoaringBitmap/roaring/v2/roaring64"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/google/uuid"
	"gocloud.dev/blob"
	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/spread"
)

// table is one Delta table and what this process knows about it.
type table struct {
	b      *blob.Bucket // only the folder of the table
	snap   *snapshot
	schema *arrow.Schema
	source string // the schema text that schema was made from
	keys   keys
	last   time.Time // of the last commit
}

// refresh reads new versions of other writers and checks that this writer may go on.
func (t *table) refresh(ctx context.Context) error {
	if t.snap == nil {
		s, err := load(ctx, t.b)
		if err != nil {
			return err
		}
		t.snap = s
	} else if err := t.snap.follow(ctx, t.b); err != nil {
		return err
	}
	return t.check()
}

func (t *table) check() error {
	if t.snap.version < 0 {
		return nil
	}
	fields, err := t.snap.fields()
	if err != nil {
		return err
	}
	if t.source != t.snap.meta.SchemaString {
		t.schema, t.source = columns(fields), t.snap.meta.SchemaString
	}
	return nil
}

// change commits what decide gives. When another writer was faster, it reads what that writer did
// and decides again from the new state, so no change of anybody is lost. No actions: nothing to do.
func (t *table) change(ctx context.Context, operation string, decide func() ([]action, error)) error {
	for try := range 50 {
		if t.snap.version < 0 && operation != setSchema {
			return errors.New("the Delta table is gone; it is made again")
		}
		actions, err := decide()
		if err != nil || len(actions) == 0 {
			return err
		}
		done, err := t.snap.commit(ctx, t.b, operation, actions)
		if errors.Is(err, errLost) {
			t.snap = nil // read it from the beginning
		} else if err != nil {
			return err
		}
		if done {
			t.last = time.Now()
			return t.check()
		}
		select { // let the other writer finish
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(min(try, 20)) * 50 * time.Millisecond):
		}
		if err := t.refresh(ctx); err != nil {
			return err
		}
	}
	return errors.New("other writers changed the Delta table 50 times in a row; the batch is tried again later")
}

const setSchema = "SET SCHEMA"

func (t *table) prepare(ctx context.Context, target *connect.Target, keep int) error {
	if err := t.refresh(ctx); err != nil {
		return err
	}
	return t.change(ctx, setSchema, func() ([]action, error) {
		if t.snap.version < 0 {
			return create(target, keep)
		}
		have, err := t.snap.fields()
		if err != nil {
			return nil, err
		}
		return widen(t.snap.protocol, t.snap.meta, have, target)
	})
}

// output is a data file that is being written.
type output struct {
	add    *addFile
	w      io.WriteCloser
	f      *pqarrow.FileWriter
	cancel context.CancelFunc
	keys   []int
	rows   int64
	seen   bounds
	hashes []hash
}

func (t *table) output(ctx context.Context, keys []int, change bool, mark string) (*output, error) {
	ctx, cancel := context.WithCancel(ctx) // a canceled upload leaves no object
	path := fileName(uuid.NewString(), mark)
	w, err := begin(ctx, t.b, path, "application/vnd.apache.parquet")
	if err != nil {
		cancel()
		return nil, storage("writing a data file", err)
	}
	f, err := pqarrow.NewFileWriter(t.schema, counted{w}, writerProperties(), pqarrow.DefaultWriterProps())
	if err != nil {
		cancel()
		_ = w.Close()
		return nil, err
	}
	return &output{add: &addFile{Path: path, PartitionValues: pairs{}, ModificationTime: time.Now().UnixMilli(), DataChange: change}, w: w, f: f, cancel: cancel, keys: keys}, nil
}

// counted hides that the writer can be closed: the Parquet writer would close it too early.
type counted struct{ w io.Writer }

func (c counted) Write(p []byte) (int, error) { return c.w.Write(p) }

func (o *output) write(rec arrow.RecordBatch) error {
	if rec.NumRows() == 0 {
		return nil
	}
	if o.rows == 0 || o.f.RowGroupTotalBytesWritten() > 64<<20 {
		o.f.NewBufferedRowGroup()
	}
	if err := o.f.WriteBuffered(rec); err != nil {
		return storage("writing a data file", err)
	}
	o.rows += rec.NumRows()
	o.seen.see(rec, o.keys)
	h, err := hashes(pick(rec, o.keys))
	o.hashes = append(o.hashes, h...)
	return err
}

func (o *output) drop() {
	o.cancel()
	_ = o.w.Close()
}

func (o *output) close() error {
	if err := o.f.Close(); err != nil {
		o.drop()
		return storage("writing a data file", err)
	}
	size := o.f.TotalBytesWritten()
	if err := o.w.Close(); err != nil {
		o.cancel()
		return storage("writing a data file", err)
	}
	o.cancel()
	o.add.Size, o.add.Stats = size, o.seen.stats(o.rows)
	return nil
}

func pick(rec arrow.RecordBatch, at []int) arrow.RecordBatch {
	fields, cols := make([]arrow.Field, len(at)), make([]arrow.Array, len(at))
	for i, n := range at {
		fields[i], cols[i] = rec.Schema().Field(n), rec.Column(n)
	}
	return array.NewRecordBatch(arrow.NewSchema(fields, nil), cols, rec.NumRows())
}

// batch turns rows into a record with the columns of the table. With onlyKeys it holds the keys.
func (t *table) batch(target *connect.Target, rows []connect.Row, onlyKeys bool) (arrow.RecordBatch, error) {
	schema := t.schema
	if onlyKeys {
		fields := make([]arrow.Field, len(target.Keys))
		for i, k := range target.Keys {
			at := place(t.schema, k)
			if at < 0 {
				return nil, gone(k)
			}
			fields[i] = t.schema.Field(at)
		}
		schema = arrow.NewSchema(fields, nil)
	}
	to := make([]int, len(target.Columns))
	for i, c := range target.Columns {
		if to[i] = place(schema, c.Name); to[i] < 0 && !onlyKeys {
			return nil, gone(c.Name)
		}
	}
	b := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer b.Release()
	from := make([]func(*connect.Row) any, schema.NumFields())
	if !onlyKeys {
		for i, at := range to {
			from[at] = func(r *connect.Row) any {
				if i < len(r.Values) {
					return r.Values[i]
				}
				return nil
			}
		}
	}
	for i, k := range target.Keys {
		from[place(schema, k)] = func(r *connect.Row) any { return r.Key[i] }
	}
	wrong := make([]error, len(from))
	spread.Each(len(from), 1, func(at int) {
		column := b.Field(at)
		column.Reserve(len(rows))
		for n := range rows {
			var v any
			if from[at] != nil {
				v = from[at](&rows[n])
			}
			if err := put(column, v); err != nil {
				wrong[at] = connect.BadRow(fmt.Errorf("the column %s: %w", schema.Field(at).Name, err))
				return
			}
		}
	})
	for _, err := range wrong {
		if err != nil {
			return nil, err
		}
	}
	return b.NewRecordBatch(), nil
}

func gone(column string) error {
	return fmt.Errorf("the column %s is gone from the Delta table; it is added again", column)
}

// hit is a file with wanted rows.
type hit struct {
	places *roaring64.Bitmap
	rows   int64 // in the file, with the deleted ones
}

// find gives the places of the wanted keys in every file, without rows that are deleted already.
func (t *table) find(ctx context.Context, target *connect.Target, want map[hash]bool, around *bounds) (map[string]hit, error) {
	fields := make([]arrow.Field, len(target.Keys))
	for i, k := range target.Keys {
		at := place(t.schema, k)
		if at < 0 {
			return nil, gone(k)
		}
		fields[i] = t.schema.Field(at)
	}
	schema := arrow.NewSchema(fields, nil)
	out := map[string]hit{}
	var mu sync.Mutex
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for _, path := range t.snap.paths() {
		f := t.snap.files[path]
		if outside(f, around) {
			continue
		}
		g.Go(func() error {
			list, err := t.keysOf(ctx, f, schema)
			if err != nil {
				return err
			}
			var hits *roaring64.Bitmap
			for i, h := range list {
				if want[h] {
					if hits == nil {
						hits = roaring64.New()
					}
					hits.Add(uint64(i))
				}
			}
			if hits == nil {
				return nil
			}
			old, err := f.DeletionVector.read(ctx, t.b)
			if err != nil {
				return err
			}
			if hits.AndNot(old); hits.IsEmpty() {
				return nil
			}
			mu.Lock()
			defer mu.Unlock()
			out[path] = hit{hits, int64(len(list))}
			return nil
		})
	}
	return out, g.Wait()
}

// outside says that no wanted key can be in the file.
func outside(f *addFile, want *bounds) bool {
	have := f.facts()
	for column, low := range want.low {
		read := func(v any) any {
			if n, ok := v.(json.Number); ok {
				if _, ok := low.(int64); ok {
					if x, err := n.Int64(); err == nil {
						return x
					}
				}
				return nil
			}
			if _, ok := v.(string); ok {
				if _, ok := low.(string); ok {
					return v
				}
			}
			return nil
		}
		if lowest, highest := read(have.MinValues[column]), read(have.MaxValues[column]); lowest != nil && highest != nil &&
			(less(want.high[column], lowest) || less(highest, low)) {
			return true
		}
	}
	return false
}

func (t *table) keysOf(ctx context.Context, f *addFile, schema *arrow.Schema) ([]hash, error) {
	if list := t.keys.get(f.Path); list != nil {
		return list, nil
	}
	list := []hash{}
	err := scan(ctx, t.b, f, schema, func(rec arrow.RecordBatch) error {
		h, err := hashes(rec)
		list = append(list, h...)
		return err
	})
	if err != nil {
		return nil, err
	}
	t.keys.put(f.Path, list)
	return list, nil
}

// delete gives the actions that take rows out of files. A file without rows left is removed.
func (t *table) delete(ctx context.Context, hits map[string]hit) ([]action, error) {
	var out []action
	var changed []*addFile
	var sets []*roaring64.Bitmap
	paths := make([]string, 0, len(hits))
	for p := range hits {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		f := t.snap.files[p]
		out = append(out, removal(f, true))
		all, err := f.DeletionVector.read(ctx, t.b)
		if err != nil {
			return nil, err
		}
		if all.Or(hits[p].places); int64(all.GetCardinality()) < hits[p].rows {
			changed, sets = append(changed, f), append(sets, all)
		}
	}
	if len(sets) == 0 {
		return out, nil
	}
	vectors, err := writeVectors(ctx, t.b, sets)
	if err != nil {
		return nil, err
	}
	for i, f := range changed {
		next := *f
		next.DataChange, next.DeletionVector, next.Stats, next.parsed = true, vectors[i], loosen(f.Stats, hits[f.Path].rows), nil
		out = append(out, action{Add: &next})
	}
	return out, nil
}
