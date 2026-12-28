package delta

import (
	"context"
	"fmt"

	"github.com/apache/arrow-go/v18/arrow"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse"
)

var _ connect.Lister = (*destination)(nil)

// Values also gives what hidden rows hold, because their bytes are still in the files of the
// newest version. The text is the one that Erase compares.
func (d *destination) Values(ctx context.Context, t *connect.Target, column string, each func(string) error) error {
	col, err := warehouse.Column(t, column)
	if err != nil {
		return err
	}
	x, err := d.existing(ctx, t)
	if err != nil {
		return err
	}
	if err := x.refresh(ctx); err != nil {
		return err
	}
	at := place(x.schema, col.Name)
	if at < 0 {
		return connect.Fatal(fmt.Errorf("the Delta table %s.%s has no column %s", t.Schema, t.Name, col.Name))
	}
	only := arrow.NewSchema([]arrow.Field{x.schema.Field(at)}, nil)
	for _, p := range x.snap.paths() {
		err := scan(ctx, x.b, x.snap.files[p], only, func(rec arrow.RecordBatch) error {
			last, c := "", rec.Column(0) // neighbours are often the same
			for i := range int(rec.NumRows()) {
				if c.IsNull(i) {
					continue
				}
				v := plain(c, i)
				if v == last && i > 0 {
					continue
				}
				last = v
				if err := each(v); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}
