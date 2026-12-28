package oracle

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
)

const loadFor = 5 * time.Second // then changes are followed for a while, so that their log is not removed meanwhile

// load reads some pages of the first table that is not finished. It returns false when all are.
func (r *reader) load(ctx context.Context) (bool, error) {
	for _, k := range r.order {
		p := r.st.Tables[k]
		if p.Phase == "" {
			continue
		}
		if p.Phase == loading && p.After == nil {
			p.Begin = max(p.Begin, r.st.At) // changes up to here were sent before the load began, so it must show them
		}
		t := r.known[k]
		for end := time.Now().Add(loadFor); time.Now().Before(end); {
			more, err := r.page(ctx, k, t, p)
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
			var all int64
			if t.rows != nil {
				all = *t.rows
			}
			r.f.Progress(ctx, t.schema, t.name, p.Rows, all)
		}
		return true, nil
	}
	return false, nil
}

// pageQuery reads the rows after a key, as of an SCN or, if it is 0, as they are now.
func pageQuery(t *table, after []string, asOf uint64) (string, []any) {
	cols := t.copied()
	reads, order := readsOf(cols), make([]string, len(t.keys))
	for i, k := range t.keys {
		order[i] = "t." + quote(k)
	}
	var or []string
	var args []any
	param := func(i int) string { // every use gets a number of its own
		c := t.column(t.keys[i])
		args = append(args, c.bind(after[i]))
		p, _ := c.param(len(args))
		return p
	}
	where := ""
	if len(after) > 0 {
		if len(order) > 1 { // lets Oracle start at the right place of the index
			where = order[0] + " >= " + param(0) + " AND "
		}
		for i := range order {
			var one []string
			for j := range i {
				one = append(one, order[j]+" = "+param(j))
			}
			or = append(or, "("+strings.Join(append(one, order[i]+" > "+param(i)), " AND ")+")")
		}
		where = " WHERE " + where + "(" + strings.Join(or, " OR ") + ")"
	}
	past := ""
	if asOf > 0 {
		past = " AS OF SCN " + decimal(asOf)
	}
	return fmt.Sprintf("SELECT /*+ FIRST_ROWS(%d) */ %s FROM %s%s t%s ORDER BY %s FETCH FIRST %d ROWS ONLY",
		pageRows, strings.Join(reads, ", "), t.quoted(), past, where, strings.Join(order, ", "), pageRows), args
}

// page sends one page and returns false after the last one.
//
// The first load shows the table as of the SCN where it began. When Oracle cannot look back that
// far, the present rows do as well: they can only be newer, and the changes that made them newer
// follow from the log.
func (r *reader) page(ctx context.Context, k string, t *table, p *progress) (bool, error) {
	asOf := p.Begin
	if p.Phase != loading || r.nowAnd[k] {
		asOf = 0
	}
	asked := time.Now()
	batch, after, full, err := r.fill(ctx, t, p.After, asOf)
	switch code(err) {
	case 1031, 1466, 1555, 8103, 8180, 8181, 22924, 1410, 904:
		if asOf > 0 {
			slog.Info("the first load reads the present rows, because Oracle cannot look back", "table", t.String(), "ora", code(err))
			r.nowAnd[k] = true
			return true, nil
		}
	}
	if err != nil {
		return false, explain(err)
	}
	if len(batch) == 0 {
		return false, nil
	}
	took := time.Since(asked)
	if p.Phase == loading {
		err = r.f.Load(ctx, t.schema, t.name, safe(p.Begin), batch)
	} else {
		if r.at != r.st.At {
			r.at, r.extra = r.st.At, 0
		}
		for i := range batch {
			r.extra++
			batch[i].Op, batch[i].Pos = "UPDATE", safe(r.st.At)
			batch[i].Pos[2] = r.extra
		}
		if err = r.f.Rows(ctx, t.schema, t.name, batch); err == nil {
			r.f.Rest(ctx, took)
		}
	}
	if err != nil {
		return false, err
	}
	p.After, p.Rows = after, p.Rows+int64(len(batch))
	return full, nil
}

func (r *reader) fill(ctx context.Context, t *table, from []string, asOf uint64) (batch []connect.Change, after []string, full bool, err error) {
	query, args := pageQuery(t, from, asOf)
	rows, err := r.data.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, false, err
	}
	defer rows.Close()
	cols := t.copied()
	raw := make([]any, len(readsOf(cols)))
	into, at := make([]any, len(raw)), make([]int, len(t.keys))
	for i := range raw {
		into[i] = &raw[i]
	}
	for i, k := range t.keys {
		at[i] = spot(cols, k)
	}
	after = make([]string, len(t.keys))
	size, now := 0, time.Now().UnixMilli()
	for size < pageBytes && rows.Next() {
		if err := rows.Scan(into...); err != nil {
			return nil, nil, false, err
		}
		row, err := rowOf(cols, raw)
		if err != nil {
			return nil, nil, false, told{fmt.Errorf("a row of %s: %w", t, err)}
		}
		for _, v := range raw {
			switch v := v.(type) {
			case string:
				size += len(v)
			case []byte:
				size += len(v)
			}
			size += 8
		}
		for i, j := range at {
			text, ok := raw[j].(string)
			if !ok {
				return nil, nil, false, told{fmt.Errorf("a key of %s came as %T", t, raw[j])}
			}
			after[i] = text
		}
		batch = append(batch, connect.Change{Row: row, TS: now})
	}
	return batch, after, size >= pageBytes || len(batch) == pageRows, rows.Err()
}
