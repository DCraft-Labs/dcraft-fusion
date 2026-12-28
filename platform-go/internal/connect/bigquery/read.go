package bigquery

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	bq "cloud.google.com/go/bigquery"
	"google.golang.org/api/iterator"

	"dcraft/platform/internal/connect"
)

var _ connect.TextReader = (*destination)(nil)

func (d *destination) Named(column string) string { return name(column) }

// Stored also describes tables that another tool made.
func (d *destination) Stored(ctx context.Context, schema, table string) (*connect.Stored, error) {
	meta, err := d.rest.Dataset(schema).Table(table).Metadata(ctx)
	if missing(err) { // names of tables keep their letter case
		other, err := d.similar(ctx, schema, table)
		if other == "" || err != nil {
			return nil, err
		}
		table = other
		meta, err = d.rest.Dataset(schema).Table(table).Metadata(ctx)
		if err != nil {
			return nil, explain(err)
		}
	} else if err != nil {
		return nil, explain(err)
	}
	out := &connect.Stored{Schema: schema, Name: table}
	for _, f := range meta.Schema {
		one := connect.StoredColumn{Native: shown(f)}
		one.Name = f.Name
		switch f.Type {
		case bq.BooleanFieldType:
			one.Type = connect.Boolean
		case bq.IntegerFieldType:
			one.Type = connect.Long
		case bq.FloatFieldType:
			one.Type = connect.Double
		case bq.NumericFieldType, bq.BigNumericFieldType:
			one.Type = connect.Decimal
			if f.Precision > 0 {
				p, s := int(f.Precision), int(f.Scale)
				one.Precision, one.Scale = &p, &s
			}
		case bq.DateFieldType:
			one.Type = connect.Date
		case bq.TimeFieldType:
			one.Type = connect.Time
		case bq.DateTimeFieldType:
			one.Type = connect.Timestamp
		case bq.TimestampFieldType:
			one.Type = connect.Timestamptz
		case bq.BytesFieldType:
			one.Type = connect.Binary
		case bq.StringFieldType:
			one.Type = connect.String
		case bq.JSONFieldType, bq.RecordFieldType:
			one.Type = connect.Struct
		}
		if f.Repeated {
			one.Type, one.Native = connect.Struct, "ARRAY<"+one.Native+">"
		}
		out.Columns = append(out.Columns, one)
	}
	return out, nil
}

func (d *destination) similar(ctx context.Context, schema, table string) (string, error) {
	it := d.rest.Dataset(schema).Tables(ctx)
	for {
		t, err := it.Next()
		switch {
		case errors.Is(err, iterator.Done), missing(err):
			return "", nil
		case err != nil:
			return "", explain(err)
		case strings.EqualFold(t.TableID, table):
			return t.TableID, nil
		}
	}
}

func readText(c connect.StoredColumn) string {
	q := quote(c.Name)
	switch c.Type {
	case connect.Double: // its text would be rounded, so the driver gives the number
		return q
	case connect.Binary:
		return "TO_BASE64(" + q + ")"
	case connect.Struct:
		return "IF(" + q + " IS NULL, NULL, TO_JSON_STRING(" + q + "))"
	case connect.Timestamptz:
		return "STRING(" + q + ", 'UTC')"
	}
	return "CAST(" + q + " AS STRING)"
}

// ReadRows runs one query. BigQuery charges for the bytes of the columns, also when few rows are asked for.
func (d *destination) ReadRows(ctx context.Context, r connect.Reading, each func([][]byte) error) error {
	list := make([]string, len(r.Columns))
	for i, c := range r.Columns {
		list[i] = readText(c) + " AS c" + strconv.Itoa(i)
	}
	query := "SELECT " + strings.Join(list, ", ") + " FROM " + d.table(&connect.Target{Schema: r.Table.Schema, Name: r.Table.Name})
	var where []string
	if r.First != nil {
		hashes, err := connect.HashList(r.Hashes)
		if err != nil {
			return err
		}
		where = append(where, "TO_HEX(SHA256(CAST("+quote(r.First.Name)+" AS STRING))) IN ("+hashes+")")
	}
	if r.Since != nil {
		where = append(where, "CAST("+quote(r.Since.Column.Name)+" AS TIMESTAMP) >= TIMESTAMP '"+r.Since.At.UTC().Format(time.DateTime)+"+00'")
	}
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	it, err := d.rest.Query(query).Read(ctx)
	if err != nil {
		return explain(err)
	}
	out := make([][]byte, len(list))
	for {
		var row []bq.Value
		err := it.Next(&row)
		if errors.Is(err, iterator.Done) {
			return nil
		}
		if err != nil {
			return explain(err)
		}
		if len(row) != len(list) {
			return errors.New("BigQuery gave another number of columns")
		}
		for i, v := range row {
			switch v := v.(type) {
			case nil:
				out[i] = nil
			case string:
				out[i] = []byte(v)
			case float64:
				out[i] = strconv.AppendFloat(nil, v, 'g', -1, 64)
			default:
				return errors.New("a value of BigQuery came in an unknown form")
			}
		}
		if err := each(out); err != nil {
			return err
		}
	}
}
