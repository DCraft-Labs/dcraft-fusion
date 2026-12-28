package erase

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"strings"

	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/worker"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/compress"
	"github.com/apache/arrow-go/v18/parquet/file"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/apache/iceberg-go"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
	"github.com/google/uuid"
)

const (
	batchFiles   = 16
	batchBytes   = 1 << 30
	batchRetries = 20
)

// errMoved means another writer changed the files we were replacing. Start again from them.
var errMoved = errors.New("the files changed while they were being rewritten")

// rewriteData replaces every live data file that holds the person, in small commits so that
// a busy table does not undo much work.
func (t *task) rewriteData(ctx context.Context, out *outcome) error {
	for moved := 0; ; {
		if err := t.reload(ctx); err != nil {
			return err
		}
		snap := t.table.CurrentSnapshot()
		if snap == nil {
			return nil
		}
		tasks, err := t.dirtyTasks(ctx)
		if err != nil || len(tasks) == 0 {
			return err
		}
		err = t.replace(ctx, *snap, tasks, out)
		if !errors.Is(err, errMoved) {
			if err != nil {
				return err
			}
			moved = 0
			continue
		}
		if moved++; moved == batchRetries {
			return err
		}
	}
}

// dirtyTasks returns the next live data files to rewrite, each with the deletes that apply to it.
func (t *task) dirtyTasks(ctx context.Context) ([]table.FileScanTask, error) {
	live, _, err := t.table.Files(ctx)
	if err != nil {
		return nil, fmt.Errorf("plan: %w", err)
	}
	whole := map[string]table.FileScanTask{}
	var uses []fileUse
	for _, task := range live.Tasks() {
		p := task.File.FilePath()
		uses = append(uses, fileUse{path: p, format: task.File.FileFormat()})
		whole[p] = task
	}
	if err := t.files.checkAll(ctx, uses); err != nil {
		return nil, err
	}
	var next []table.FileScanTask
	var size int64
	before, reloading := t.table.ReloadMark()
	old := func(task table.FileScanTask) bool {
		return reloading && task.DataSequenceNumber != nil && *task.DataSequenceNumber <= before
	}
	for _, u := range uses {
		c, _ := t.files.known(u.path)
		if c.missing {
			return nil, fmt.Errorf("the table refers to data file %s, which does not exist", base(u.path))
		}
		if !c.dirty() {
			continue
		}
		if c.older {
			return nil, worker.Permanent(fmt.Errorf("data file %s holds the person in a dropped column that was also called %q; erase it by hand", base(u.path), t.col.name))
		}
		if len(next) > 0 && old(next[0]) != old(whole[u.path]) {
			continue // one commit has one sequence number: see replace
		}
		if len(next) == batchFiles || (len(next) > 0 && size >= batchBytes) {
			break
		}
		next, size = append(next, whole[u.path]), size+whole[u.path].Length
	}
	if len(next) > 0 {
		t.rows, err = t.table.Rows(ctx, live, next, lake.DefaultRoom)
	}
	return next, err
}

