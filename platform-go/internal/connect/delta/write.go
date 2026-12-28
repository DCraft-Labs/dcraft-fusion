package delta

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/RoaringBitmap/roaring/v2/roaring64"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse"
)

// table opens a table once.
func (d *destination) table(t *connect.Target) (*table, error) {
	if err := usable(t); err != nil {
		return nil, err
	}
	path := t.Schema + "/" + t.Name + "/"
	id := strings.Join(append([]string{d.name, path}, t.Keys...), "\x00") + "\x00"
	if x := d.tables[id]; x != nil {
		return x, nil
	}
	b, err := d.folder(path)
	if err != nil {
		return nil, err
	}
	x := &table{b: b, keys: keys{remembered, id}}
	d.tables[id] = x
	return x, nil
}

func (d *destination) Prepare(ctx context.Context, t *connect.Target) error {
	x, err := d.table(t)
	if err != nil {
		return err
	}
	if err := d.probe(ctx); err != nil {
		return err
	}
	if err := x.prepare(ctx, t, d.keep); err != nil {
		return err
	}
	if there, err := exists(ctx, x.b, marker); err != nil || there {
		return storage("reading the Delta table", err)
	}
	return x.mark(ctx) // from now on clean looks after the table
}

// existing is a table that must be there.
func (d *destination) existing(ctx context.Context, t *connect.Target) (*table, error) {
	x, err := d.table(t)
	if err != nil {
		return nil, err
	}
	if x.snap == nil {
		if err := x.refresh(ctx); err != nil {
			return nil, err
		}
	}
	if x.snap.version < 0 {
		return nil, fmt.Errorf("there is no Delta table %s.%s", t.Schema, t.Name)
	}
	return x, nil
}

// Apply writes a batch as one version: the new rows in a data file, and lists of the rows they
// replace. The same batch once more replaces its own rows by the same rows.
func (d *destination) Apply(ctx context.Context, t *connect.Target, rows []connect.Row) error {
	if len(rows) == 0 {
		return nil
	}
	rows, err := limits.Fit(t, rows)
	if err != nil {
		return err
	}
	x, err := d.existing(ctx, t)
	if err != nil {
		return err
	}
	// Small batches wait a little. The next ones get larger meanwhile, and the table gets fewer
	// versions and files.
	if wait := time.Until(x.last.Add(d.every)); len(rows) < 5000 && wait > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	if err := x.merge(ctx, t, rows); err != nil {
		return err
	}
	if err := x.tidy(ctx, t); err != nil { // the batch is stored; this is tried again after the next one
		slog.Warn("a Delta table could not be tidied up", "table", t.Schema+"."+t.Name, "err", err)
	}
	return nil
}

func (x *table) places(t *connect.Target) ([]int, error) {
	out := make([]int, len(t.Keys))
	for i, k := range t.Keys {
		if out[i] = place(x.schema, k); out[i] < 0 {
			return nil, gone(k)
		}
	}
	return out, nil
}

func (x *table) merge(ctx context.Context, t *connect.Target, rows []connect.Row) error {
	var add *addFile
	source := ""
	err := x.change(ctx, "MERGE", func() ([]action, error) {
		keys, err := x.batch(t, rows, true)
		if err != nil {
			return nil, err
		}
		list, err := hashes(keys)
		if err != nil {
			return nil, connect.Fatal(err)
		}
		want := make(map[hash]bool, len(list))
		for _, h := range list {
			want[h] = true
		}
		var around bounds
		every := make([]int, keys.NumCols())
		for i := range every {
			every[i] = i
		}
		around.see(keys, every)
		var hits map[string]hit
		both, now := errgroup.WithContext(ctx)
		if add == nil || source != x.source { // the file can be used again after a conflict, unless the columns changed
			both.Go(func() (err error) { add, err = x.store(now, t, rows); return err })
			source = x.source
		}
		both.Go(func() (err error) { hits, err = x.find(now, t, want, &around); return err })
		if err := both.Wait(); err != nil {
			add = nil
			return nil, err
		}
		actions, err := x.delete(ctx, hits)
		if err != nil {
			return nil, err
		}
		if add != nil {
			actions = append(actions, action{Add: add})
		}
		return actions, nil
	})
	if errors.Is(err, errTooLarge) {
		return connect.BadRow(err) // the base tries again with half of the batch
	}
	return err
}

