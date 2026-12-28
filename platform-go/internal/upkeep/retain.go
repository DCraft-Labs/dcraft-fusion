package upkeep

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/worker"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
)

const (
	jobRetention        = "retention"         // delete rows that are older than the limit
	jobRetentionPreview = "retention_preview" // count them

	retainRounds = 10   // files that changed meanwhile are done again this often
	retainFiles  = 1000 // per commit
)

type retention struct {
	Column string    `json:"time_column"`
	Before time.Time `json:"before"` // rows with an earlier time are too old
	Days   int       `json:"days"`
}

type retained struct {
	Rows      int64     `json:"rows"` // that are too old, or were removed
	Whole     int       `json:"files_removed_whole"`
	Rewritten int       `json:"files_rewritten"`
	Undated   int64     `json:"rows_without_date"` // these stay
	Column    string    `json:"time_column"`
	Before    time.Time `json:"before"`
	Days      int       `json:"days"`
	Notes     []string  `json:"notes,omitempty"`
}

// retentionPreview counts what a run would delete now, and changes nothing.
func (h *handlers) retentionPreview(ctx context.Context, job *contract.Job) (any, error) {
	r, err := h.openRetention(ctx, job)
	if err != nil {
		return nil, err
	}
	old, err := r.old(ctx)
	if err != nil {
		return nil, err
	}
	for _, f := range old {
		r.found(f)
	}
	in := map[string]any{"job_id": job.ID, "preview": r.res}
	_, err = h.cp.Do(ctx, http.MethodPost, "/lake/retention/preview", nil, in, nil)
	return r.res, err
}

// retain deletes rows older than the limit. Files that hold only old rows leave the table as they are, others are
// written again without them. Files stay in the storage until the versions that use them expire.
func (h *handlers) retain(ctx context.Context, job *contract.Job) (any, error) {
	r, err := h.openRetention(ctx, job)
	if err != nil {
		return nil, err
	}
	r.allowed = func(ctx context.Context) error {
		var out struct {
			Allowed bool   `json:"allowed"`
			Reason  string `json:"reason"`
		}
		if _, err := h.cp.Do(ctx, http.MethodGet, "/lake/retention/allowed?job_id="+url.QueryEscape(job.ID), nil, nil, &out); err != nil {
			return fmt.Errorf("ask whether rows may be deleted: %w", err)
		}
		if !out.Allowed {
			return permanentf("stopped: %s", out.Reason)
		}
		return nil
	}
	if err := r.run(ctx); err != nil {
		return r.res, err
	}
	return r.res, h.saveStats(ctx, job, r.t, r.cfg)
}

type retainer struct {
	job     *contract.Job
	cfg     settings
	t       *lake.Table
	rule    retention
	field   iceberg.NestedField
	res     *retained
	rows    *lake.Rows                  // of the snapshot that old looked at
	allowed func(context.Context) error // asked before every commit
}

func (h *handlers) openRetention(ctx context.Context, job *contract.Job) (*retainer, error) {
	cfg, t, err := h.open(ctx, job)
	if err != nil {
		return nil, err
	}
	var rule retention
	if err := json.Unmarshal(job.Payload, &rule); err != nil {
		return nil, worker.Permanent(fmt.Errorf("job payload: %w", err))
	}
	return newRetainer(job, cfg, t, rule)
}

func newRetainer(job *contract.Job, cfg settings, t *lake.Table, rule retention) (*retainer, error) {
	if rule.Days < 1 || rule.Before.IsZero() || time.Since(rule.Before) < time.Duration(rule.Days)*24*time.Hour {
		return nil, permanentf("the limit must lie at least the chosen number of days in the past")
	}
	field, ok := t.Schema().FindFieldByNameCaseInsensitive(rule.Column)
	if !ok || strings.Contains(rule.Column, ".") {
		return nil, permanentf("column %s is not in the table", rule.Column)
	}
	if _, err := limitOf(field.Type, rule.Before); err != nil {
		return nil, permanentf("column %s is of type %s. Only a date or a time can tell how old a row is", rule.Column, field.Type)
	}
	if _, open := t.ReloadMark(); open {
		return nil, permanentf("the table is being loaded again. Old rows are removed after that, by the next run")
	}
	return &retainer{job: job, cfg: cfg, t: t, rule: rule, field: field,
		res: &retained{Column: rule.Column, Before: rule.Before, Days: rule.Days}}, nil
}