func (t *task) replace(ctx context.Context, read table.Snapshot, tasks []table.FileScanTask, out *outcome) error {
	var added []iceberg.DataFile
	rows := map[int]int64{}
	moves := &lake.Moves{}
	for _, task := range tasks {
		moves.Old = append(moves.Old, lake.OldFile{File: task.File, FirstRowID: task.FirstRowID, Applied: task.DeletionVectorFiles})
		files, err := t.withoutPerson(ctx, task, rows)
		added = append(added, files...)
		if err != nil {
			t.discard(ctx, added)
			return fmt.Errorf("rewrite %s: %w", base(task.File.FilePath()), err)
		}
	}
	for _, df := range added { // also stops an endless loop, should the two ways of reading ever disagree
		c, err := t.files.check(ctx, df.FilePath(), df.FileFormat())
		if err == nil && c.dirty() {
			err = worker.Permanent(errors.New("the person is still in a file that was just rewritten"))
		}
		if err != nil {
			t.discard(ctx, added)
			return err
		}
	}
	moves.New = added
	done, err := t.table.Commit(ctx, func(ctx context.Context, now *lake.Table, tx *table.Transaction) error {
		if err := t.stillAllowed(ctx); err != nil {
			return err
		}
		vectors, err := t.unchanged(ctx, now, read, tasks)
		if err != nil {
			return err
		}
		newer, replaced, err := moves.Follow(ctx, now, t.fs, func(path string) []iceberg.DataFile { return vectors[key(path)] })
		if errors.Is(err, lake.ErrCannotFollow) {
			return errMoved
		}
		if err != nil {
			return err
		}
		rw := tx.NewRewrite(now.Stamp(t.job))
		for _, df := range replaced {
			rw.DeleteFile(df)
		}
		for _, df := range newer {
			rw.AddDeleteFile(df)
		}
		if now.Metadata().FormatVersion() >= 2 {
			// Deletes committed since we read must still apply to the new files.
			seq := read.SequenceNumber
			// Files from before an unfinished reload stay marked as such. Deletes between the two numbers
			// were applied while reading, and applying them again changes nothing.
			if before, open := now.ReloadMark(); open && tasks[0].DataSequenceNumber != nil && *tasks[0].DataSequenceNumber <= before {
				seq = min(seq, before)
			}
			rw.DataSequenceNumber(seq)
		}
		for _, task := range tasks {
			rw.DeleteFile(task.File)
		}
		for _, df := range added {
			rw.AddDataFile(df)
		}
		return rw.Commit(ctx)
	})
	if errors.Is(err, errMoved) {
		t.discard(ctx, added)
		return err
	}
	if err != nil {
		return err // the new files stay: the commit may have worked, and they do not hold the person
	}
	t.table = done
	for id, n := range t.who.requests(rows) {
		out.Requests[id] += n
		out.RowsRemoved += n
	}
	out.FilesRewritten += len(tasks)
	return t.recordRows(ctx, "rows_removed", rows, map[string]any{"files_replaced": len(tasks), "files_added": len(added),
		"snapshot_id": ids([]int64{done.CurrentSnapshot().SnapshotID})[0]})
}

// unchanged checks that the files are still live, and returns the deletion vectors they have now.
// Newer equality deletes are fine: the sequence number keeps them working. Newer position deletes
// of format 2 are not, because their rows cannot be found in the new files.
func (t *task) unchanged(ctx context.Context, now *lake.Table, read table.Snapshot, tasks []table.FileScanTask) (map[string][]iceberg.DataFile, error) {
	cur := now.CurrentSnapshot()
	if cur == nil {
		return nil, errMoved
	}
	vectors := make(map[string][]iceberg.DataFile, len(tasks))
	if cur.SnapshotID == read.SnapshotID {
		for _, task := range tasks {
			vectors[key(task.File.FilePath())] = task.DeletionVectorFiles
		}
		return vectors, nil
	}
	old := make(map[string]bool, len(tasks))
	for _, task := range tasks {
		old[key(task.File.FilePath())] = true
	}
	ms, err := t.inv.snapshot(ctx, *cur)
	if err != nil {
		return nil, err
	}
	live := 0
	for _, m := range ms {
		for _, u := range m.uses {
			switch {
			case !u.live:
			case u.content == iceberg.EntryContentData && old[key(u.path)]:
				live++
			case u.vector != nil && old[key(u.target)]:
				vectors[key(u.target)] = append(vectors[key(u.target)], u.vector)
			case u.vector != nil:
			case u.content == iceberg.EntryContentPosDeletes && u.seq > read.SequenceNumber && (u.target == "" || old[key(u.target)]):
				return nil, errMoved
			}
		}
	}
	if live != len(old) {
		return nil, errMoved
	}
	return vectors, nil
}