// store writes the rows that are not deletes into a data file, or gives nil when there are none.
func (x *table) store(ctx context.Context, t *connect.Target, rows []connect.Row) (*addFile, error) {
	var live []connect.Row
	for _, r := range rows {
		if !r.Delete {
			live = append(live, r)
		}
	}
	if len(live) == 0 {
		return nil, nil
	}
	at, err := x.places(t)
	if err != nil {
		return nil, err
	}
	rec, err := x.batch(t, live, false)
	if err != nil {
		return nil, err
	}
	o, err := x.output(ctx, at, true, t.Mark)
	if err != nil {
		return nil, err
	}
	if err := o.write(rec); err != nil {
		o.drop()
		return nil, err
	}
	if err := o.close(); err != nil {
		return nil, err
	}
	x.keys.put(o.add.Path, o.hashes)
	return o.add, nil
}

// Rows asks for larger batches: each one is a version of the table and a file.
func (d *destination) Rows(usual int) int { return 5 * usual }

func (d *destination) Truncate(ctx context.Context, t *connect.Target) error {
	x, err := d.existing(ctx, t)
	if err != nil {
		return err
	}
	for more := true; more; {
		err := x.change(ctx, "TRUNCATE", func() ([]action, error) {
			var out []action
			paths := x.snap.paths()
			more = len(paths) > 20_000 // the most for one version
			for _, p := range paths[:min(len(paths), 20_000)] {
				out = append(out, removal(x.snap.files[p], true))
			}
			return out, nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Erase writes every file again that holds a row of the people, also rows that were deleted or
// replaced before and are only hidden. The old files stay until tidy deletes them: other programs
// may still read them. That is the time set for the table, and up to a day more
func (d *destination) Erase(ctx context.Context, t *connect.Target, column string, values []string) (int64, error) {
	people := map[string]bool{}
	for _, v := range values {
		if v = strings.ToLower(strings.TrimSpace(v)); v != "" {
			people[v] = true
		}
	}
	if len(people) == 0 {
		return 0, nil
	}
	col, err := warehouse.Column(t, column)
	if err != nil {
		return 0, err
	}
	x, err := d.existing(ctx, t)
	if err != nil {
		return 0, err
	}
	if err := x.refresh(ctx); err != nil {
		return 0, err
	}
	at := place(x.schema, col.Name)
	if at < 0 {
		return 0, connect.Fatal(fmt.Errorf("the Delta table %s.%s has no column %s", t.Schema, t.Name, col.Name))
	}
	only := arrow.NewSchema([]arrow.Field{x.schema.Field(at)}, nil)
	total, found := int64(0), map[string]*roaring64.Bitmap{} // per file, which never changes
	for {
		var rows int64
		more := false
		// A few files per version, so that a conflict with another writer costs little.
		err := x.change(ctx, "DELETE", func() ([]action, error) {
			rows, more = 0, false
			var out []action
			for _, p := range x.snap.paths() {
				if len(out) >= 16 {
					break
				}
				f := x.snap.files[p]
				if found[p] == nil {
					if found[p], err = x.rowsOf(ctx, f, only, people); err != nil {
						return nil, err
					}
				}
				if found[p].IsEmpty() {
					continue
				}
				hidden, err := f.DeletionVector.read(ctx, x.b)
				if err != nil {
					return nil, err
				}
				more = true
				rows += int64(found[p].GetCardinality() - found[p].AndCardinality(hidden))
				hidden.Or(found[p])
				next, err := x.rewrite(ctx, t, []*addFile{f}, map[string]*roaring64.Bitmap{p: hidden}, true)
				if err != nil {
					return nil, err
				}
				if out = append(out, removal(f, true)); next != nil {
					out = append(out, action{Add: next})
				}
			}
			return out, nil
		})
		if err != nil {
			return total, err
		}
		if total += rows; !more {
			return total, nil
		}
	}
}

// rowsOf gives the places of the people in a file, deleted rows included.
func (x *table) rowsOf(ctx context.Context, f *addFile, only *arrow.Schema, people map[string]bool) (*roaring64.Bitmap, error) {
	hits, n := roaring64.New(), uint64(0)
	err := scan(ctx, x.b, f, only, func(rec arrow.RecordBatch) error {
		c := rec.Column(0)
		for i := range int(rec.NumRows()) {
			if !c.IsNull(i) && people[strings.ToLower(strings.TrimSpace(plain(c, i)))] {
				hits.Add(n)
			}
			n++
		}
		return nil
	})
	return hits, err
}

// plain is a value as fmt.Sprint shows it in a connect.Row, the form in which people are compared.
func plain(c arrow.Array, i int) string {
	switch a := c.(type) {
	case *array.Timestamp:
		return fmt.Sprint(a.Value(i).ToTime(arrow.Microsecond))
	case *array.Date32:
		return fmt.Sprint(a.Value(i).ToTime())
	case *array.Float32:
		return fmt.Sprint(float64(a.Value(i)))
	case *array.Float64:
		return fmt.Sprint(a.Value(i))
	case *array.Binary:
		return fmt.Sprint(a.Value(i))
	}
	return c.ValueStr(i)
}
