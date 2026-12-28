package clickhouse

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	ch "github.com/ClickHouse/clickhouse-go/v2"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse"
)

// Apply adds the new states. One insert of at most a few ten thousand rows is one block, which
// ClickHouse stores whole or not at all; also half of it would be harmless.
func (d *destination) Apply(ctx context.Context, t *connect.Target, rows []connect.Row) error {
	if len(rows) == 0 {
		return nil
	}
	rows, err := limits.Fit(t, rows)
	if err != nil {
		return err
	}
	if err := d.seed(ctx, t); err != nil {
		return err
	}
	if err := d.after(t.Mark); err != nil {
		return err
	}
	// Without column names in the statement, which the driver reads wrongly when they hold quotes.
	batch, err := d.db.PrepareBatch(ctx, "INSERT INTO "+store(t))
	if err != nil {
		return refused(err)
	}
	defer func() { _ = batch.Abort() }()
	place, width := map[string]int{}, len(batch.Columns())
	for i, c := range batch.Columns() {
		place[c.Name()] = i
	}
	kinds, to := make([]string, len(t.Columns)), make([]int, len(t.Columns))
	for i, c := range t.Columns {
		at, ok := place[c.Name]
		if !ok {
			return fmt.Errorf("the column %s is gone from ClickHouse; it is added again", c.Name)
		}
		kinds[i], to[i] = c.Type, at
	}
	now := uint64(d.versions.Next())
	for _, r := range rows {
		line := make([]any, width)
		for i, v := range r.Values {
			line[to[i]] = value(kinds[i], v)
		}
		for i, k := range t.Keys {
			at := slices.IndexFunc(t.Columns, func(c connect.Column) bool { return c.Name == k })
			line[to[at]] = value(kinds[at], r.Key[i])
		}
		line[place[version]], line[place[deleted]] = now, uint8(0)
		if r.Delete {
			line[place[deleted]] = uint8(1)
		}
		if err := batch.Append(line...); err != nil {
			return refused(err)
		}
	}
	return refused(batch.Send())
}

// value gives the Go type the driver wants for a column.
func value(kind string, v any) any {
	switch x := v.(type) {
	case int64:
		if kind == connect.Int {
			return int32(x)
		}
	case float64:
		if kind == connect.Float {
			return float32(x)
		}
	case json.RawMessage:
		return string(x)
	case []byte:
		return string(x)
	}
	return v
}

// Rows asks for larger batches: each one is a part of the table that ClickHouse writes to the disk and merges later.
func (d *destination) Rows(usual int) int { return 5 * usual }

func (d *destination) Truncate(ctx context.Context, t *connect.Target) error {
	return explain(d.db.Exec(ch.Context(ctx, ch.WithSettings(ch.Settings{"alter_sync": 2})), "TRUNCATE TABLE "+store(t)))
}

// Erase removes every stored state in which the column holds one of the people, also states that
// were replaced since. It waits until ClickHouse has rewritten the data. The key of a removed row
// stays as a delete mark, as after every delete, unless the person's ID is the key itself.
func (d *destination) Erase(ctx context.Context, t *connect.Target, column string, values []string) (int64, error) {
	hashes := warehouse.Hashes(values)
	if len(hashes) == 0 {
		return 0, nil
	}
	have, err := d.look(ctx, t.Schema, t.Name+"__versions")
	if err != nil {
		return 0, err
	}
	if have == nil || have.comment != ours {
		return 0, connect.Fatal(fmt.Errorf("the table %s.%s__versions of this service does not exist", t.Schema, t.Name))
	}
	col, err := warehouse.Column(t, column)
	if err != nil {
		return 0, err
	}
	if _, ok := have.columns[col.Name]; !ok {
		return 0, connect.Fatal(fmt.Errorf("the table %s.%s has no column %s", t.Schema, t.Name, col.Name))
	}
	if err := d.seed(ctx, t); err != nil {
		return 0, err
	}
	var keys []string
	inKey := false
	for _, k := range t.Keys {
		keys, inKey = append(keys, quote(k)), inKey || k == col.Name
	}
	key := strings.Join(keys, ", ")
	text := "lowerUTF8(replaceRegexpAll(ifNull(toString(" + quote(col.Name) + "), ''), '^\\\\s+|\\\\s+$', ''))"
	if col.Type == connect.Binary { // these bytes are no text: lowerUTF8 would change them
		text = "ifNull(" + quote(col.Name) + ", '')"
		hashes = hashes[:0]
		for _, v := range values {
			hashes = append(hashes, fmt.Sprintf("%x", sha256.Sum256([]byte(v))))
		}
	}
	match := "lower(hex(SHA256(" + text + "))) IN ('" + strings.Join(hashes, "', '") + "')"

	var gone uint64
	if err := d.db.QueryRow(ctx, "SELECT uniqExact("+key+") FROM "+store(t)+" WHERE "+match+" AND "+quote(deleted)+" = 0").Scan(&gone); err != nil {
		return 0, explain(err)
	}
	if !inKey {
		// First hide the rows. Removing only the newest state of a key would bring back an older one.
		sql := fmt.Sprintf("INSERT INTO %s (%s, %s, %s) SELECT %s, %d, 1 FROM %s FINAL WHERE %s = 0 AND %s",
			store(t), key, quote(version), quote(deleted), key, d.versions.Next(), store(t), quote(deleted), match)
		if err := d.db.Exec(ctx, sql); err != nil {
			return 0, explain(err)
		}
	}
	wait := ch.Context(ctx, ch.WithSettings(ch.Settings{"mutations_sync": 2}))
	if err := d.db.Exec(wait, "ALTER TABLE "+store(t)+" DELETE WHERE "+match); err != nil {
		return 0, explain(err)
	}
	var left uint64
	if err := d.db.QueryRow(ctx, "SELECT count() FROM "+store(t)+" WHERE "+match).Scan(&left); err != nil {
		return 0, explain(err)
	}
	if left > 0 {
		return 0, errors.New("ClickHouse has not removed all rows of the person yet")
	}
	return int64(gone), nil
}