// withoutPerson writes one data file again, with its deletes applied and the people left out. removed
// counts the rows left out for each of them.
func (t *task) withoutPerson(ctx context.Context, task table.FileScanTask, removed map[int]int64) (added []iceberg.DataFile, err error) {
	tbl := t.table.Table
	var scan []table.ScanOption
	write := []table.WriteRecordOption{table.WithMaxWriteWorkers(1)}
	keepIDs := tbl.Metadata().FormatVersion() >= 3 && task.FirstRowID != nil
	if keepIDs {
		scan = append(scan, table.WithRowLineage())
	}
	schema, records, err := t.rows.Read(ctx, task, nil, scan...)
	if err != nil {
		return nil, err
	}
	if keepIDs { // rows keep their _row_id, as in iceberg-go's own compaction
		full := iceberg.SchemaWithRowLineage(tbl.Schema())
		schema, err = table.SchemaToArrowSchemaWithOptions(full, table.ArrowSchemaOptions{IncludeFieldIDs: true, TableProperties: tbl.Properties()})
		if err != nil {
			return nil, err
		}
		write = append(write, table.WithPreserveRowLineage(full))
	}
	for df, err := range table.WriteRecords(ctx, tbl, schema, t.drop(records, removed), write...) {
		if err != nil {
			return added, err
		}
		added = append(added, df)
	}
	return added, nil
}

// drop passes batches on without the person's rows. The receiver releases what it gets.
func (t *task) drop(records iter.Seq2[arrow.RecordBatch, error], removed map[int]int64) iter.Seq2[arrow.RecordBatch, error] {
	return func(yield func(arrow.RecordBatch, error) bool) {
		for rec, err := range records {
			if err != nil {
				yield(nil, err)
				return
			}
			col, err := leaf(rec, t.col.path)
			if err != nil {
				rec.Release()
				yield(nil, err)
				return
			}
			if !cut(rec, col, t.who, removed, yield) {
				return
			}
		}
	}
}

// cut yields the runs of rows between the person's rows. Slices share the batch's memory.
func cut(rec arrow.RecordBatch, col arrow.Array, who *people, removed map[int]int64, yield func(arrow.RecordBatch, error) bool) bool {
	hit, err := matcher(col, who)
	if err != nil {
		rec.Release()
		return yield(nil, err) && false
	}
	defer rec.Release()
	from := 0
	for i := range col.Len() + 1 {
		end, person := i == col.Len(), nobody
		if !end {
			if person = hit(i); person == nobody {
				continue
			}
		}
		if i > from && !yield(rec.NewSlice(int64(from), int64(i)), nil) {
			return false
		}
		if !end {
			removed[person]++
		}
		from = i + 1
	}
	return true
}

func (t *task) discard(ctx context.Context, files []iceberg.DataFile) {
	for _, df := range files {
		_ = t.fs.Remove(context.WithoutCancel(ctx), df.FilePath()) // orphan removal finds what is left
	}
}

// rewriteDeletes removes the person from equality delete files, which hold key values. All
// rows those keys pointed at are gone by now, so dropping them brings nothing back.
func (t *task) rewriteDeletes(ctx context.Context, out *outcome) error {
	if err := t.reload(ctx); err != nil {
		return err
	}
	snap := t.table.CurrentSnapshot()
	if snap == nil {
		return nil
	}
	list, err := snap.Manifests(ctx, t.fs)
	if err != nil {
		return err
	}
	for _, m := range list {
		if m.ManifestContent() != iceberg.ManifestContentDeletes {
			continue
		}
		for e, err := range m.Entries(ctx, t.fs, true) {
			if err != nil {
				return err
			}
			df := e.DataFile()
			c, err := t.files.check(ctx, df.FilePath(), df.FileFormat())
			if err != nil {
				return err
			}
			if !c.dirty() {
				continue
			}
			if df.ContentType() != iceberg.EntryContentEqDeletes {
				return worker.Permanent(fmt.Errorf("position delete file %s holds copies of whole rows; compact the table first", base(df.FilePath())))
			}
			// iceberg-go replaces equality deletes of one sequence number per commit.
			if err := t.replaceDelete(ctx, df, e.DataSequenceNumber()); err != nil {
				return fmt.Errorf("rewrite delete file %s: %w", base(df.FilePath()), err)
			}
			out.DeletesRewritten++
		}
	}
	return nil
}

