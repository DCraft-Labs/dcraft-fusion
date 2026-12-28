package sqlserver

import (
	"context"
	"fmt"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
)

const loadFor = 5 * time.Second // then changes are followed for a while, so that they are not removed meanwhile

// load reads some pages of the first table that is not finished. It returns false when all are.
//
// Every page is read later than the position that was sent last, so it can only be newer. The
// changes that made it newer follow afterwards and end in the same rows.
func (r *reader) load(ctx context.Context) (bool, error) {
	for _, k := range r.order {
		p := r.st.Tables[k]
		if p == nil || p.Phase == "" {
			continue
		}
		if p.Phase == loading && p.After == nil {
			p.Begin = r.st.At // changes up to here were sent before the load began, and it shows them
		}
		t := r.known[k]
		for end := time.Now().Add(loadFor); time.Now().Before(end); {
			more, err := r.page(ctx, t, p)
			if err != nil {
				return false, err
			}
			if more {
				continue
			}
			if p.Phase == loading {
				if err := r.f.TableLoaded(ctx, t.schema, t.name, p.Rows); err != nil {
					return false, err
				}
				w := r.wanted[k]
				w.Loaded = true
				r.wanted[k] = w
			}
			p.finish()
			return true, nil
		}
		if p.Phase == loading {
			r.f.Progress(ctx, t.schema, t.name, p.Rows, t.rows)
		}
		return true, nil
	}
	return false, nil
}

// pageQuery reads the rows after a key. The text of the key is turned back into its own type.
func pageQuery(t *table, cols []column, after []string) (string, []any) {
	reads, order := make([]string, len(cols)), make([]string, len(t.keys))
	for i, c := range cols {
		reads[i] = c.read()
	}
	for i, k := range t.keys {
		order[i] = quote(k)
	}
	where, args := "", make([]any, len(after))
	if len(after) > 0 {
		var or []string
		same := ""
		for i, k := range t.keys {
			p, _ := t.column(k).param(i + 1)
			args[i] = after[i]
			or = append(or, "("+same+quote(k)+" > "+p+")")
			same += quote(k) + " = " + p + " AND "
		}
		where = " WHERE " + strings.Join(or, " OR ")
		if len(or) > 1 { // lets SQL Server start at the right place of the index
			p, _ := t.column(t.keys[0]).param(1)
			where = " WHERE " + order[0] + " >= " + p + " AND (" + strings.Join(or, " OR ") + ")"
		}
	}
	return fmt.Sprintf("SELECT TOP (%d) %s FROM %s%s ORDER BY %s", pageRows, strings.Join(reads, ", "), t.quoted(), where, strings.Join(order, ", ")), args
}

// page sends one page and returns false after the last one.
func (r *reader) page(ctx context.Context, t *table, p *progress) (bool, error) {
	in := t.instance(p.Instance)
	if in == nil {
		return false, fmt.Errorf("the capture instance of %s is gone", t)
	}
	cols, _ := t.copied(in)
	query, args := pageQuery(t, cols, p.After)
	asked := time.Now()
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return false, explain(err)
	}
	defer rows.Close()
	scan, err := newScanner(rows, cols, 0)
	if err != nil {
		return false, err
	}
	at := make([]int, len(t.keys))
	for i, k := range t.keys {
		for j, c := range cols {
			if c.name == k {
				at[i] = j
			}
		}
	}
	var batch []connect.Change
	size, count := 0, 0
	after := make([]string, len(t.keys))
	for size < pageBytes && rows.Next() {
		row, n, err := scan.next()
		if err != nil {
			return false, fmt.Errorf("a row of %s: %w", t, err)
		}
		for i, j := range at {
			if after[i], err = keyText(scan.raw[j], scan.kinds[j]); err != nil {
				return false, fmt.Errorf("a row of %s: %w", t, err)
			}
		}
		batch, size, count = append(batch, connect.Change{Row: row, TS: now()}), size+n, count+1
	}
	full := size >= pageBytes || count == pageRows
	if err := rows.Err(); err != nil {
		return false, explain(err)
	}
	if count == 0 {
		return false, nil
	}
	rows.Close()
	took := time.Since(asked)
	if err := r.send(ctx, t, p, batch); err != nil {
		return false, err
	}
	if p.Phase == again {
		r.f.Rest(ctx, took)
	}
	p.After, p.Rows = after, p.Rows+int64(count)
	return full, nil
}

func (r *reader) send(ctx context.Context, t *table, p *progress, batch []connect.Change) error {
	if p.Phase == loading {
		return r.f.Load(ctx, t.schema, t.name, p.Begin.safe(), batch)
	}
	if r.at != r.st.At {
		r.at, r.extra = r.st.At, 0
	}
	for i := range batch {
		r.extra++
		batch[i].Op, batch[i].Pos = "UPDATE", r.st.At.pos(done+r.extra)
	}
	return r.f.Rows(ctx, t.schema, t.name, batch)
}
