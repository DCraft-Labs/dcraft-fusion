package appkit

// How the shared reader names, compares and describes rows.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"slices"
	"strconv"
	"strings"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/spread"
)

// send sends the rows of a page, except those that are the same as before, and returns the keys of all.
func (r *mirrorRun) send(ctx context.Context, k *Kind, t *mirrorTable, rows []map[string]any, load bool) ([]string, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	if t.learn(k, rows) {
		if err := r.out.Flush(ctx); err != nil {
			return nil, err
		}
		if err := r.out.Feed.Schema(ctx, t.layout(r.Schema, k)); err != nil {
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
		if ids[i], _, one.err = rowKey(k, rows[i]); one.err != nil {
			return
		}
		one.values = make(map[string]any, len(t.Columns))
		for name := range t.Columns {
			one.values[name] = flat(rows[i][name])
		}
		raw, _ := json.Marshal(one.values) // names are sorted
		h := fnv.New64a()
		_, _ = h.Write(raw)
		one.sum = strconv.FormatUint(h.Sum64(), 36)
	})
	for i, one := range all {
		if one.err != nil {
			return ids[:i], one.err
		}
		if err := r.one(ctx, k, t, rows[i], ids[i], one.sum, one.values, load); err != nil {
			return ids[:i], err
		}
	}
	return ids, nil
}

func (r *mirrorRun) one(ctx context.Context, k *Kind, t *mirrorTable, row map[string]any, id, sum string, values map[string]any, load bool) error {
	tracked := k.Complete
	if !load && (tracked && t.Known.Has(id) && t.Known.Get(id) == sum || r.recent[k.Name][id] == sum) {
		return nil
	}
	if err := r.out.Put(ctx, k.Name, values); err != nil {
		return err
	}
	r.sent = true
	if k.IDs != nil {
		n, err := number(row[k.Keys[0]])
		if err != nil {
			return connect.Fatal(fmt.Errorf("the key %q is not a whole number", k.Keys[0]))
		}
		t.IDs.Add(n)
		if err := t.IDs.TooLarge("records"); err != nil {
			return err
		}
	}
	if tracked {
		if load && t.Known.Has(id) { // connections loaded before did not get this row
			return nil
		}
		return t.Known.Set(id, sum)
	}
	if !load {
		if m := r.recent[k.Name]; m == nil || len(m) >= maxRecent {
			r.recent[k.Name] = map[string]string{}
		}
		r.recent[k.Name][id] = sum
	}
	return nil
}

func number(v any) (uint64, error) { return strconv.ParseUint(fmt.Sprint(v), 10, 64) }

// rowKey names a row. It is JSON, so that keys of several fields cannot be mixed up.
func rowKey(k *Kind, row map[string]any) (string, map[string]any, error) {
	values := make([]any, len(k.Keys))
	where := make(map[string]any, len(k.Keys))
	for i, name := range k.Keys {
		switch v := row[name].(type) {
		case nil, map[string]any, []any:
			return "", nil, connect.Fatal(fmt.Errorf("a row has no usable value in its key field %q", name))
		default:
			values[i], where[name] = v, v
		}
	}
	raw, err := json.Marshal(values)
	return string(raw), where, err
}

// flat writes nested values as JSON text.
func flat(v any) any {
	switch v.(type) {
	case map[string]any, []any:
		var b bytes.Buffer
		e := json.NewEncoder(&b)
		e.SetEscapeHTML(false)
		if e.Encode(v) != nil {
			return nil
		}
		return strings.TrimSpace(b.String())
	}
	return v
}

// learn adds the columns of new fields and says whether there were any. The type of a column
// never changes: a value that does not fit is kept aside by the base.
func (t *mirrorTable) learn(k *Kind, rows []map[string]any) bool {
	if t.Columns == nil {
		t.Columns = map[string]string{}
	}
	before := len(t.Columns)
	for name, kind := range k.Columns {
		t.Columns[name] = kind
	}
	found := map[string]string{}
	for _, row := range rows {
		for name, v := range row {
			if name == "" || t.Columns[name] != "" {
				continue
			}
			kind := connect.String
			switch v := v.(type) {
			case nil:
				continue
			case bool:
				kind = connect.Boolean
			case json.Number:
				if kind = connect.Long; strings.ContainsAny(v.String(), ".eE") || len(v.String()) > 18 {
					kind = connect.Double
				}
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
		t.Columns[name] = kind
	}
	for _, key := range k.Keys {
		if t.Columns[key] == "" {
			t.Columns[key] = connect.String
		}
	}
	return len(t.Columns) > before
}

func (t *mirrorTable) layout(schema string, k *Kind) connect.Table {
	out := connect.Table{Schema: schema, Name: k.Name, Keys: k.Keys}
	names := make([]string, 0, len(t.Columns))
	for name := range t.Columns {
		if !slices.Contains(k.Keys, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, key := range k.Keys {
		out.Columns = append(out.Columns, connect.Column{Name: key, Type: t.Columns[key]})
	}
	for _, name := range names {
		out.Columns = append(out.Columns, connect.Column{Name: name, Type: t.Columns[name], Nullable: true})
	}
	return out
}
