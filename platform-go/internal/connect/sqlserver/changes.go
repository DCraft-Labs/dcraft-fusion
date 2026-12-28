package sqlserver

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
)

// Values of __$operation.
const (
	deleted = 1
	created = 2
	old     = 3 // the row before an update
	updated = 4 // the row after it, always complete
)

func (r *reader) lost(k string) error {
	return connect.Lost(fmt.Errorf("SQL Server no longer has all changes of %s that were not read yet: its clean-up job removed them, or its capture instance was dropped too early. "+
		"Load this source again. To keep changes longer, a db_owner runs: EXEC sys.sp_cdc_change_job @job_type = N'cleanup', @retention = <minutes>", r.known[k]))
}

// window ends after some transactions, so that the position is saved often enough. How many depends on
// the rows of the windows before: nobody can tell the size of a transaction in advance.
func (r *reader) window(ctx context.Context, from, newest lsn) (lsn, error) {
	var raw []byte
	err := r.db.QueryRowContext(ctx, `
SELECT MAX(start_lsn) FROM (SELECT TOP (@p3) start_lsn FROM cdc.lsn_time_mapping WHERE start_lsn >= @p1 AND start_lsn <= @p2 ORDER BY start_lsn) x`,
		from[:], newest[:], max(r.span, 1)).Scan(&raw)
	if err != nil {
		return lsn{}, explain(err)
	}
	if to, ok := lsnOf(raw); ok {
		return to, nil
	}
	return newest, nil
}

func nextSpan(span, rows int) int {
	switch {
	case rows > 2*windowRows:
		return max(span/4, 1)
	case rows < windowRows/4:
		return min(span*2, mostTx)
	}
	return span
}

// switched stops when a partition was switched: its rows came or went without being recorded.
func (r *reader) switched(ctx context.Context, from lsn) error {
	rows, err := r.db.QueryContext(ctx, `SELECT DISTINCT source_object_id FROM cdc.ddl_history WHERE ddl_lsn >= @p1 AND ddl_command LIKE N'%SWITCH%PARTITION%' OR ddl_lsn >= @p1 AND ddl_command LIKE N'%SWITCH%TO%'`, from[:])
	if err != nil {
		return explain(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return explain(err)
		}
		for _, k := range r.order {
			if t := r.known[k]; t != nil && t.id == id && r.st.Tables[k] != nil {
				return connect.Lost(fmt.Errorf("a partition of %s was switched. SQL Server does not record the rows of it. Load this source again", t))
			}
		}
	}
	return explain(rows.Err())
}

