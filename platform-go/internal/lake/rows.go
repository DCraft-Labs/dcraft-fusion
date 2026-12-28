package lake

import (
	"context"
	"fmt"
	"iter"
	"slices"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/compute"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
	"github.com/apache/iceberg-go/table/dv"
)

// Rows reads data files with all their deletes applied, in a fixed amount of memory. iceberg-go does the same, but holds
// every key of every equality delete in memory: on a table that was just loaded those are more than its rows.
type Rows struct {
	t     *Table
	store iceio.IO
	dead  map[string]*dv.RoaringPositionBitmap // rows that equality deletes remove
}

// Rows finds the deleted rows of the given files, which Files.Tasks described.
func (t *Table) Rows(ctx context.Context, f *Files, tasks []table.FileScanTask, room Room) (*Rows, error) {
	fs, err := t.FS(ctx)
	if err != nil {
		return nil, err
	}
	r := &Rows{t: t, store: fs}
	if len(f.Equality) == 0 {
		return r, nil
	}
	wanted := make(map[string]bool, len(tasks))
	for _, task := range tasks {
		wanted[task.File.FilePath()] = true
	}
	touched, err := f.Touched(t, f.Equality)
	if err != nil {
		return nil, err
	}
	touched = slices.DeleteFunc(touched, func(e iceberg.ManifestEntry) bool { return !wanted[e.DataFile().FilePath()] })
	oldest := f.Seq
	for _, e := range touched {
		oldest = min(oldest, e.DataSequenceNumber())
	}
	deletes := slices.DeleteFunc(slices.Clone(f.Equality), func(e iceberg.ManifestEntry) bool { return e.DataSequenceNumber() <= oldest })
	if r.dead, err = t.DeletedRows(ctx, touched, deletes, room); err != nil {
		return nil, fmt.Errorf("find the deleted rows: %w", err)
	}
	return r, nil
}

// Read returns the living rows of one file, in the order of the file. The receiver releases the batches. A row filter
// among the options may leave rows out that do not match, or not.
func (r *Rows) Read(ctx context.Context, task table.FileScanTask, filter iceberg.BooleanExpression, opts ...table.ScanOption) (*arrow.Schema, iter.Seq2[arrow.RecordBatch, error], error) {
	task.EqualityDeleteFiles = nil
	df := task.File
	opts = append(opts, table.WithMaxConcurrency(1))
	if r.dead[df.FilePath()] == nil {
		if filter != nil {
			opts = append(opts, table.WithRowFilter(filter))
		}
		return r.t.Scan(opts...).ReadTasks(ctx, []table.FileScanTask{task})
	}
	// Row numbers are positions in the file only when nothing else leaves rows out. So the other deletes are applied here too.
	dead, err := r.Deleted(ctx, task)
	if err != nil {
		return nil, nil, err
	}
	task.DeleteFiles, task.DeletionVectorFiles, task.Residual = nil, nil, nil
	task.Start, task.Length = 0, df.FileSizeBytes()
	schema, records, err := r.t.Scan(opts...).ReadTasks(ctx, []table.FileScanTask{task})
	if err != nil {
		return nil, nil, err
	}
	return schema, without(ctx, records, dead, df), nil
}

// Deleted returns the rows of a file that any kind of delete removes, or nil.
func (r *Rows) Deleted(ctx context.Context, task table.FileScanTask) (*dv.RoaringPositionBitmap, error) {
	path := task.File.FilePath()
	dead := r.dead[path]
	others := append(task.DeleteFiles[:len(task.DeleteFiles):len(task.DeleteFiles)], task.DeletionVectorFiles...)
	if len(others) == 0 {
		return dead, nil
	}
	more, err := ReadDeletes(ctx, r.store, others, map[string]bool{path: true})
	if err != nil {
		return nil, err
	}
	m := more[path]
	if m == nil {
		return dead, nil
	}
	if dead != nil {
		m.Or(dead)
	}
	return m, nil
}

// without leaves out the dead rows of a file that is read from its start.
func without(ctx context.Context, records iter.Seq2[arrow.RecordBatch, error], dead *dv.RoaringPositionBitmap, df iceberg.DataFile) iter.Seq2[arrow.RecordBatch, error] {
	return func(yield func(arrow.RecordBatch, error) bool) {
		var pos int64
		for rec, err := range records {
			if err != nil {
				yield(nil, err)
				return
			}
			from := pos
			pos += rec.NumRows()
			rec, err = living(ctx, rec, dead, from)
			if err != nil {
				yield(nil, err)
				return
			}
			if rec.NumRows() == 0 {
				rec.Release()
				continue
			}
			if !yield(rec, nil) {
				return
			}
		}
		if pos != df.Count() {
			yield(nil, fmt.Errorf("read %d rows of %s, its manifest says %d", pos, df.FilePath(), df.Count()))
		}
	}
}

func living(ctx context.Context, rec arrow.RecordBatch, dead *dv.RoaringPositionBitmap, from int64) (arrow.RecordBatch, error) {
	b := array.NewBooleanBuilder(memory.DefaultAllocator)
	defer b.Release()
	b.Reserve(int(rec.NumRows()))
	gone := 0
	for i := range rec.NumRows() {
		d := dead.Contains(uint64(from + i))
		if d {
			gone++
		}
		b.UnsafeAppend(!d)
	}
	if gone == 0 {
		return rec, nil
	}
	defer rec.Release()
	keep := b.NewArray()
	defer keep.Release()
	return compute.FilterRecordBatch(ctx, rec, keep, compute.DefaultFilterOptions())
}

// Each reads files one after the other. See Read.
func (r *Rows) Each(ctx context.Context, tasks []table.FileScanTask, filter iceberg.BooleanExpression, fn func(arrow.RecordBatch) error, opts ...table.ScanOption) error {
	for _, task := range tasks {
		_, records, err := r.Read(ctx, task, filter, opts...)
		if err != nil {
			return err
		}
		for rec, err := range records {
			if err != nil {
				return err
			}
			err = fn(rec)
			rec.Release()
			if err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

// Dead counts the rows of a file that equality deletes remove.
func (r *Rows) Dead(df iceberg.DataFile) int64 {
	if d := r.dead[df.FilePath()]; d != nil {
		return int64(d.Cardinality())
	}
	return 0
}
