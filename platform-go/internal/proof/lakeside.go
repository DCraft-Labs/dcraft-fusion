package proof

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	"dcraft/platform/internal/lake"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
)

type (
	field     = arrow.Field
	fieldList = []arrow.Field
)

// span limits a scan to key values, where the table's type allows it.
type span struct{ from, to *string }

// lakeRows reads one snapshot of a table. Finding its deleted rows takes a while, so later scans use the result again.
type lakeRows struct {
	t     *lake.Table
	files *lake.Files
	rows  *lake.Rows // nil before the first scan
	all   bool       // rows knows every file, not only those of one scan

	history bool // only current versions count
}

// scan reads the table's current snapshot, with deletes applied, one record per row.
func (l *lakeRows) scan(ctx context.Context, p *plan, in span, each func(record) error) (err error) {
	if l.t.CurrentSnapshot() == nil {
		return nil
	}
	if l.files == nil {
		if l.files, _, err = l.t.Files(ctx); err != nil {
			return fmt.Errorf("list the files of the lake table: %w", err)
		}
	}
	whole := l.files.Tasks()
	if l.history {
		whole = slices.DeleteFunc(whole, func(task table.FileScanTask) bool { return !l.t.HasCurrent(task.File) })
	}
	tasks := slices.DeleteFunc(slices.Clone(whole), func(task table.FileScanTask) bool { return p.skips(task.File, l.t.Schema(), in) })
	rows := l.rows
	if !l.all {
		if rows, err = l.t.Rows(ctx, l.files, tasks, lake.DefaultRoom); err != nil {
			return fmt.Errorf("read the lake table: %w", err)
		}
		if len(tasks) == len(whole) {
			l.rows, l.all = rows, true
		}
	}
	names := p.names()
	for _, n := range []string{p.misfits, p.deleted} {
		if n != "" {
			names = append(names, n)
		}
	}
	read := func(rec arrow.RecordBatch) error { return readBatch(rec, p, each) }
	if l.history {
		names = append(names, lake.IsCurrent)
		read = func(rec arrow.RecordBatch) error {
			now, err := lake.OnlyCurrent(ctx, rec)
			if err != nil {
				return err
			}
			defer now.Release()
			return readBatch(now, p, each)
		}
	}
	err = rows.Each(ctx, tasks, p.filter(in), read, table.WithSelectedFields(names...))
	if err != nil {
		return fmt.Errorf("read the lake table: %w", err)
	}
	return nil
}

func readBatch(rec arrow.RecordBatch, p *plan, each func(record) error) error {
	find := func(name string) (arrow.Array, error) {
		at := rec.Schema().FieldIndices(name)
		if len(at) != 1 {
			return nil, fmt.Errorf("the copy no longer has the column %q", name)
		}
		return rec.Column(at[0]), nil
	}
	cols := make([]arrow.Array, len(p.columns))
	var misfits, deleted arrow.Array
	var err error
	for i, c := range p.columns {
		if cols[i], err = find(c.lake); err != nil {
			return err
		}
	}
	if p.misfits != "" {
		if misfits, err = find(p.misfits); err != nil {
			return err
		}
	}
	if p.deleted != "" {
		if deleted, err = find(p.deleted); err != nil {
			return err
		}
	}
	m := newMaker(p)
	for row := range int(rec.NumRows()) {
		if deleted != nil && !deleted.IsNull(row) && isDeleted(deleted.ValueStr(row)) {
			continue
		}
		for i, col := range cols {
			text, null, err := lakeText(col, row, p.columns[i].form)
			if err != nil {
				return err
			}
			m.set(i, text, null)
		}
		if s, ok := misfits.(array.StringLike); ok && !s.IsNull(row) {
			m.misfits(s.Value(row))
		}
		if r := m.record(); !r.old && !r.outside {
			if err := each(r); err != nil {
				return err
			}
		}
	}
	return nil
}

// filter lets the scan skip parts of files.
func (p *plan) filter(in span) iceberg.BooleanExpression {
	var out iceberg.BooleanExpression
	if c := p.recentColumn(); c != nil {
		out = iceberg.GreaterThanEqual(iceberg.Reference(c.lake), iceberg.Timestamp(p.since))
	}
	c := p.numberKey()
	if c == nil {
		return out
	}
	and := func(e iceberg.BooleanExpression) {
		if out == nil {
			out = e
		} else {
			out = iceberg.NewAnd(out, e)
		}
	}
	if n, ok := whole(in.from); ok {
		and(iceberg.GreaterThanEqual(iceberg.Reference(c.lake), n))
	}
	if n, ok := whole(in.to); ok {
		and(iceberg.LessThanEqual(iceberg.Reference(c.lake), n))
	}
	return out
}

// skips tells whether a file certainly holds no row that filter lets through.
func (p *plan) skips(df iceberg.DataFile, sc *iceberg.Schema, in span) bool {
	outside := func(name string, from, to *int64) bool {
		f, ok := sc.FindFieldByName(name)
		if !ok {
			return false
		}
		low, known := lake.WholeBound(df.LowerBoundValues()[f.ID])
		high, too := lake.WholeBound(df.UpperBoundValues()[f.ID])
		return known && too && (from != nil && high < *from || to != nil && low > *to)
	}
	if c := p.recentColumn(); c != nil && outside(c.lake, &p.since, nil) {
		return true
	}
	c := p.numberKey()
	if c == nil {
		return false
	}
	var from, to *int64
	if n, ok := whole(in.from); ok {
		from = &n
	}
	if n, ok := whole(in.to); ok {
		to = &n
	}
	return outside(c.lake, from, to)
}

// recentColumn is the time that says whether a row is compared at all, if files can be told apart by it.
func (p *plan) recentColumn() *column {
	// A time that did not fit its column is in another one, so then every row is read.
	if p.recent < 0 || p.anyAge || p.misfits != "" {
		return nil
	}
	c := &p.columns[p.recent]
	if t, ok := c.typ.(*arrow.TimestampType); !ok || t.Unit != arrow.Microsecond {
		return nil
	}
	return c
}

// numberKey is the row key, if it is one whole number. Other types sort differently as text.
func (p *plan) numberKey() *column {
	if len(p.keys) != 1 {
		return nil
	}
	c := &p.columns[p.keys[0]]
	if c.form != fNumber || c.typ.ID() != arrow.INT64 {
		return nil
	}
	return c
}

func whole(key *string) (int64, bool) {
	if key == nil {
		return 0, false
	}
	n, err := strconv.ParseInt(*key, 10, 64)
	return n, err == nil
}