// limitOf gives the moment in the unit in which this type stores its values.
func limitOf(t iceberg.Type, at time.Time) (int64, error) {
	switch t.(type) {
	case iceberg.DateType:
		return int64(arrow.Date32FromTime(at.UTC())), nil // a row of the limit's own day stays
	case iceberg.TimestampType, iceberg.TimestampTzType:
		return at.UnixMicro(), nil
	case iceberg.TimestampNsType, iceberg.TimestampTzNsType:
		return at.UnixNano(), nil
	}
	return 0, errors.New("not a time")
}

// oldFile is a data file with rows that are too old.
type oldFile struct {
	table.FileScanTask
	whole bool  // it has no other rows
	rows  int64 // that are too old
}

// old finds the files by the smallest and largest time in them, and reads only those where that is not enough.
func (r *retainer) old(ctx context.Context) ([]oldFile, error) {
	r.res.Undated = 0
	files, _, err := r.t.Files(ctx)
	if err != nil {
		return nil, err
	}
	limit, err := limitOf(r.field.Type, r.rule.Before)
	if err != nil {
		return nil, err
	}
	size := 8
	if _, day := r.field.Type.(iceberg.DateType); day {
		size = 4
	}
	var maybe []oldFile
	var tasks []table.FileScanTask
	for _, task := range files.Tasks() {
		low, high := task.File.LowerBoundValues()[r.field.ID], task.File.UpperBoundValues()[r.field.ID]
		nulls, counted := task.File.NullValueCounts()[r.field.ID]
		r.res.Undated += nulls
		if counted && nulls == task.File.Count() {
			continue
		}
		f := oldFile{FileScanTask: task}
		if len(low) == size && len(high) == size { // a column that was a date before has other bounds
			if whole(low) >= limit {
				continue
			}
			f.whole = counted && nulls == 0 && whole(high) < limit
		}
		maybe, tasks = append(maybe, f), append(tasks, task)
	}
	if r.rows, err = r.t.Rows(ctx, files, tasks, lake.DefaultRoom); err != nil {
		return nil, err
	}
	var out []oldFile
	for _, f := range maybe {
		if f.rows, err = r.count(ctx, f); err != nil {
			return nil, err
		}
		if f.whole || f.rows > 0 {
			out = append(out, f)
		}
	}
	return out, nil
}

// count tells how many live rows of a file are too old.
func (r *retainer) count(ctx context.Context, f oldFile) (int64, error) {
	if f.whole && r.rows.Dead(f.File) == 0 {
		return f.File.Count() - deadRows(f.FileScanTask), nil
	}
	_, records, err := r.rows.Read(ctx, f.FileScanTask, nil, table.WithSelectedFields(r.field.Name))
	if err != nil {
		return 0, err
	}
	var n int64
	for _, err := range r.without(records, &n) {
		if err != nil {
			return 0, fmt.Errorf("read the times in %s: %w", f.File.FilePath(), err)
		}
	}
	return n, nil
}

func (r *retainer) found(f oldFile) {
	r.res.Rows += f.rows
	if f.whole {
		r.res.Whole++
	} else {
		r.res.Rewritten++
	}
}

func (r *retainer) run(ctx context.Context) error {
	for range retainRounds {
		if err := r.allowed(ctx); err != nil {
			return err
		}
		if r.t.CurrentSnapshot() == nil {
			return nil
		}
		old, err := r.old(ctx)
		if err != nil || len(old) == 0 {
			return err
		}
		if err := r.remove(ctx, old); err != nil {
			return err
		}
		if r.t, err = r.t.Reload(ctx); err != nil {
			return err
		}
	}
	r.res.Notes = append(r.res.Notes, "other writers kept changing some files: the next run does the rest")
	return nil
}

