package sqlserver

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
)

const findRows = 100 // SQL Server takes at most 2100 parameters

func (s *source) Traits(ctx context.Context, w connect.Wanted) (connect.Traits, error) {
	t, _, err := s.compared(ctx, w)
	if err != nil {
		return connect.Traits{}, err
	}
	return connect.Traits{}, exactKeys(t)
}

// exactKeys refuses keys that no copy can hold exactly: columns for times keep microseconds.
func exactKeys(t *table) error {
	for _, k := range t.keys {
		switch c := t.column(k); c.kind {
		case "datetime2", "time", "datetimeoffset":
			if c.scale > 6 {
				return connect.Fatal(fmt.Errorf("the key column %s of %s has more than six digits after the second. A copy keeps six, so its rows cannot be told apart", k, t))
			}
		}
	}
	return nil
}

// moment is a time at the server. SQL Server copies committed changes to its change tables a
// little later, and does not tell a normal login how far its own log is. So the first entry that
// is captured after the moment shows that everything before it is captured too. Without changes
// SQL Server makes such an entry every five minutes.
type moment struct {
	s    *source
	at   string // text of the server
	goal lsn
}

const azureLate = 120 // seconds after which Azure SQL has captured everything; it makes no entries of its own

func (s *source) Mark(ctx context.Context, _ connect.Wanted) (connect.Mark, error) {
	m := &moment{s: s}
	if err := s.db.QueryRowContext(ctx, `SELECT CONVERT(varchar(30), GETDATE(), 126)`).Scan(&m.at); err != nil {
		return nil, explain(err)
	}
	return m, nil
}

func (m *moment) String() string { return m.at }

func (m *moment) Passed(ctx context.Context, _ json.RawMessage, safe contract.Pos) (bool, error) {
	if m.goal == (lsn{}) {
		var raw []byte
		var late bool
		err := m.s.db.QueryRowContext(ctx, `SELECT MIN(start_lsn), CASE WHEN DATEDIFF(SECOND, CONVERT(datetime, @p1, 126), GETDATE()) > @p2 THEN 1 ELSE 0 END
FROM cdc.lsn_time_mapping WHERE tran_end_time > CONVERT(datetime, @p1, 126)`, m.at, azureLate).Scan(&raw, &late)
		if err != nil {
			return false, explain(err)
		}
		at, ok := lsnOf(raw)
		if !ok && m.s.azure && late {
			at, _, err = m.s.newest(ctx)
			ok = err == nil
		}
		if err != nil || !ok {
			return false, err
		}
		m.goal = at
	}
	return safe.Compare(m.goal.safe()) >= 0, nil
}

// compared finds a table as the reader sees it.
func (s *source) compared(ctx context.Context, w connect.Wanted) (*table, []column, error) {
	var id int64
	if err := s.db.QueryRowContext(ctx, `SELECT ISNULL(OBJECT_ID(QUOTENAME(@p1) + N'.' + QUOTENAME(@p2)), 0)`, w.Schema, w.Name).Scan(&id); err != nil {
		return nil, nil, explain(err)
	}
	if id == 0 {
		return nil, nil, connect.Fatal(fmt.Errorf("the login cannot see the table %s.%s", w.Schema, w.Name))
	}
	all, err := s.tables(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if t := all[id]; t != nil && len(t.instances) > 0 {
		in := &t.instances[0]
		if len(w.Keys) > 0 {
			t.keys = slices.Clone(w.Keys)
		}
		if err := t.usable(in); err != nil {
			return nil, nil, err
		}
		cols, _ := t.copied(in)
		return t, cols, nil
	}
	return nil, nil, connect.Fatal(fmt.Errorf("change data capture is not enabled for %s.%s any more", w.Schema, w.Name))
}

func (s *source) Find(ctx context.Context, w connect.Wanted, keys []map[string]any) (out []map[string]any, err error) {
	t, cols, err := s.compared(ctx, w)
	if err != nil {
		return nil, err
	}
	reads := make([]string, len(cols))
	for i, c := range cols {
		reads[i] = c.read()
	}
	for part := range slices.Chunk(keys, max(findRows/len(t.keys), 1)) {
		var or []string
		var args []any
		for _, key := range part {
			var and []string
			for _, k := range t.keys {
				text, err := t.column(k).given(key[k])
				if err != nil {
					return nil, connect.Fatal(fmt.Errorf("%s: the key column %s: %w", t, k, err))
				}
				args = append(args, text)
				p, _ := t.column(k).param(len(args))
				and = append(and, quote(k)+" = "+p)
			}
			or = append(or, "("+strings.Join(and, " AND ")+")")
		}
		found, err := s.some(ctx, cols, "SELECT "+strings.Join(reads, ", ")+" FROM "+t.quoted()+" WHERE "+strings.Join(or, " OR "), args)
		if err != nil {
			return nil, fmt.Errorf("rows of %s: %w", t, err)
		}
		out = append(out, found...)
	}
	return out, nil
}

func (s *source) some(ctx context.Context, cols []column, query string, args []any) (out []map[string]any, err error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, explain(err)
	}
	defer rows.Close()
	scan, err := newScanner(rows, cols, 0)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		row, _, err := scan.next()
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, explain(rows.Err())
}

// given turns a key value, written as contract/README.md says, into the text that param reads.
func (c column) given(v any) (string, error) {
	switch c.kind {
	case "binary", "varbinary", "timestamp", "rowversion":
		text, _ := v.(string)
		raw, err := base64.StdEncoding.DecodeString(text)
		if err != nil {
			return "", errors.New("its value is not base64")
		}
		return "0x" + hex.EncodeToString(raw), nil
	case "bit":
		switch fmt.Sprint(v) {
		case "true", "1":
			return "1", nil
		}
		return "0", nil
	}
	if v == nil {
		return "", errors.New("it has no value")
	}
	return fmt.Sprint(v), nil
}

var _ interface {
	connect.Comparable
	connect.Finder
} = (*source)(nil)
