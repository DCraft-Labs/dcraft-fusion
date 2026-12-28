package oracle

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
)

const findRows = 100

func (s *source) Traits(ctx context.Context, w connect.Wanted) (connect.Traits, error) {
	t, err := s.compared(ctx, w)
	if err != nil {
		return connect.Traits{}, err
	}
	for _, k := range t.keys { // columns for times keep microseconds
		if c := t.column(k); strings.HasPrefix(c.kind, "TIMESTAMP") && (c.scale == nil || *c.scale > 6) {
			return connect.Traits{}, connect.Fatal(fmt.Errorf("the key column %s of %s has more than six digits after the second. A copy keeps six, so its rows cannot be told apart", k, t))
		}
	}
	return connect.Traits{}, nil
}

func (s *source) Mark(ctx context.Context, _ connect.Wanted) (connect.Mark, error) {
	at, err := s.now(ctx)
	if err != nil {
		return nil, err
	}
	return connect.UpTo(contract.Pos(safe(at))), nil
}

// compared finds a table as the reader sees it.
func (s *source) compared(ctx context.Context, w connect.Wanted) (*table, error) {
	all, err := s.tables(ctx, w.Schema, w.Name)
	if err != nil {
		return nil, err
	}
	t := all[tableKey(w.Schema, w.Name)]
	if t == nil {
		return nil, connect.Fatal(fmt.Errorf("the login cannot see the table %s.%s", w.Schema, w.Name))
	}
	if len(w.Keys) > 0 {
		t.keys = slices.Clone(w.Keys)
	}
	for _, k := range t.keys {
		if c := t.column(k); c == nil {
			return nil, connect.Fatal(fmt.Errorf("%s has no column %s any more", t, k))
		} else if _, ok := c.param(1); !ok {
			return nil, connect.Fatal(fmt.Errorf("%s: rows cannot be looked up by the key column %s of the type %s", t, k, c.kind))
		}
	}
	return t, nil
}

func (s *source) Find(ctx context.Context, w connect.Wanted, keys []map[string]any) (out []map[string]any, err error) {
	t, err := s.compared(ctx, w)
	if err != nil {
		return nil, err
	}
	cols := t.copied()
	for part := range slices.Chunk(keys, findRows) {
		var or []string
		var args []any
		for _, key := range part {
			var and []string
			for _, k := range t.keys {
				c := t.column(k)
				text, err := c.given(key[k])
				if err != nil {
					return nil, connect.Fatal(fmt.Errorf("%s: the key column %s: %w", t, k, err))
				}
				args = append(args, c.bind(text))
				p, _ := c.param(len(args))
				and = append(and, "t."+quote(k)+" = "+p)
			}
			or = append(or, "("+strings.Join(and, " AND ")+")")
		}
		found, err := s.some(ctx, cols, "SELECT "+strings.Join(readsOf(cols), ", ")+" FROM "+t.quoted()+" t WHERE "+strings.Join(or, " OR "), args)
		if err != nil {
			return nil, fmt.Errorf("rows of %s: %w", t, err)
		}
		out = append(out, found...)
	}
	return out, nil
}

func (s *source) some(ctx context.Context, cols []column, query string, args []any) (out []map[string]any, err error) {
	rows, err := s.data.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, explain(err)
	}
	defer rows.Close()
	raw := make([]any, len(readsOf(cols)))
	into := make([]any, len(raw))
	for i := range raw {
		into[i] = &raw[i]
	}
	for rows.Next() {
		if err := rows.Scan(into...); err != nil {
			return nil, explain(err)
		}
		row, err := rowOf(cols, raw)
		if err != nil {
			return nil, told{err}
		}
		out = append(out, row)
	}
	return out, explain(rows.Err())
}

// given turns a key value, written as contract/README.md says, into the text that param reads.
func (c column) given(v any) (string, error) {
	if v == nil {
		return "", errors.New("it has no value")
	}
	text := fmt.Sprint(v)
	switch c.kind {
	case "RAW":
		raw, err := base64.StdEncoding.DecodeString(text)
		if err != nil {
			return "", errors.New("its value is not base64")
		}
		return strings.ToUpper(hex.EncodeToString(raw)), nil
	case "DATE", "TIMESTAMP", "TIMESTAMP WITH LOCAL TIME ZONE":
		at, err := time.Parse("2006-01-02T15:04:05", strings.TrimSuffix(text, "Z"))
		if err != nil {
			return "", errors.New("its value is not a date and time")
		}
		if c.kind == "DATE" {
			return at.Format(" 2006-01-02T15:04:05"), nil
		}
		return at.Format(" 2006-01-02T15:04:05.000000000"), nil
	}
	return text, nil
}

var _ interface {
	connect.Comparable
	connect.Finder
} = (*source)(nil)
