package clickhouse

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"

	"dcraft/platform/internal/connect"
)

var _ connect.TextReader = (*destination)(nil)

func (d *destination) Named(column string) string { return column }

// Stored also describes tables that another tool made.
func (d *destination) Stored(ctx context.Context, schema, name string) (*connect.Stored, error) {
	params := ch.Context(ctx, ch.WithParameters(ch.Parameters{"db": schema, "tb": name}))
	out := &connect.Stored{}
	err := d.db.QueryRow(params, `SELECT database, name FROM system.tables
WHERE lowerUTF8(database) = lowerUTF8({db:String}) AND lowerUTF8(name) = lowerUTF8({tb:String})
ORDER BY database = {db:String} AND name = {tb:String} DESC LIMIT 1`).Scan(&out.Schema, &out.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, explain(err)
	}
	have, err := d.look(ctx, out.Schema, out.Name)
	if err != nil || have == nil {
		return nil, err
	}
	for _, n := range have.names {
		c := connect.StoredColumn{Native: have.columns[n]}
		c.Column = readAs(have.columns[n])
		c.Name = n
		out.Columns = append(out.Columns, c)
	}
	if final(have.engine) {
		out.Note = "The table has the engine " + have.engine + ", so it was read with FINAL. A SELECT without FINAL can show old versions of rows."
	}
	return out, nil
}

// final tells whether an engine keeps old versions of rows until it merges them.
func final(engine string) bool {
	engine = strings.TrimPrefix(strings.TrimPrefix(engine, "Shared"), "Replicated")
	switch engine {
	case "ReplacingMergeTree", "CollapsingMergeTree", "VersionedCollapsingMergeTree", "CoalescingMergeTree":
		return true
	}
	return false
}

var inside = regexp.MustCompile(`^(?:Nullable|LowCardinality)\((.*)\)$`)

func bare(kind string) string {
	for {
		m := inside.FindStringSubmatch(kind)
		if m == nil {
			return kind
		}
		kind = m[1]
	}
}

func readAs(kind string) (c connect.Column) {
	kind = bare(kind)
	name, rest, _ := strings.Cut(kind, "(")
	switch name {
	case "Bool":
		c.Type = connect.Boolean
	case "Int8", "Int16", "Int32", "UInt8", "UInt16":
		c.Type = connect.Int
	case "Int64", "UInt32":
		c.Type = connect.Long
	case "UInt64", "Int128", "UInt128", "Int256", "UInt256":
		c.Type = connect.Decimal
	case "Decimal":
		c.Type = connect.Decimal
		p, s, _ := strings.Cut(strings.TrimSuffix(rest, ")"), ",")
		if a, err := strconv.Atoi(strings.TrimSpace(p)); err == nil {
			b, _ := strconv.Atoi(strings.TrimSpace(s))
			c.Precision, c.Scale = &a, &b
		}
	case "Float32":
		c.Type = connect.Float
	case "Float64":
		c.Type = connect.Double
	case "Date", "Date32":
		c.Type = connect.Date
	case "DateTime", "DateTime64":
		c.Type = connect.Timestamptz
	case "String", "FixedString", "UUID", "Enum8", "Enum16", "IPv4", "IPv6":
		c.Type = connect.String
	case "Array", "Map", "Tuple", "Nested", "JSON", "Object":
		c.Type = connect.Struct
	}
	return c
}

func readText(c connect.StoredColumn) string {
	q := quote(c.Name)
	switch c.Type {
	case connect.Timestamptz:
		return "toNullable(concat(replaceOne(toString(toTimeZone(" + q + ", 'UTC')), ' ', 'T'), 'Z'))"
	case connect.Struct:
		return "if(isNull(" + q + "), NULL, toJSONString(" + q + "))"
	}
	return "toNullable(toString(" + q + "))"
}

func (d *destination) ReadRows(ctx context.Context, r connect.Reading, each func([][]byte) error) error {
	t := &connect.Target{Schema: r.Table.Schema, Name: r.Table.Name}
	have, err := d.look(ctx, t.Schema, t.Name)
	if err != nil {
		return err
	}
	if have == nil {
		return connect.Fatal(fmt.Errorf("there is no table %s.%s in ClickHouse", t.Schema, t.Name))
	}
	if have.engine == "View" && have.comment == ours {
		versions, err := d.look(ctx, t.Schema, t.Name+"__versions")
		if err != nil {
			return err
		}
		if versions != nil {
			if ctx, err = d.newest(ctx, t, versions); err != nil {
				return err
			}
		}
	}
	list := make([]string, len(r.Columns))
	for i, c := range r.Columns {
		list[i] = readText(c)
	}
	query := "SELECT " + strings.Join(list, ", ") + " FROM " + view(t)
	if final(have.engine) {
		query += " FINAL"
	}
	var where []string
	if r.First != nil {
		hashes, err := connect.HashList(r.Hashes)
		if err != nil {
			return err
		}
		where = append(where, "lower(hex(SHA256(toString("+quote(r.First.Name)+")))) IN ("+hashes+")")
	}
	if r.Since != nil {
		where = append(where, "toDateTime64("+quote(r.Since.Column.Name)+", 6, 'UTC') >= toDateTime64('"+r.Since.At.UTC().Format(time.DateTime)+"', 6, 'UTC')")
	}
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	rows, err := d.db.Query(ctx, query)
	if err != nil {
		return explain(err)
	}
	defer rows.Close()
	values, into, out := make([]*string, len(list)), make([]any, len(list)), make([][]byte, len(list))
	for i := range values {
		into[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(into...); err != nil {
			return errors.New("a row of ClickHouse cannot be read as text")
		}
		for i, v := range values {
			if out[i] = nil; v != nil {
				out[i] = []byte(*v)
			}
		}
		if err := each(out); err != nil {
			return err
		}
	}
	return explain(rows.Err())
}
