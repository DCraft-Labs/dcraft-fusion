package snowflake

import (
	"context"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse"
)

var _ connect.Lister = (*destination)(nil)

// Values gives the text that Erase compares. Time Travel still holds rows that were deleted a
// short time ago; nobody can take them out of it earlier.
func (d *destination) Values(ctx context.Context, t *connect.Target, column string, each func(string) error) error {
	col, err := warehouse.Column(t, column)
	if err != nil {
		return err
	}
	c, err := d.session(ctx)
	if err != nil {
		return err
	}
	name := quote(d.name(col.Name))
	rows, err := c.QueryContext(ctx, "SELECT DISTINCT TO_VARCHAR("+name+") FROM "+d.table(t)+" WHERE "+name+" IS NOT NULL")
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
