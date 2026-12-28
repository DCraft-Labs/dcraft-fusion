package proof

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/worker"
)

const copyReadTime = 2 * time.Hour // one statement reads a whole table

// postgresCopy reads a table of a PostgreSQL destination.
type postgresCopy struct {
	*postgresSource
	kinds map[string]kind
}

var _ connect.TextReader = (*postgresCopy)(nil)

func openPostgresCopy(ctx context.Context, at *place) (*postgresCopy, error) {
	s := at.Settings
	if s["ssh_config"] != nil {
		return nil, worker.Permanent(errors.New("destinations behind an SSH tunnel cannot be compared"))
	}
	ssl, _ := s["ssl_config"].(map[string]any)
	first := func(names ...string) string { return setting(s, names...) }
	t := &task{Source: address{Engine: "postgres", Host: s.Str("host"), Port: s.Int("port", 5432), Database: first("database_name", "database", "dbname"),
		Username: first("username", "user"), Password: s.Str("password"), SSL: s.Bool("ssl_enabled", false), SSLConfig: ssl}, SourceSchema: at.Schema, SourceTable: at.Table}
	d, err := openPostgres(ctx, t)
	if err != nil {
		return nil, atDestination(err)
	}
	p := d.(*postgresSource)
	if _, err := p.conn.Exec(ctx, fmt.Sprintf("SET statement_timeout = %d", copyReadTime.Milliseconds())); err != nil {
		p.close()
		return nil, errors.New("the session at the destination cannot be prepared")
	}
	return &postgresCopy{postgresSource: p, kinds: map[string]kind{}}, nil
}

func (p *postgresCopy) Close() error               { p.close(); return nil }
func (p *postgresCopy) Named(column string) string { return column }

var storedAs = map[kind]string{kText: connect.String, kWhole: connect.Long, kDecimal: connect.Decimal, kReal64: connect.Double, kReal32: connect.Float,
	kBool: connect.Boolean, kDate: connect.Date, kMoment: connect.Timestamp, kMomentZone: connect.Timestamptz, kClock: connect.Time,
	kBytes: connect.Binary, kUUID: connect.String, kJSON: connect.Struct}

func (p *postgresCopy) Stored(ctx context.Context, schema, name string) (*connect.Stored, error) {
	found := false
	err := p.query(ctx, `SELECT n.nspname, c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE lower(n.nspname) = lower($1) AND lower(c.relname) = lower($2) AND c.relkind IN ('r', 'p', 'v', 'm', 'f')
ORDER BY (n.nspname = $1 AND c.relname = $2) DESC LIMIT 1`, []any{schema, name}, func(r [][]byte) error {
		p.schema, p.name, found = string(r[0]), string(r[1]), true
		return nil
	})
	if err != nil || !found {
		return nil, atDestination(err)
	}
	cols, err := p.columns(ctx)
	if err != nil {
		return nil, atDestination(err)
	}
	out := &connect.Stored{Schema: p.schema, Name: p.name}
	for _, c := range cols {
		p.kinds[c.name] = c.kind
		out.Columns = append(out.Columns, connect.StoredColumn{Column: connect.Column{Name: c.name, Type: storedAs[c.kind]}, Native: c.typeName})
	}
	return out, nil
}

// there says where an error happened: the same code reads sources.
type there struct{ error }

func (t there) Error() string {
	return strings.ReplaceAll(t.error.Error(), "the source", "the destination")
}
func (t there) Unwrap() error { return t.error }

func atDestination(err error) error {
	if err == nil {
		return nil
	}
	return there{err}
}

func (p *postgresCopy) ReadRows(ctx context.Context, r connect.Reading, each func([][]byte) error) error {
	list := make([]string, len(r.Columns))
	bytes := []int{}
	for i, c := range r.Columns {
		list[i] = p.selected(sourceColumn{name: c.Name, kind: p.kinds[c.Name], typeName: c.Native})
		if p.kinds[c.Name] == kBytes {
			bytes = append(bytes, i)
		}
	}
	query, args, where := "SELECT "+strings.Join(list, ", ")+" FROM "+p.table(), []any{}, []string{}
	if r.First != nil {
		if _, err := connect.HashList(r.Hashes); err != nil {
			return err
		}
		args = append(args, "{"+strings.Join(r.Hashes, ",")+"}")
		where = append(where, fmt.Sprintf("encode(sha256(convert_to(%s::text, 'UTF8')), 'hex') = ANY($%d::text[])", p.quote(r.First.Name), len(args)))
	}
	if r.Since != nil {
		args = append(args, r.Since.At.UTC().Format(time.DateTime))
		where = append(where, fmt.Sprintf("%s >= $%d::timestamp", p.quote(r.Since.Column.Name), len(args)))
	}
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	return atDestination(p.query(ctx, query, args, func(row [][]byte) error {
		if len(bytes) > 0 {
			row = slices.Clone(row)
			for _, i := range bytes {
				if row[i] != nil {
					row[i] = []byte(p.text(kBytes, row[i]))
				}
			}
		}
		return each(row)
	}))
}
