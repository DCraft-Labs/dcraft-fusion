package snowflake

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"dcraft/platform/internal/connect"
)

// During a reload the keys of all rows that arrive are also stored in a table of their own, in the
// same transaction. At the end the rows without an entry there are the ones that did not come again.

const reloadSuffix = "__CDC_RELOAD"

func written(t *connect.Target) *connect.Target {
	return &connect.Target{Schema: t.Schema, Name: t.Name + reloadSuffix, Keys: t.Keys}
}

func (d *destination) keyNames(t *connect.Target, before string) string {
	out := make([]string, len(t.Keys))
	for i, k := range t.Keys {
		out[i] = before + quote(d.name(k))
	}
	return strings.Join(out, ", ")
}

func (d *destination) StartReload(ctx context.Context, t *connect.Target, id string) (string, error) {
	have, err := d.columns(ctx, t)
	if err != nil || len(have) == 0 {
		return "", err
	}
	if err := d.exec(ctx, "CREATE OR REPLACE TRANSIENT TABLE "+d.table(written(t))+" DATA_RETENTION_TIME_IN_DAYS = 0 AS SELECT "+
		d.keyNames(t, "")+" FROM "+d.table(t)+" WHERE FALSE"); err != nil {
		return "", err
	}
	d.noting[d.table(t)] = true
	return id, nil
}

// notes says whether the table with the keys is there. It is gone when the reload has ended, and
// the last batches can still come once more.
func (d *destination) notes(ctx context.Context, t *connect.Target) (bool, error) {
	if t.Mark == "" {
		return false, nil
	}
	there, known := d.noting[d.table(t)]
	if !known {
		have, err := d.columns(ctx, written(t))
		if err != nil {
			return false, err
		}
		there = len(have) > 0
		d.noting[d.table(t)] = there
	}
	return there, nil
}

func (d *destination) note(t *connect.Target, file string) string {
	keys := make([]string, len(t.Keys))
	for i, k := range t.Keys {
		keys[i] = fmt.Sprintf(typeOf(columnOf(t, k)).read, fmt.Sprintf("$1:k%d::VARCHAR", i))
	}
	return "INSERT INTO " + d.table(written(t)) + " (" + d.keyNames(t, "") + ") SELECT " + strings.Join(keys, ", ") + " FROM " + d.at(file) + " WHERE $1:d::VARCHAR IS NULL"
}

func (d *destination) EndReload(ctx context.Context, t *connect.Target, _ string, remove bool) (int64, error) {
	have, err := d.columns(ctx, written(t))
	if err != nil || len(have) == 0 {
		return 0, err
	}
	var gone int64
	if remove {
		same := make([]string, len(t.Keys))
		for i, k := range t.Keys {
			same[i] = fmt.Sprintf("w.%[1]s = t.%[1]s", quote(d.name(k)))
		}
		err := d.transaction(ctx, func(tx *sql.Tx) error {
			res, err := tx.ExecContext(ctx, "DELETE FROM "+d.table(t)+" t WHERE NOT EXISTS (SELECT 1 FROM "+d.table(written(t))+" w WHERE "+strings.Join(same, " AND ")+")")
			if err != nil {
				return explain(err)
			}
			gone, err = res.RowsAffected()
			return explain(err)
		})
		if err != nil {
			return 0, err
		}
	}
	delete(d.noting, d.table(t))
	return gone, d.exec(ctx, "DROP TABLE IF EXISTS "+d.table(written(t)))
}
