package bigquery

import (
	"context"
	"errors"

	"google.golang.org/api/iterator"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse"
)

var _ connect.Lister = (*destination)(nil)

// Values gives the text that Erase compares. Time travel still holds rows that were deleted in
// the last days; nobody can take them out of it earlier.
func (d *destination) Values(ctx context.Context, t *connect.Target, column string, each func(string) error) error {
	col, err := warehouse.Column(t, column)
	if err != nil {
		return err
	}
	c := quote(name(col.Name))
	it, err := d.rest.Query("SELECT DISTINCT " + asText(col) + " AS v FROM " + d.table(t) + " WHERE " + c + " IS NOT NULL").Read(ctx)
	if err != nil {
		return explain(err)
	}
	for {
		var one struct{ V string }
		err := it.Next(&one)
		if errors.Is(err, iterator.Done) {
			return nil
		}
		if err != nil {
			return explain(err)
		}
		if err := each(one.V); err != nil {
			return err
		}
	}
}
