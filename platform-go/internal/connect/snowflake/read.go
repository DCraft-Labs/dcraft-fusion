package snowflake

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
)

var _ connect.TextReader = (*destination)(nil)

func (d *destination) Named(column string) string { return d.name(column) }

// Stored also describes tables that another tool made, also with names in small letters.
func (d *destination) Stored(ctx context.Context, schema, name string) (*connect.Stored, error) {
	c, err := d.session(ctx)
	if err != nil {
		return nil, err
	}
	out := &connect.Stored{}
	err = c.QueryRowContext(ctx, "SELECT TABLE_SCHEMA, TABLE_NAME FROM "+quote(d.database)+".INFORMATION_SCHEMA.TABLES"+
		" WHERE UPPER(TABLE_SCHEMA) = UPPER(?) AND UPPER(TABLE_NAME) = UPPER(?) ORDER BY IFF(TABLE_SCHEMA = ? AND TABLE_NAME = ?, 0, 1) LIMIT 1",
		schema, name, d.name(schema), d.name(name)).Scan(&out.Schema, &out.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, explain(err)
	}
	rows, err := c.QueryContext(ctx, "SELECT COLUMN_NAME, DATA_TYPE, NUMERIC_PRECISION, NUMERIC_SCALE FROM "+quote(d.database)+
		".INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? ORDER BY ORDINAL_POSITION", out.Schema, out.Name)
	if err != nil {
		return nil, explain(err)
	}
	defer rows.Close()
	for rows.Next() {
		var s stored
		var one connect.StoredColumn
		var p, scale sql.NullInt64
		if err := rows.Scan(&one.Name, &s.kind, &p, &scale); err != nil {
			return nil, explain(err)
		}
		s.p, s.s = int(p.Int64), int(scale.Int64)
		one.Native = s.String()
		switch s.kind {
		case "BOOLEAN":
			one.Type = connect.Boolean
		case "NUMBER":
			if one.Type, one.Precision, one.Scale = connect.Decimal, &s.p, &s.s; s.s == 0 && s.p <= 18 {
				one.Type = connect.Long
			}
		case "FLOAT":
			one.Type = connect.Double
		case "TEXT":
			one.Type = connect.String
		case "BINARY":
			one.Type = connect.Binary
		case "DATE":
			one.Type = connect.Date
		case "TIME":
			one.Type = connect.Time
		case "TIMESTAMP_NTZ":
			one.Type = connect.Timestamp
		case "TIMESTAMP_LTZ", "TIMESTAMP_TZ":
			one.Type = connect.Timestamptz
		case "VARIANT", "OBJECT", "ARRAY":
			one.Type = connect.Struct
		}
		out.Columns = append(out.Columns, one)
	}
	return out, explain(rows.Err())
}

const isoTime = `'YYYY-MM-DD"T"HH24:MI:SS.FF9'`

func readText(c connect.StoredColumn) string {
	q := quote(c.Name)
	switch c.Type {
	case connect.Double: // its text would be rounded, so the driver gives the number
		return q
	case connect.Binary:
		return "BASE64_ENCODE(" + q + ")"
	case connect.Date:
		return "TO_VARCHAR(" + q + ", 'YYYY-MM-DD')"
	case connect.Time:
		return "TO_VARCHAR(" + q + ", 'HH24:MI:SS.FF9')"
	case connect.Timestamp:
		return "TO_VARCHAR(" + q + ", " + isoTime + ")"
	case connect.Timestamptz:
		return "TO_VARCHAR(CONVERT_TIMEZONE('UTC', " + q + "), " + isoTime + ") || 'Z'"
	case connect.Struct:
		return "TO_JSON(" + q + ")"
	}
	return "TO_VARCHAR(" + q + ")"
}

func (d *destination) ReadRows(ctx context.Context, r connect.Reading, each func([][]byte) error) error {
	c, err := d.session(ctx)
	if err != nil {
		return err
	}
	list := make([]string, len(r.Columns))
	for i, one := range r.Columns {
		list[i] = readText(one)
	}
	query := "SELECT " + strings.Join(list, ", ") + " FROM " + quote(d.database) + "." + quote(r.Table.Schema) + "." + quote(r.Table.Name)
	var where []string
	if r.First != nil {
		hashes, err := connect.HashList(r.Hashes)
		if err != nil {
			return err
		}
		where = append(where, "SHA2(TO_VARCHAR("+quote(r.First.Name)+"), 256) IN ("+hashes+")")
	}
	if r.Since != nil { // the session runs in UTC
		where = append(where, quote(r.Since.Column.Name)+" >= '"+r.Since.At.UTC().Format(time.DateTime)+"'::TIMESTAMP_NTZ")
	}
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	rows, err := c.QueryContext(ctx, query)
	if err != nil {
		return explain(err)
	}
	defer rows.Close()
	raw, into, out := make([]any, len(list)), make([]any, len(list)), make([][]byte, len(list))
	for i := range raw {
		into[i] = &raw[i]
	}
	for rows.Next() {
		if err := rows.Scan(into...); err != nil {
			return errors.New("a row of Snowflake cannot be read as text")
		}
		for i, v := range raw {
			switch v := v.(type) {
			case nil:
				out[i] = nil
			case string:
				out[i] = []byte(v)
			case []byte:
				out[i] = v
			case float64:
				out[i] = strconv.AppendFloat(nil, v, 'g', -1, 64)
			default:
				return errors.New("a value of Snowflake came in an unknown form")
			}
		}
		if err := each(out); err != nil {
			return err
		}
	}
	return explain(rows.Err())
}
