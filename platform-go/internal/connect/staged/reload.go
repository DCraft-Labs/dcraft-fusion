package staged

import (
	"context"
	"fmt"
	"strings"

	"dcraft/platform/internal/connect"
)

// During a reload the keys of all rows that arrive are also stored in a table of their own, in the same
// transaction. At the end the rows without an entry there are the ones that did not come again.

const reloadSuffix = "__cdc_reload"

func written(t *connect.Target) *connect.Target {
	return &connect.Target{Schema: t.Schema, Name: t.Name + reloadSuffix, Keys: t.Keys}
}

func (d *Destination) keyNames(t *connect.Target) string {
	out := make([]string, len(t.Keys))
	for i, k := range t.Keys {
		out[i] = Name(d.how, k)
	}
	return strings.Join(out, ", ")
}

func (d *Destination) StartReload(ctx context.Context, t *connect.Target, id string) (string, error) {
	have, err := d.have(ctx, t)
	if err != nil || len(have) == 0 {
		return "", err
	}
	to := d.table(written(t))
	if err := d.run(ctx, "DROP TABLE IF EXISTS "+to, "CREATE TABLE "+to+" AS SELECT "+d.keyNames(t)+" FROM "+d.table(t)+" WHERE 1 = 0"); err != nil {
		return "", err
	}
	d.noting[d.table(t)] = true
	return id, nil
}

// notes says whether the table with the keys is there. It is gone when the reload has ended, and the last batches
// can still come once more.
func (d *Destination) notes(ctx context.Context, t *connect.Target) (bool, error) {
	if t.Mark == "" {
		return false, nil
	}
	there, known := d.noting[d.table(t)]
	if !known {
		have, err := d.have(ctx, written(t))
		if err != nil {
			return false, err
		}
		there = len(have) > 0
		d.noting[d.table(t)] = there
	}
	return there, nil
}

func (d *Destination) note(t *connect.Target, from string) string {
	keys := make([]string, len(t.Keys))
	for i, k := range t.Keys {
		keys[i] = fmt.Sprintf(d.how.Type(columnOf(t, k)).Read, fmt.Sprintf("k%d", i))
	}
	return "INSERT INTO " + d.table(written(t)) + " (" + d.keyNames(t) + ") SELECT " + strings.Join(keys, ", ") + " FROM " + from + " WHERE d IS NULL"
}

func (d *Destination) EndReload(ctx context.Context, t *connect.Target, _ string, remove bool) (gone int64, err error) {
	have, err := d.have(ctx, written(t))
	if err != nil || len(have) == 0 {
		return 0, err
	}
	if remove {
		same := make([]string, len(t.Keys))
		for i, k := range t.Keys {
			same[i] = "w." + Name(d.how, k) + " = " + Quote(d.how.Fold(t.Name)) + "." + Name(d.how, k)
		}
		if err := d.run(ctx, d.how.LockTable(t)...); err != nil {
			return 0, err
		}
		err := d.transaction(ctx, t, func() (err error) {
			gone, err = d.remove(ctx, d.table(t)+" WHERE NOT EXISTS (SELECT 1 FROM "+d.table(written(t))+" w WHERE "+strings.Join(same, " AND ")+")")
			return err
		})
		if err != nil {
			return 0, err
		}
	}
	delete(d.noting, d.table(t))
	return gone, d.run(ctx, "DROP TABLE IF EXISTS "+d.table(written(t)))
}
