package rest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/spread"
	"dcraft/platform/internal/contract"
)

type state struct {
	Load   *loading               `json:"load,omitempty"`
	Tables map[string]*tableState `json:"tables"`
}

type tableState struct {
	Columns map[string]string `json:"columns"`
	Newest  int64             `json:"newest,omitempty"` // of the cursor field
	Has     bool              `json:"has,omitempty"`    // Newest is set
	Known   appkit.KeySet     `json:"known"`            // keys that were sent, with a sum of the row
	Setup   string            `json:"setup"`            // a mark of the description. Another one means: read everything again
}

type loading struct {
	At     contract.Pos `json:"at"`
	Tables []string     `json:"tables"`
	Done   []string     `json:"done,omitempty"`
	Table  string       `json:"table,omitempty"`
	Page   string       `json:"page,omitempty"`
}

type reader struct {
	*source
	out    *appkit.Out
	st     state
	recent map[string]map[string]string // rows sent lately, for tables without Known
	whole  map[string]time.Time         // when a table was read completely
	saved  time.Time
}

func (g *source) Close() error { g.c.Close(); return nil }

func (g *source) Check(ctx context.Context) error {
	_, err := g.Discover(ctx)
	return err
}

var errEnough = errors.New("enough")

// Discover reads the first page of every table to find its columns.
func (g *source) Discover(ctx context.Context) ([]connect.Table, error) {
	var out []connect.Table
	for i := range g.tables {
		t, ts := &g.tables[i], &tableState{}
		err := g.list(ctx, t, "", "", func(rows []map[string]any, _ string) error {
			ts.learn(t, rows)
			for _, row := range rows {
				if _, err := key(t, row); err != nil {
					return fmt.Errorf("%s: %w", t.Name, err)
				}
			}
			if t.Cursor != nil && len(rows) > 0 {
				if _, ok := t.Cursor.read(rows[0][t.Cursor.Field]); !ok {
					return connect.Fatal(fmt.Errorf("%s: the field %q has no value of the format %s", t.Name, t.Cursor.Field, t.Cursor.Format))
				}
			}
			return errEnough
		})
		if err != nil && !errors.Is(err, errEnough) {
			return nil, appkit.Explain(err)
		}
		out = append(out, ts.table(t))
	}
	return out, nil
}

// learn adds the columns of new fields and says whether there were any. The type of a column
// never changes: a value that does not fit is kept aside by the base.
func (ts *tableState) learn(t *Table, rows []map[string]any) bool {
	if ts.Columns == nil {
		ts.Columns = map[string]string{}
	}
	before := len(ts.Columns)
	for name, kind := range t.Columns {
		ts.Columns[name] = kind
	}
	found := map[string]string{}
	for _, row := range rows {
		for name, v := range row {
			if name == "" || ts.Columns[name] != "" {
				continue
			}
			kind := ""
			switch v := v.(type) {
			case nil:
				continue
			case bool:
				kind = connect.Boolean
			case json.Number:
				if kind = connect.Long; strings.ContainsAny(v.String(), ".eE") || len(v.String()) > 18 {
					kind = connect.Double
				}
			default:
				kind = connect.String
			}
			switch old := found[name]; {
			case old == "" || old == kind:
				found[name] = kind
			case old == connect.Long && kind == connect.Double || old == connect.Double && kind == connect.Long:
				found[name] = connect.Double
			default:
				found[name] = connect.String
			}
		}
	}
	for name, kind := range found {
		ts.Columns[name] = kind
	}
	for _, k := range t.Key {
		if ts.Columns[k] == "" {
			ts.Columns[k] = connect.String
		}
	}
	return len(ts.Columns) > before
}

