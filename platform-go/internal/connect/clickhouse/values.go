package clickhouse

import (
	"context"
	"fmt"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse"
)

var _ connect.Lister = (*destination)(nil)

// Values also gives what older versions of a row hold: a query of the table with the versions can
// still read them. The text is the one that Erase compares.
func (d *destination) Values(ctx context.Context, t *connect.Target, column string, each func(string) error) error {
	have, err := d.look(ctx, t.Schema, t.Name+"__versions")
	if err != nil {
		return err
	}
	col, err := warehouse.Column(t, column)
	if err != nil {
		return err
	}
	if have == nil || have.comment != ours {
		return connect.Fatal(fmt.Errorf("the table %s.%s__versions of this service does not exist", t.Schema, t.Name))
	}
	if _, ok := have.columns[col.Name]; !ok {
		return connect.Fatal(fmt.Errorf("the table %s.%s has no column %s", t.Schema, t.Name, col.Name))
	}
	if ctx, err = d.newest(ctx, t, have); err != nil {
		return err
	}
	rows, err := d.db.Query(ctx, "SELECT DISTINCT ifNull(toString("+quote(col.Name)+"), '') FROM "+store(t)+" WHERE isNotNull("+quote(col.Name)+")")
	if err != nil {
		return explain(err)
	}
	defer rows.Close()
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return explain(err)
		}
		if err := each(v); err != nil {
			return err
		}
	}
	return explain(rows.Err())
}
