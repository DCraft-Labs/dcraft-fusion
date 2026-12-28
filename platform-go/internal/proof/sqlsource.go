package proof

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/worker"
)

const keysPerQuery = 100

// dialect is what differs between MySQL and PostgreSQL.
type dialect interface {
	// query calls each with the text of every row's values; nil is NULL.
	query(ctx context.Context, sql string, args []any, each func([][]byte) error) error
	columns(ctx context.Context) ([]sourceColumn, error)
	// uniqueKeys lists the key columns of every unique index without NULLs, primary key first.
	uniqueKeys(ctx context.Context) ([][]string, error)
	table() string
	quote(name string) string
	selected(c sourceColumn) string      // SQL that returns the exact value
	text(k kind, raw []byte) string      // the value as text, base64 for bytes
	holder(n int, c sourceColumn) string // place holder n, counted from 1
	arg(c sourceColumn, text string) any // text as it was read, base64 decoded
	keyProblem(c sourceColumn) string    // why a column cannot be paged by
	rowCompare() bool                    // (a, b) > (x, y) uses the index
	position(ctx context.Context) (contract.Pos, error)
	close()
}

type sqlSource struct {
	dialect
	plan    *plan
	who     *people
	person  int // where the person's column is in a result row, -1 for none
	number  bool
	columns []sourceColumn // what is selected
	list    string
}

func openSQL(ctx context.Context, t *task, fields fieldList, who *people) (_ source, _ *plan, err error) {
	open := openPostgres
	if t.Source.Engine == "mysql" {
		open = openMySQL
	}
	d, err := open(ctx, t)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			d.close()
		}
	}()
	cols, err := d.columns(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("read the source table's columns: %w", err)
	}
	if len(cols) == 0 {
		return nil, nil, worker.Permanent(fmt.Errorf("the source login cannot see table %s", d.table()))
	}
	unique, err := d.uniqueKeys(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("read the source table's keys: %w", err)
	}
	keys := matchKey(unique, t.PrimaryKeys)
	if keys == nil {
		return nil, nil, worker.Permanent(fmt.Errorf(
			"the source has no unique index without NULLs on (%s), so it cannot be read in small steps", strings.Join(t.PrimaryKeys, ", ")))
	}
	p, err := newPlanFor(fields, cols, keys, t.Steps, t.Choice, t.view)
	if err != nil {
		return nil, nil, err
	}
	s := &sqlSource{dialect: d, plan: p, who: who, person: -1}
	for _, c := range p.columns {
		s.columns = append(s.columns, c.src)
	}
	for _, k := range p.keys {
		if why := d.keyProblem(p.columns[k].src); why != "" {
			return nil, nil, worker.Permanent(fmt.Errorf("the row key column %q cannot be used to read in steps: %s", p.columns[k].lake, why))
		}
	}
	if who.field != "" {
		at := slices.IndexFunc(cols, func(c sourceColumn) bool { return strings.EqualFold(c.name, who.field) })
		if at < 0 {
			return nil, nil, worker.Permanent(errors.New("people were erased from this table, but the source has no such person column"))
		}
		s.person = len(s.columns)
		s.number = cols[at].kind == kWhole || cols[at].kind == kDecimal || cols[at].kind == kReal64
		s.columns = append(s.columns, cols[at])
	}
	names := make([]string, len(s.columns))
	for i, c := range s.columns {
		names[i] = d.selected(c)
	}
	s.list = strings.Join(names, ", ")
	return s, p, nil
}

// matchKey returns the index columns that are the same set as want, in index order.
func matchKey(unique [][]string, want []string) []string {
	for _, index := range unique {
		if len(index) != len(want) {
			continue
		}
		if !slices.ContainsFunc(want, func(w string) bool {
			return !slices.ContainsFunc(index, func(c string) bool { return strings.EqualFold(c, w) })
		}) {
			return index
		}
	}
	return nil
}

func (s *sqlSource) ranged() bool { return true }

func (s *sqlSource) mark(ctx context.Context) (connect.Mark, error) { return logEnd(s.position(ctx)) }

// logEnd is the mark of a source whose positions the writers of its copies report too.
func logEnd(at contract.Pos, err error) (connect.Mark, error) {
	if err != nil {
		return nil, err
	}
	return connect.UpTo(at), nil
}

func (s *sqlSource) keyColumn(i int) column { return s.plan.columns[s.plan.keys[i]] }

