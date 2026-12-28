package staged

import (
	"context"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse"
)

func (d *Destination) Named(column string) string { return d.how.Fold(column) }

// Stored also describes tables that another tool made.
func (d *Destination) Stored(ctx context.Context, schema, name string) (*connect.Stored, error) {
	var out *connect.Stored
	err := d.query(ctx, d.how.Find(schema, name), func(v [][]byte) error {
		if out == nil {
			out = &connect.Stored{Schema: string(v[0]), Name: string(v[1])}
		}
		return nil
	})
	if err != nil || out == nil {
		return nil, err
	}
	have, err := d.columns(ctx, out.Schema, out.Name)
	if err != nil {
		return nil, err
	}
	for _, s := range have {
		one := connect.StoredColumn{Column: connect.Column{Name: s.Name}, Native: s.String()}
		one.Type, one.Precision, one.Scale = d.how.Native(s)
		out.Columns = append(out.Columns, one)
	}
	return out, nil
}

func (d *Destination) ReadRows(ctx context.Context, r connect.Reading, each func([][]byte) error) error {
	list := make([]string, len(r.Columns))
	for i, one := range r.Columns {
		list[i] = d.how.Text(one)
	}
	query := "SELECT " + strings.Join(list, ", ") + " FROM " + Quote(r.Table.Schema) + "." + Quote(r.Table.Name)
	var where []string
	if r.First != nil {
		hashes, err := connect.HashList(r.Hashes)
		if err != nil {
			return err
		}
		where = append(where, d.how.Hash(d.how.Text(*r.First))+" IN ("+hashes+")")
	}
	if r.Since != nil {
		at, kind := r.Since.At.UTC().Format(time.DateTime), "TIMESTAMP"
		if r.Since.Column.Type == connect.Timestamptz {
			at, kind = at+"+00", "TIMESTAMPTZ"
		}
		where = append(where, Quote(r.Since.Column.Name)+" >= CAST('"+at+"' AS "+kind+")")
	}
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	return d.query(ctx, query, each)
}

// Values gives the text that Erase compares.
func (d *Destination) Values(ctx context.Context, t *connect.Target, column string, each func(string) error) error {
	col, err := warehouse.Column(t, column)
	if err != nil {
		return err
	}
	name := d.how.Fold(col.Name)
	text := d.how.Text(connect.StoredColumn{Column: connect.Column{Name: name, Type: col.Type}})
	return d.query(ctx, "SELECT DISTINCT "+text+" FROM "+d.table(t)+" WHERE "+Quote(name)+" IS NOT NULL", func(v [][]byte) error { return each(string(v[0])) })
}