func (r *reader) starts(ctx context.Context) (map[int64]lsn, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT object_id, start_lsn FROM cdc.change_tables`)
	if err != nil {
		return nil, explain(err)
	}
	defer rows.Close()
	out := map[int64]lsn{}
	for rows.Next() {
		var id int64
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, explain(err)
		}
		if at, ok := lsnOf(raw); ok {
			out[id] = at
		}
	}
	return out, explain(rows.Err())
}

// millis is the SQL for a commit time in milliseconds since 1970. SQL Server writes it in its own
// time zone. Before version 2022 only the present distance from UTC is known, so times from
// before a change to or from summer time are one hour off.
func (s *source) millis(col string) string {
	if s.zone != "" && !strings.ContainsAny(s.zone, "'") {
		col = "CONVERT(datetime2, " + col + " AT TIME ZONE '" + s.zone + "' AT TIME ZONE 'UTC')"
	} else {
		col = "DATEADD(MINUTE, DATEDIFF(MINUTE, SYSDATETIME(), SYSUTCDATETIME()), " + col + ")"
	}
	return "DATEDIFF_BIG(MILLISECOND, '19700101', " + col + ")"
}

// times are the commit times of the transactions of a window, in milliseconds. Asked once for all
// tables: the conversion of the time zone for every row would cost more than reading the row.
func (r *reader) times(ctx context.Context, from, to lsn) (map[lsn]int64, error) {
	rows, err := r.db.QueryContext(ctx, "SELECT start_lsn, ISNULL("+r.millis("tran_end_time")+", 0) FROM cdc.lsn_time_mapping WHERE start_lsn >= @p1 AND start_lsn <= @p2", from[:], to[:])
	if err != nil {
		return nil, explain(err)
	}
	defer rows.Close()
	out := map[lsn]int64{}
	for rows.Next() {
		var raw []byte
		var ts int64
		if err := rows.Scan(&raw, &ts); err != nil {
			return nil, explain(err)
		}
		if at, ok := lsnOf(raw); ok {
			out[at] = ts
		}
	}
	return out, explain(rows.Err())
}

// changeQuery reads one change table. The old row of an update is only fetched when a column of
// a unique index changed, because the row then has another key.
func (s *source) changeQuery(t *table, in *instance, cols []column) string {
	var b strings.Builder
	b.WriteString("SELECT c.__$start_lsn, c.__$operation")
	keys := "0 = 1"
	for _, col := range cols {
		b.WriteString(", " + strings.Replace(col.read(), quote(col.name), "c."+quote(col.name), -1))
		if t.unique[col.name] {
			keys += fmt.Sprintf(" OR sys.fn_cdc_is_bit_set(%d, c.__$update_mask) = 1", in.columns[col.name]-firstColumn)
		}
	}
	b.WriteString(" FROM cdc." + quote(in.file) + " c" +
		" WHERE c.__$start_lsn >= @p1 AND c.__$start_lsn <= @p2 AND (c.__$operation <> 3 OR " + keys + ")" +
		" ORDER BY c.__$start_lsn, c.__$command_id, c.__$seqval, c.__$operation")
	return b.String()
}

// firstColumn is how many columns of its own SQL Server puts before those of the table.
const firstColumn = 5

// fetch reads the changes of a range in the order of the log. give takes a page and the position of its last
// row; it may answer with a position where to stop.
func (r *reader) fetch(ctx context.Context, t *table, in *instance, from, to lsn, times map[lsn]int64, give func(page, lsn) (lsn, error)) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop() // before Close, which would read the rest of the rows
	cols, _ := t.copied(in)
	rows, err := r.db.QueryContext(ctx, r.changeQuery(t, in, cols), from[:], to[:])
	if err != nil {
		return explain(err)
	}
	defer func() { stop(); rows.Close() }()
	scan, err := newScanner(rows, cols, 2)
	if err != nil {
		return err
	}
	var now page
	var last, end lsn
	var item uint64
	for rows.Next() {
		var raw []byte
		var op int
		row, n, err := scan.next(&raw, &op)
		if err != nil {
			return fmt.Errorf("a change of %s: %w", t, err)
		}
		at, ok := lsnOf(raw)
		if !ok {
			return fmt.Errorf("a change of %s has no position", t)
		}
		if end != (lsn{}) && at.compare(end) >= 0 {
			break // the rest belongs to somebody else
		}
		if at != last {
			last, item = at, 0
		}
		item++
		one, err := changeOf(op, row)
		if err != nil {
			return fmt.Errorf("%s: %w", t, err)
		}
		one.Pos, one.TS = at.pos(item), times[at]
		now.rows, now.size = append(now.rows, one), now.size+n
		if len(now.rows) == batchRows || now.size > pageBytes {
			if end, err = give(now, at); err != nil {
				return err
			}
			now = page{}
		}
	}
	if err := rows.Err(); err != nil {
		return explain(err)
	}
	if len(now.rows) == 0 {
		return nil
	}
	_, err = give(now, last)
	return err
}

func changeOf(op int, row map[string]any) (connect.Change, error) {
	switch op {
	case deleted, old: // old is only read when the key changed; the new row follows
		return connect.Change{Op: "DELETE", Key: row}, nil
	case created:
		return connect.Change{Op: "INSERT", Row: row}, nil
	case updated:
		return connect.Change{Op: "UPDATE", Row: row}, nil
	}
	return connect.Change{}, connect.Fatal(fmt.Errorf("SQL Server recorded an operation %d that this version does not know", op))
}

// scanner reads rows whose first columns are ours and whose others belong to the table.
type scanner struct {
	rows  *sql.Rows
	cols  []column
	kinds []string
	raw   []any
	own   int
}

func newScanner(rows *sql.Rows, cols []column, own int) (*scanner, error) {
	types, err := rows.ColumnTypes()
	if err != nil {
		return nil, explain(err)
	}
	s := &scanner{rows: rows, cols: cols, own: own, raw: make([]any, len(cols))}
	for _, t := range types[own:] {
		s.kinds = append(s.kinds, t.DatabaseTypeName())
	}
	return s, nil
}

// next returns the row and roughly how many bytes it holds.
func (s *scanner) next(own ...any) (map[string]any, int, error) {
	to := own
	for i := range s.raw {
		s.raw[i] = nil
		to = append(to, &s.raw[i])
	}
	if err := s.rows.Scan(to...); err != nil {
		return nil, 0, explain(err)
	}
	row, size := make(map[string]any, len(s.cols)), 0
	for i, c := range s.cols {
		v, err := value(s.raw[i], s.kinds[i])
		if err != nil {
			return nil, 0, fmt.Errorf("column %s: %w", c.name, err)
		}
		if text, ok := v.(string); ok {
			size += len(text)
		}
		row[c.name], size = v, size+16
	}
	return row, size, nil
}

func now() int64 { return time.Now().UnixMilli() }