func (s *sqlSource) page(ctx context.Context, after, to *string, limit int) ([]record, error) {
	var where []string
	var args []any
	if after != nil {
		where = append(where, s.beyond(*after, ">", ">", &args))
	}
	if to != nil {
		where = append(where, s.beyond(*to, "<", "<=", &args))
	}
	if p := s.plan; p.recent >= 0 && !p.anyAge {
		c := p.columns[p.recent]
		args = append(args, s.arg(c.src, keyText(c, strconv.FormatInt(p.since, 10))))
		where = append(where, s.quote(c.src.name)+" >= "+s.holder(len(args), c.src))
	}
	sql := "SELECT " + s.list + " FROM " + s.table()
	if len(where) > 0 {
		sql += " WHERE " + strings.Join(where, " AND ")
	}
	order := make([]string, len(s.plan.keys))
	for i := range order {
		order[i] = s.quote(s.keyColumn(i).src.name)
	}
	sql += " ORDER BY " + strings.Join(order, ", ") + " LIMIT " + strconv.Itoa(limit)
	out := make([]record, 0, limit)
	err := s.read(ctx, sql, args, func(r record) { out = append(out, r) })
	return out, err
}

// beyond writes "the row key is after (or before) key". last is the operator for the last column.
func (s *sqlSource) beyond(key, op, last string, args *[]any) string {
	values := splitKey(key, len(s.plan.keys))
	put := func(i int) string {
		c := s.keyColumn(i)
		*args = append(*args, s.arg(c.src, keyText(c, values[i])))
		return s.holder(len(*args), c.src)
	}
	name := func(i int) string { return s.quote(s.keyColumn(i).src.name) }
	n := len(values)
	if n == 1 {
		return name(0) + " " + last + " " + put(0)
	}
	if s.rowCompare() {
		var names, holders []string
		for i := range n {
			names, holders = append(names, name(i)), append(holders, put(i))
		}
		return "(" + strings.Join(names, ", ") + ") " + last + " (" + strings.Join(holders, ", ") + ")"
	}
	// The first condition alone lets the database start at the right place in the index.
	out := name(0) + " " + op + "= " + put(0) + " AND "
	for i := range n - 1 {
		out += "(" + name(i) + " " + op + " " + put(i) + " OR (" + name(i) + " = " + put(i) + " AND "
	}
	return "(" + out + name(n-1) + " " + last + " " + put(n-1) + strings.Repeat("))", n-1) + ")"
}

func (s *sqlSource) byKeys(ctx context.Context, keys []string) (map[string]record, error) {
	out := make(map[string]record, len(keys))
	for part := range slices.Chunk(keys, keysPerQuery) {
		var args []any
		var any []string
		for _, key := range part {
			values := splitKey(key, len(s.plan.keys))
			var all []string
			for i, v := range values {
				c := s.keyColumn(i)
				args = append(args, s.arg(c.src, keyText(c, v)))
				all = append(all, s.quote(c.src.name)+" = "+s.holder(len(args), c.src))
			}
			any = append(any, "("+strings.Join(all, " AND ")+")")
		}
		sql := "SELECT " + s.list + " FROM " + s.table() + " WHERE " + strings.Join(any, " OR ")
		if err := s.read(ctx, sql, args, func(r record) { out[r.key] = r }); err != nil {
			return nil, err
		}
		rest(ctx, 20*time.Millisecond)
	}
	return out, nil
}

func (s *sqlSource) read(ctx context.Context, sql string, args []any, each func(record)) error {
	ctx, cancel := context.WithTimeout(ctx, statementTime+5*time.Second)
	defer cancel()
	m := newMaker(s.plan)
	return s.query(ctx, sql, args, func(row [][]byte) error {
		for i := range s.plan.columns {
			c := &s.plan.columns[i]
			if row[i] == nil {
				m.set(i, "", true)
				continue
			}
			text, null := c.writeSource(s.text(c.src.kind, row[i]))
			m.set(i, text, null)
		}
		r := m.record()
		if s.person >= 0 && row[s.person] != nil {
			r.suppressed = s.who.erased(s.text(s.columns[s.person].kind, row[s.person]), s.number)
		}
		each(r)
		return nil
	})
}

// keyText turns a key value of ours back into text the source reads as the same value.
func keyText(c column, v string) string {
	if strings.HasPrefix(v, unreadable) && c.form != fText {
		return v[len(unreadable):]
	}
	switch c.form {
	case fBool:
		if c.src.kind == kWhole {
			return map[string]string{"true": "1", "false": "0"}[v]
		}
	case fMoment, fClock:
		us, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return v
		}
		at := time.UnixMicro(us).UTC()
		switch c.src.kind {
		case kDate:
			return at.Format("2006-01-02")
		case kClock:
			return at.Format("15:04:05.999999")
		}
		return at.Format("2006-01-02 15:04:05.999999")
	case fText:
		if c.src.kind == kBytes {
			if raw, err := base64.StdEncoding.DecodeString(v); err == nil {
				return string(raw)
			}
		}
	case fBytes:
		if raw, err := base64.StdEncoding.DecodeString(v); err == nil {
			return string(raw)
		}
	}
	return v
}

// rest pauses between queries so that the source can do its own work.
func rest(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
