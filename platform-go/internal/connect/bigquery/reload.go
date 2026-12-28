package bigquery

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	bq "cloud.google.com/go/bigquery"
	"google.golang.org/api/iterator"

	"dcraft/platform/internal/connect"
)

// During a reload the keys of all rows that arrive are also stored in a table of their own, before
// the rows. At the end the rows without an entry there are the ones that did not come again.
//
// That table has a new name for every reload: rows for a table that was deleted and made again under
// the same name can get lost for some minutes.

const reloadName = "__cdc_reload_"

func written(t *connect.Target, mark string) *connect.Target {
	w := &connect.Target{Schema: t.Schema, Name: t.Name + reloadName + mark, Keys: t.Keys}
	for _, k := range t.Keys {
		if at := slices.IndexFunc(t.Columns, func(c connect.Column) bool { return c.Name == k }); at >= 0 {
			w.Columns = append(w.Columns, t.Columns[at])
		}
	}
	return w
}

func (d *destination) StartReload(ctx context.Context, t *connect.Target, id string) (string, error) {
	set := d.rest.Dataset(t.Schema)
	meta, err := set.Table(t.Name).Metadata(ctx)
	if missing(err) {
		return "", nil
	}
	if err != nil {
		return "", explain(err)
	}
	if err := d.forgetReloads(ctx, t); err != nil { // of reloads that never ended
		return "", err
	}
	w := written(t, id)
	made := &bq.TableMetadata{Description: ours, Clustering: &bq.Clustering{Fields: keys(t)[:min(4, len(t.Keys))]},
		TableConstraints: &bq.TableConstraints{PrimaryKey: &bq.PrimaryKey{Columns: keys(t)}}}
	for _, k := range keys(t) {
		at := slices.IndexFunc(meta.Schema, func(f *bq.FieldSchema) bool { return strings.EqualFold(f.Name, k) })
		if at < 0 {
			return "", connect.Fatal(fmt.Errorf("the key column %s is not in the BigQuery table %s.%s", k, t.Schema, t.Name))
		}
		made.Schema = append(made.Schema, meta.Schema[at])
	}
	if w.Columns, err = known(t, meta); err != nil {
		return "", err
	}
	if err := set.Table(w.Name).Create(ctx, made); err != nil {
		return "", explain(err)
	}
	if err := d.ready(ctx, w); err != nil {
		return "", err
	}
	d.noting[w.Name] = true
	return id, nil
}

func (d *destination) forgetReloads(ctx context.Context, t *connect.Target) error {
	for it := d.rest.Dataset(t.Schema).Tables(ctx); ; {
		table, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return nil
		}
		if err != nil {
			return explain(err)
		}
		if strings.HasPrefix(table.TableID, t.Name+reloadName) {
			if err := table.Delete(ctx); err != nil && !missing(err) {
				return explain(err)
			}
		}
	}
}

// note stores the keys of a batch. The table with them is gone when the reload has ended; the last
// batches can still come once more.
func (d *destination) note(ctx context.Context, t *connect.Target, rows []connect.Row) error {
	if t.Mark == "" {
		return nil
	}
	w := written(t, t.Mark)
	there, asked := d.noting[w.Name]
	if !asked {
		_, err := d.rest.Dataset(w.Schema).Table(w.Name).Metadata(ctx)
		if err != nil && !missing(err) {
			return explain(err)
		}
		there = err == nil
		d.noting[w.Name] = there
	}
	if !there {
		return nil
	}
	var seen []connect.Row
	for _, r := range rows {
		if !r.Delete {
			seen = append(seen, connect.Row{Key: r.Key, Values: r.Key})
		}
	}
	return d.append(ctx, w, seen)
}

// known gives the key columns as the table has them, for a target that holds only their names.
func known(t *connect.Target, meta *bq.TableMetadata) ([]connect.Column, error) {
	kinds := map[bq.FieldType]string{bq.BooleanFieldType: connect.Boolean, bq.IntegerFieldType: connect.Long, bq.NumericFieldType: connect.Decimal, bq.BigNumericFieldType: connect.Decimal,
		bq.DateFieldType: connect.Date, bq.DateTimeFieldType: connect.Timestamp, bq.TimestampFieldType: connect.Timestamptz, bq.StringFieldType: connect.String}
	var out []connect.Column
	for _, k := range t.Keys {
		at := slices.IndexFunc(meta.Schema, func(f *bq.FieldSchema) bool { return strings.EqualFold(f.Name, name(k)) })
		if at < 0 || kinds[meta.Schema[at].Type] == "" {
			return nil, connect.Fatal(fmt.Errorf("the key column %s of %s.%s is not in BigQuery, or has another type", k, t.Schema, t.Name))
		}
		c := connect.Column{Name: k, Type: kinds[meta.Schema[at].Type]}
		if p, s := int(meta.Schema[at].Precision), int(meta.Schema[at].Scale); p > 0 {
			c.Precision, c.Scale = &p, &s
		}
		out = append(out, c)
	}
	return out, nil
}

func (d *destination) EndReload(ctx context.Context, t *connect.Target, mark string, remove bool) (int64, error) {
	w := written(t, mark)
	side := d.rest.Dataset(w.Schema).Table(w.Name)
	if _, err := side.Metadata(ctx); missing(err) {
		return 0, nil
	} else if err != nil {
		return 0, explain(err)
	}
	var gone int64
	if remove {
		meta, err := d.rest.Dataset(t.Schema).Table(t.Name).Metadata(ctx)
		if err != nil && !missing(err) {
			return 0, explain(err)
		}
		if err == nil {
			only := &connect.Target{Schema: t.Schema, Name: t.Name, Keys: t.Keys}
			if only.Columns, err = known(t, meta); err != nil {
				return 0, err
			}
			same := make([]string, len(t.Keys))
			for i, k := range keys(t) {
				same[i] = fmt.Sprintf("w.%[1]s = t.%[1]s", quote(k))
			}
			d.forget(d.path(t)) // the next one is only for the keys
			gone, err = d.remove(ctx, only, "NOT EXISTS (SELECT 1 FROM "+d.table(w)+" AS w WHERE "+strings.Join(same, " AND ")+")")
			d.forget(d.path(t))
			if err != nil {
				return 0, err
			}
		}
	}
	d.forget(d.path(w))
	delete(d.noting, w.Name)
	if err := side.Delete(ctx); err != nil && !missing(err) {
		return 0, explain(err)
	}
	return gone, nil
}

// eraseNoted takes people out of the keys of a reload that has not ended.
func (d *destination) eraseNoted(ctx context.Context, t *connect.Target, condition string) error {
	for it := d.rest.Dataset(t.Schema).Tables(ctx); ; {
		table, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return nil
		}
		if err != nil {
			return explain(err)
		}
		if mark, ok := strings.CutPrefix(table.TableID, t.Name+reloadName); ok {
			if _, err := d.remove(ctx, written(t, mark), condition); err != nil {
				return err
			}
		}
	}
}