// remove commits in parts, so that a job that is stopped keeps what it finished.
func (r *retainer) remove(ctx context.Context, old []oldFile) error {
	base, _, err := r.t.Files(ctx)
	if err != nil {
		return err
	}
	now := r.t
	var ready []merged
	first := 0 // of the files in ready
	var bytes int64
	for i, f := range old {
		g := table.CompactionTaskGroup{PartitionKey: lake.PartitionKey(f.File), Tasks: []table.FileScanTask{f.FileScanTask}, TotalSizeBytes: f.File.FileSizeBytes()}
		out := table.CompactionGroupResult{PartitionKey: g.PartitionKey, OldDataFiles: []iceberg.DataFile{f.File}, BytesBefore: g.TotalSizeBytes}
		if !f.whole {
			if out.NewDataFiles, err = r.rewrite(ctx, f.FileScanTask); err != nil {
				return fmt.Errorf("write %s without its old rows: %w", f.File.FilePath(), err)
			}
			bytes += g.TotalSizeBytes
		}
		ready = append(ready, merged{out, movesOf(base, g, out)})
		if len(ready) < retainFiles && bytes < commitBytes && i < len(old)-1 {
			continue
		}
		done := &compactResult{}
		if now, err = swapFiles(ctx, r.job, now, base, base.Seq, ready, done, r.allowed); err != nil {
			return err
		}
		for j, f := range old[first : i+1] {
			if !slices.Contains(done.skipped, j) { // those changed meanwhile, and are done again in the next round
				r.found(f)
			}
		}
		ready, first, bytes = nil, i+1, 0
	}
	return nil
}

// rewrite writes one file again with its deletes applied and without the rows that are too old.
func (r *retainer) rewrite(ctx context.Context, task table.FileScanTask) (added []iceberg.DataFile, err error) {
	t := r.t.Table
	var scan []table.ScanOption
	write := []table.WriteRecordOption{table.WithMaxWriteWorkers(1)}
	keepIDs := t.Metadata().FormatVersion() >= 3 && task.FirstRowID != nil
	if keepIDs {
		scan = append(scan, table.WithRowLineage())
	}
	schema, records, err := r.rows.Read(ctx, task, nil, scan...)
	if err != nil {
		return nil, err
	}
	if keepIDs { // rows keep their _row_id, as in iceberg-go's own compaction
		full := iceberg.SchemaWithRowLineage(t.Schema())
		schema, err = table.SchemaToArrowSchemaWithOptions(full, table.ArrowSchemaOptions{IncludeFieldIDs: true, TableProperties: t.Properties()})
		if err != nil {
			return nil, err
		}
		write = append(write, table.WithPreserveRowLineage(full))
	}
	var gone int64
	for df, err := range table.WriteRecords(ctx, t, schema, r.without(records, &gone), write...) {
		if err != nil {
			return nil, err // orphan removal finds what was written
		}
		added = append(added, df)
	}
	return added, nil
}

// without passes batches on without the rows that are too old, and counts those. The receiver releases what it gets.
func (r *retainer) without(records iter.Seq2[arrow.RecordBatch, error], gone *int64) iter.Seq2[arrow.RecordBatch, error] {
	return func(yield func(arrow.RecordBatch, error) bool) {
		for rec, err := range records {
			if err != nil {
				yield(nil, err)
				return
			}
			if !r.keep(rec, gone, yield) {
				return
			}
		}
	}
}

func (r *retainer) keep(rec arrow.RecordBatch, gone *int64, yield func(arrow.RecordBatch, error) bool) bool {
	defer rec.Release()
	at := rec.Schema().FieldIndices(r.field.Name)
	if len(at) != 1 {
		yield(nil, fmt.Errorf("column %s was not read", r.field.Name))
		return false
	}
	old, err := tooOld(rec.Column(at[0]), r.rule.Before)
	if err != nil {
		yield(nil, err)
		return false
	}
	from, rows := 0, int(rec.NumRows())
	for i := range rows + 1 {
		if i < rows && !old(i) {
			continue
		}
		if i > from && !yield(rec.NewSlice(int64(from), int64(i)), nil) {
			return false
		}
		if i < rows {
			*gone++
		}
		from = i + 1
	}
	return true
}

// tooOld tells for each value whether it lies before the limit. Rows without a value stay.
func tooOld(col arrow.Array, before time.Time) (func(i int) bool, error) {
	switch col := col.(type) {
	case *array.Date32:
		limit := arrow.Date32FromTime(before.UTC())
		return func(i int) bool { return !col.IsNull(i) && col.Value(i) < limit }, nil
	case *array.Timestamp:
		limit, err := arrow.TimestampFromTime(before, col.DataType().(*arrow.TimestampType).Unit)
		return func(i int) bool { return !col.IsNull(i) && col.Value(i) < limit }, err
	}
	return nil, fmt.Errorf("the times were read as %s", col.DataType())
}
