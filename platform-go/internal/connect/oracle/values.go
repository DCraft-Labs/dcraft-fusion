package oracle

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"dcraft/platform/internal/connect"
)

// A new row is sent as the log has it, which saves looking it up. That is only done where it cannot differ from what
// a query would show: for plain types, for rows of an ordinary size, when no part of the transaction was taken back,
// and when the owner of the database put no rule on what this login may see. Rows of every batch are looked up as a
// proof, so that a masked column is noticed too.

const (
	plainSQL   = 4000 // characters of a change; a longer row can be stored in parts
	plainWidth = 250  // columns; a wider row is always stored in parts
	proofs     = ownKeys
	lookers    = 4 // queries for rows that run at the same time
)

// asks is what the lines about a table are searched for.
type asks struct {
	of    *table
	keys  map[string]bool
	old   []string        // names of the key columns in rows from before a change of the table
	all   map[string]bool // every column, nil when rows are always looked up
	cols  []column
	shape int // see key.Shape
}

func (r *reader) asks(k string) *asks {
	t, p := r.known[k], r.st.Tables[k]
	a := &asks{of: t, keys: map[string]bool{}, old: make([]string, len(t.keys)), cols: t.copied(), shape: r.shapes[k]}
	for i, name := range t.keys {
		a.keys[name] = true
		if i < len(p.Places) {
			a.old[i] = fmt.Sprintf("COL %d", p.Places[i])
			a.keys[a.old[i]] = true
		}
	}
	if len(a.cols) > plainWidth || r.ruled[k] {
		return a
	}
	all := map[string]bool{}
	for name := range a.keys {
		all[name] = true
	}
	for _, c := range a.cols {
		if _, plain := c.param(1); !plain {
			return a
		}
		all[c.name] = true
	}
	a.all = all
	return a
}

// parsed is what a line says, read without knowing the lines before it.
type parsed struct {
	touched
	row []any // the new row, in the order of the columns, or nil
	err error
}

func (a *asks) parse(l line, charset string) *parsed {
	out, want := &parsed{}, a.keys
	plain := l.op == opInsert && a.all != nil && !l.mismatch && len(l.sql) <= plainSQL
	if plain {
		want = a.all
	}
	if out.touched, out.err = parseRedo(l.sql, want); out.err != nil || !plain {
		return out
	}
	row := make([]any, len(a.cols))
	for i, c := range a.cols {
		v, there := out.after[c.name]
		if !there {
			return out
		}
		if v.null {
			continue
		}
		text, err := c.keyText(v, charset)
		if err != nil {
			return out
		}
		if row[i], err = c.value(text); err != nil {
			return out
		}
	}
	out.row = row
	return out
}

// proof tells for which columns of a table the log has shown the same as a query.
type proof struct {
	shape *table
	cols  []bool
}

// rowsOf returns the changes for these keys: from the log where that is proved, and else by looking them up.
func (r *reader) rowsOf(ctx context.Context, k string, rows []key) ([]connect.Change, error) {
	t := r.known[k]
	cols := t.copied()
	out := make([]connect.Change, len(rows))
	var logged, ask []int
	for i, one := range rows {
		if one.Row != nil && one.Shape == r.shapes[k] && len(one.Row) == len(cols) && !r.ruled[k] {
			logged = append(logged, i)
		} else {
			ask = append(ask, i)
		}
	}
	p := r.proofs[k]
	if p == nil || p.shape != t {
		p = &proof{shape: t, cols: make([]bool, len(cols))}
		r.proofs[k] = p
	}
	tests := map[int]bool{}
	for n := range min(len(logged), proofs) {
		i := logged[n*len(logged)/min(len(logged), proofs)]
		tests[i] = true
		ask = append(ask, i)
	}
	if err := r.lookUp(ctx, k, rows, ask, out); err != nil {
		return nil, err
	}
	if r.known[k] != t { // it changed a moment ago
		return out, r.lookUp(ctx, k, rows, logged, out)
	}
	same := true
	for i := range tests {
		if out[i].Op == "DELETE" {
			continue // it is gone, which proves nothing
		}
		out[i].Op = "INSERT" // as the log says
		for n, c := range cols {
			switch is := out[i].Row[c.name]; {
			case fmt.Sprint(is) != fmt.Sprint(rows[i].Row[n]):
				same = false // changed since, or masked
			case is != nil:
				p.cols[n] = true
			}
		}
	}
	if !same {
		clear(p.cols)
	}
	ask = ask[:0]
next:
	for _, i := range logged {
		if tests[i] {
			continue
		}
		row := make(map[string]any, len(cols))
		for n, c := range cols {
			v := rows[i].Row[n]
			if v != nil && !p.cols[n] {
				ask = append(ask, i)
				continue next
			}
			row[c.name] = v
		}
		one := connect.Change{Op: "INSERT", Key: make(map[string]any, len(t.keys)), Row: row, Pos: rows[i].Pos, TS: rows[i].At}
		for _, name := range t.keys {
			one.Key[name] = row[name]
		}
		out[i] = one
	}
	return out, r.lookUp(ctx, k, rows, ask, out)
}

// lookUp reads the present state of the rows with these numbers into out, over several connections.
func (r *reader) lookUp(ctx context.Context, k string, rows []key, which []int, out []connect.Change) error {
	if len(which) == 0 {
		return nil
	}
	for try := 0; ; try++ {
		err := r.lookAll(ctx, r.known[k], rows, which, out)
		if code(err) != 904 || try > 0 {
			return explain(err)
		}
		r.shape.Lock()           // the log is read at the same time
		err = r.describe(ctx, k) // a column was dropped a moment ago
		r.shape.Unlock()
		if err != nil {
			return explain(err)
		}
	}
}

func (r *reader) lookAll(ctx context.Context, t *table, rows []key, which []int, out []connect.Change) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	work := parts(which, ownKeys)
	next, errs := make(chan []int, len(work)), make([]error, min(lookers, len(work)))
	for _, part := range work {
		next <- part
	}
	close(next)
	var all sync.WaitGroup
	for n := range errs {
		all.Go(func() {
			for part := range next {
				some := make([]key, len(part))
				for i, at := range part {
					some[i] = rows[at]
				}
				got, err := r.fetch(ctx, t, some)
				if err != nil {
					errs[n] = err
					stop()
					return
				}
				for i, at := range part {
					out[at] = got[i]
				}
			}
		})
	}
	all.Wait()
	var first error
	for _, err := range errs { // not those that only ended because another one failed
		if err != nil && (first == nil || errors.Is(first, context.Canceled)) {
			first = err
		}
	}
	return first
}

// rules notes the tables for which the owner of the database decides row by row what a login may see.
func (r *reader) rules(ctx context.Context) error {
	found := map[string]bool{}
	for _, owners := range parts(r.owners, 900) {
		list := ""
		for i, name := range owners {
			if i > 0 {
				list += ", "
			}
			list += text(name)
		}
		rows, err := r.data.QueryContext(ctx, "SELECT OBJECT_OWNER, OBJECT_NAME FROM ALL_POLICIES WHERE OBJECT_OWNER IN ("+list+")")
		if code(err) == 942 || code(err) == 1031 { // it cannot be known
			for _, k := range r.order {
				found[k] = true
			}
			break
		}
		if err != nil {
			return explain(err)
		}
		for rows.Next() {
			var schema, name string
			if err := rows.Scan(&schema, &name); err != nil {
				rows.Close()
				return explain(err)
			}
			found[tableKey(schema, name)] = true
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return explain(err)
		}
	}
	r.ruled = found
	return nil
}
