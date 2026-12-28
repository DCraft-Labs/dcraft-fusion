package oracle

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"dcraft/platform/internal/connect"
)

const (
	batchKeys = 5000 // rows that are sent together, at most
	batchHeld = 8 << 20
	ownKeys   = 100 // rows of one query
)

// emit sends the rows of ended transactions as they are now. A row that is gone was deleted.
//
// A row can already be newer than the change that led to it. The change that made it newer is
// still to come in the log and leads to the same row again.
func (r *reader) emit(ctx context.Context, done *pile) error {
	waiting, held := make([][]key, len(r.order)), make([]int, len(r.order))
	flush := func(n int) error {
		err := r.look(ctx, r.order[n], waiting[n])
		waiting[n], held[n] = nil, 0
		return err
	}
	err := done.each(func(one key) error {
		n := one.Table
		if !one.Emptied {
			waiting[n], held[n] = append(waiting[n], one), held[n]+one.size()
			if len(waiting[n]) >= batchKeys || held[n] >= batchHeld {
				return flush(n)
			}
			return nil
		}
		if err := flush(n); err != nil {
			return err
		}
		t, p := r.known[r.order[n]], r.st.Tables[r.order[n]]
		if one.Refill {
			p.repeat()
		}
		return r.f.Truncated(ctx, t.schema, t.name, one.Pos)
	})
	if err != nil {
		return err
	}
	for n := range waiting {
		if err := flush(n); err != nil {
			return err
		}
	}
	return nil
}

// look sends the present state of these rows, each one once.
func (r *reader) look(ctx context.Context, k string, list []key) error {
	if len(list) == 0 {
		return nil
	}
	last := map[string]int{}
	for i, one := range list {
		last[strings.Join(one.Values, "\x1f")] = i
	}
	var rows []key
	for i, one := range list {
		if last[strings.Join(one.Values, "\x1f")] == i {
			rows = append(rows, one)
		}
	}
	changes, err := r.rowsOf(ctx, k, rows)
	if err != nil {
		return err
	}
	w := r.wanted[k]
	return r.f.Rows(ctx, w.Schema, w.Name, changes)
}

// fetchQuery reads up to n rows by their keys. Every key comes back, also when its row is gone,
// and written by the database itself, so that it is the same text as in a loaded row.
func fetchQuery(t *table, n int) string {
	cols := t.copied()
	keys, reads, same := make([]string, len(t.keys)), readsOf(cols), make([]string, len(t.keys))
	for i, name := range t.keys {
		keys[i] = t.column(name).read(fmt.Sprintf("k.K%d", i+1))
		same[i] = fmt.Sprintf("t.%s = k.K%d", quote(name), i+1)
	}
	var from []string
	for i := range n {
		one := []string{strconv.Itoa(i) + " N"}
		for j, name := range t.keys {
			p, _ := t.column(name).param(i*len(t.keys) + j + 1)
			one = append(one, fmt.Sprintf("%s K%d", p, j+1))
		}
		from = append(from, "SELECT "+strings.Join(one, ", ")+" FROM DUAL")
	}
	return fmt.Sprintf("SELECT /*+ LEADING(k) USE_NL(t) */ k.N, NVL2(t.%s, 1, 0), %s, %s FROM (%s) k LEFT JOIN %s t ON %s",
		quote(t.keys[0]), strings.Join(keys, ", "), strings.Join(reads, ", "), strings.Join(from, " UNION ALL "), t.quoted(), strings.Join(same, " AND "))
}

func (r *reader) fetch(ctx context.Context, t *table, rows []key) ([]connect.Change, error) {
	size := 1 // few different queries, so that Oracle can keep them
	for size < len(rows) {
		size *= 10
	}
	args := make([]any, 0, size*len(t.keys))
	for i := range size {
		for j, v := range rows[min(i, len(rows)-1)].Values {
			args = append(args, t.column(t.keys[j]).bind(v))
		}
	}
	got, err := r.data.QueryContext(ctx, fetchQuery(t, size), args...)
	if err != nil {
		return nil, err
	}
	defer got.Close()
	cols := t.copied()
	out, seen := make([]connect.Change, len(rows)), 0
	raw := make([]any, len(t.keys)+len(readsOf(cols)))
	into := make([]any, len(raw)+2)
	var n, there int
	into[0], into[1] = &n, &there
	for i := range raw {
		into[i+2] = &raw[i]
	}
	for got.Next() {
		if err := got.Scan(into...); err != nil {
			return nil, err
		}
		if n >= len(rows) {
			continue // repeated to fill the query
		}
		c := connect.Change{Op: "DELETE", Key: map[string]any{}, Pos: rows[n].Pos, TS: rows[n].At}
		for i, name := range t.keys {
			if c.Key[name], err = t.column(name).value(raw[i]); err != nil {
				return nil, told{fmt.Errorf("a key of %s: %w", t, err)}
			}
		}
		if there == 1 {
			c.Op = "UPDATE"
			if c.Row, err = rowOf(cols, raw[len(t.keys):]); err != nil {
				return nil, told{fmt.Errorf("a row of %s: %w", t, err)}
			}
		}
		if out[n].Op != "" {
			return nil, told{connect.Fatal(fmt.Errorf("%s has two rows with the same key", t))}
		}
		out[n], seen = c, seen+1
	}
	if err := got.Err(); err != nil {
		return nil, err
	}
	if seen != len(rows) {
		return nil, told{fmt.Errorf("Oracle returned %d of %d rows of %s", seen, len(rows), t)}
	}
	return out, nil
}