func (ts *tableState) table(t *Table) connect.Table {
	out := connect.Table{Schema: schema, Name: t.Name, Keys: t.Key}
	names := make([]string, 0, len(ts.Columns))
	for name := range ts.Columns {
		if !slices.Contains(t.Key, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, k := range t.Key {
		out.Columns = append(out.Columns, connect.Column{Name: k, Type: ts.Columns[k]})
	}
	for _, name := range names {
		out.Columns = append(out.Columns, connect.Column{Name: name, Type: ts.Columns[name], Nullable: true})
	}
	return out
}

// key names a row. It is JSON, so that keys of several fields cannot be mixed up.
func key(t *Table, row map[string]any) (string, error) {
	values := make([]any, len(t.Key))
	for i, k := range t.Key {
		switch v := row[k].(type) {
		case nil, map[string]any, []any:
			return "", connect.Fatal(fmt.Errorf("a row has no usable value in its key field %q", k))
		default:
			values[i] = v
		}
	}
	raw, err := json.Marshal(values)
	return string(raw), err
}

func sum(row map[string]any) string {
	raw, _ := json.Marshal(row) // names are sorted
	h := fnv.New64a()
	_, _ = h.Write(raw)
	return fmt.Sprintf("%x", h.Sum64())
}

func (t *Table) mark() string {
	raw, _ := json.Marshal(t)
	h := fnv.New64a()
	_, _ = h.Write(raw)
	return fmt.Sprintf("%x", h.Sum64())
}

func (g *source) Read(ctx context.Context, f *connect.Feed) error {
	return appkit.Explain(g.read(ctx, f))
}

func (g *source) read(ctx context.Context, f appkit.Feed) error {
	r := &reader{source: g, out: appkit.NewOut(f, schema), recent: map[string]map[string]string{}, whole: map[string]time.Time{}}
	if _, err := f.State(&r.st); err != nil {
		return err
	}
	if r.st.Tables == nil {
		r.st.Tables = map[string]*tableState{}
	}
	var used []*Table
	for i := range g.tables {
		t := &g.tables[i]
		if !r.out.Copied(t.Name) {
			continue
		}
		used = append(used, t)
		ts := r.st.Tables[t.Name]
		if ts == nil {
			ts = &tableState{Setup: t.mark()}
			r.st.Tables[t.Name] = ts
		} else if ts.Setup != t.mark() {
			ts.Setup, ts.Has = t.mark(), false
		}
		if len(ts.Columns) > 0 {
			ts.learn(t, nil)
			if err := f.Schema(ctx, ts.table(t)); err != nil {
				return err
			}
		}
	}
	if err := r.load(ctx, used); err != nil {
		return err
	}
	for {
		r.out.Now()
		for _, t := range used {
			if err := r.follow(ctx, t, r.st.Tables[t.Name]); err != nil {
				return err
			}
		}
		if time.Since(r.saved) > 10*time.Second {
			r.saved = time.Now()
			if err := r.out.Save(ctx, r.st); err != nil {
				return err
			}
		}
		if err := appkit.Sleep(ctx, r.poll); err != nil {
			return err
		}
	}
}

func (r *reader) load(ctx context.Context, used []*Table) error {
	tables := r.out.Unloaded()
	if len(tables) == 0 {
		r.st.Load = nil // void, see Wanted.Loaded
		return nil
	}
	l := r.st.Load
	if l == nil || !slices.Equal(l.Tables, tables) {
		l = &loading{At: r.out.StartLoad(contract.Pos{}), Tables: tables}
		r.st.Load = l
		if err := r.out.Save(ctx, r.st); err != nil {
			return err
		}
	} else {
		r.out.StartLoad(l.At)
	}
	for _, t := range used {
		if !r.out.Wants(t.Name) || slices.Contains(l.Done, t.Name) {
			continue
		}
		if l.Table != t.Name {
			l.Table, l.Page = t.Name, ""
		}
		if k := t.Paging.Type; k != "page" && k != "offset" { // other places do not stay valid
			l.Page = ""
		}
		ts := r.st.Tables[t.Name]
		// Followed from what this load finds: a change that comes later has a later cursor.
		newest, has := ts.Newest, ts.Has
		err := r.list(ctx, t, "", l.Page, func(rows []map[string]any, next string) error {
			if _, err := r.send(ctx, t, ts, rows, true); err != nil {
				return err
			}
			r.out.Progress(ctx, schema, t.Name, r.out.Sent[t.Name], 0)
			if l.Page = next; time.Since(r.saved) < 10*time.Second {
				return nil
			}
			r.saved = time.Now()
			return r.out.Save(ctx, r.st)
		})
		if err != nil {
			return err
		}
		if len(ts.Columns) == 0 { // no rows yet
			ts.learn(t, nil)
			if err := r.out.Feed.Schema(ctx, ts.table(t)); err != nil {
				return err
			}
		}
		if has && newest < ts.Newest { // others were loaded before and still need what came since
			ts.Newest = newest
		}
		l.Done = append(l.Done, t.Name)
		if err := r.out.Save(ctx, r.st); err != nil {
			return err
		}
	}
	r.st.Load = nil
	return r.out.Loaded(ctx, r.st, tables...)
}

// send sends the rows of a page that changed, and returns the keys of all.
func (r *reader) send(ctx context.Context, t *Table, ts *tableState, rows []map[string]any, load bool) ([]string, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	if ts.learn(t, rows) || len(ts.Columns) == 0 {
		if err := r.out.Flush(ctx); err != nil {
			return nil, err
		}
		if err := r.out.Feed.Schema(ctx, ts.table(t)); err != nil {
			return nil, err
		}
	}
	type ready struct {
		sum    string
		values map[string]any
		err    error
	}
	ids, all := make([]string, len(rows)), make([]ready, len(rows))
	spread.Each(len(rows), 100, func(i int) {
		one := &all[i]
		if ids[i], one.err = key(t, rows[i]); one.err != nil {
			return
		}
		one.sum, one.values = sum(rows[i]), make(map[string]any, len(rows[i]))
		for name, v := range rows[i] {
			if name != "" {
				one.values[name] = plain(v)
			}
		}
	})
	for i, one := range all {
		if one.err != nil {
			return ids[:i], fmt.Errorf("%s: %w", t.Name, one.err)
		}
		if err := r.one(ctx, t, ts, rows[i], ids[i], one.sum, one.values, load); err != nil {
			return ids[:i], err
		}
	}
	return ids, nil
}

func (r *reader) one(ctx context.Context, t *Table, ts *tableState, row map[string]any, id, now string, values map[string]any, load bool) error {
	if t.Cursor != nil {
		if n, ok := t.Cursor.read(row[t.Cursor.Field]); ok && (!ts.Has || n > ts.Newest) {
			ts.Newest, ts.Has = n, true
		}
	}
	if t.tracked() {
		if !load && ts.Known.Has(id) && ts.Known.Get(id) == now {
			return nil
		}
	} else if !load && r.recent[t.Name][id] == now {
		return nil
	}
	if err := r.out.Put(ctx, t.Name, values); err != nil {
		return err
	}
	if !t.tracked() {
		if m := r.recent[t.Name]; m == nil || len(m) > 100_000 {
			r.recent[t.Name] = map[string]string{}
		}
		r.recent[t.Name][id] = now
		return nil
	}
	if load && ts.Known.Has(id) { // connections that were loaded before did not get this row
		return nil
	}
	return ts.Known.Set(id, now)
}

// tracked says whether the keys are remembered: to notice deletes, or because only a comparison
// shows what changed.
func (t *Table) tracked() bool { return t.Complete || t.Cursor == nil }

func (r *reader) follow(ctx context.Context, t *Table, ts *tableState) error {
	if t.Cursor != nil && ts.Has {
		err := r.list(ctx, t, t.Cursor.write(ts.Newest), "", func(rows []map[string]any, _ string) error {
			_, err := r.send(ctx, t, ts, rows, false)
			return err
		})
		if err != nil || !t.Complete || time.Since(r.whole[t.Name]) < r.compare {
			return err
		}
	}
	return r.compareAll(ctx, t, ts)
}

// compareAll reads the whole list. A row is deleted only after it was missing twice: pages can
// shift while they are read.
func (r *reader) compareAll(ctx context.Context, t *Table, ts *tableState) error {
	missing := map[string]bool{}
	if t.Complete {
		for _, id := range ts.Known.All() {
			missing[id] = true
		}
	}
	for pass := 0; pass == 0 || pass == 1 && len(missing) > 0; pass++ {
		err := r.list(ctx, t, "", "", func(rows []map[string]any, _ string) error {
			ids, err := r.send(ctx, t, ts, rows, false)
			for _, id := range ids {
				delete(missing, id)
			}
			return err
		})
		if err != nil {
			return err
		}
	}
	for id := range missing {
		var values []any
		if err := r.c.Decode([]byte(id), &values); err != nil || len(values) != len(t.Key) {
			ts.Known.Remove(id) // the key fields were changed in the settings
			continue
		}
		where := map[string]any{}
		for i, k := range t.Key {
			where[k] = values[i]
		}
		if err := r.out.Delete(ctx, t.Name, where); err != nil {
			return err
		}
		ts.Known.Remove(id)
	}
	r.whole[t.Name] = time.Now()
	return nil
}