func (t *task) replaceDelete(ctx context.Context, old iceberg.DataFile, seq int64) error {
	fresh, err := t.copyDelete(ctx, old)
	if err != nil {
		return err
	}
	done, err := t.table.Commit(ctx, func(ctx context.Context, now *lake.Table, tx *table.Transaction) error {
		if err := t.stillAllowed(ctx); err != nil {
			return err
		}
		rw := tx.NewRewrite(now.Stamp(t.job)).DeleteFile(old)
		if fresh != nil {
			rw.AddDeleteFileWithDataSequenceNumber(fresh, seq)
		}
		return rw.Commit(ctx)
	})
	if err != nil {
		return err
	}
	t.table = done
	return nil
}

// copyDelete writes the file again without the person. It returns nil when nothing is left.
func (t *task) copyDelete(ctx context.Context, old iceberg.DataFile) (_ iceberg.DataFile, err error) {
	spec := t.table.Metadata().PartitionSpecByID(int(old.SpecID()))
	if spec == nil {
		return nil, fmt.Errorf("partition spec %d is unknown", old.SpecID())
	}
	store, ok := t.fs.(iceio.WriteFileIO)
	if !ok {
		return nil, worker.Permanent(errors.New("the table's storage is read-only"))
	}
	in, err := t.fs.Open(ctx, old.FilePath())
	if err != nil {
		return nil, err
	}
	defer in.Close()
	pr, err := file.NewParquetReader(in)
	if err != nil {
		return nil, err
	}
	defer pr.Close()
	fr, err := pqarrow.NewFileReader(pr, pqarrow.ArrowReadProperties{BatchSize: readBatch}, memory.DefaultAllocator)
	if err != nil {
		return nil, err
	}
	rr, err := fr.GetRecordReader(ctx, nil, nil)
	if err != nil {
		return nil, err
	}
	defer rr.Release()

	folder := old.FilePath()[:strings.LastIndex(old.FilePath(), "/")+1]
	path := folder + uuid.NewString() + "-deletes.parquet"
	w, err := store.Create(ctx, path)
	if err != nil {
		return nil, err
	}
	size := &counter{w: w}
	keep := false
	defer func() {
		if !keep {
			_ = t.fs.Remove(context.WithoutCancel(ctx), path)
		}
	}()
	pw, err := pqarrow.NewFileWriter(rr.Schema(), size, parquet.NewWriterProperties(parquet.WithCompression(compress.Codecs.Zstd)),
		pqarrow.NewArrowWriterProperties(pqarrow.WithStoreSchema()))
	if err != nil {
		return nil, errors.Join(err, w.Close())
	}
	rows, err := t.copyRows(rr, pw)
	if err = errors.Join(err, pw.Close(), w.Close(), ctx.Err()); err != nil || rows == 0 {
		return nil, err
	}
	b, err := iceberg.NewDataFileBuilder(*spec, iceberg.EntryContentEqDeletes, path, iceberg.ParquetFile, old.Partition(), nil, nil, rows, size.n)
	if err != nil {
		return nil, err
	}
	keep = true
	return b.EqualityFieldIDs(old.EqualityFieldIDs()).Build(), nil
}

func (t *task) copyRows(rr pqarrow.RecordReader, pw *pqarrow.FileWriter) (rows int64, err error) {
	dropped := map[int]int64{}
	for rr.Next() {
		rec := rr.RecordBatch()
		at := -1
		for i, f := range rec.Schema().Fields() {
			if id, ok := f.Metadata.GetValue("PARQUET:field_id"); (ok && id == fmt.Sprint(t.col.id)) || (!ok && strings.EqualFold(f.Name, t.col.name)) {
				at = i
			}
		}
		if at < 0 {
			return rows, worker.Permanent(errors.New("the person column of the delete file is nested or was dropped"))
		}
		rec.Retain() // cut releases it
		cut(rec, rec.Column(at), t.who, dropped, func(part arrow.RecordBatch, cutErr error) bool {
			if err = cutErr; err != nil {
				return false
			}
			defer part.Release()
			rows += part.NumRows()
			err = pw.WriteBuffered(part)
			return err == nil
		})
		if err != nil {
			return rows, err
		}
	}
	if err := rr.Err(); err != nil && !isEOF(err) {
		return rows, err
	}
	return rows, nil
}

type counter struct {
	w io.Writer
	n int64
}

func (c *counter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}
