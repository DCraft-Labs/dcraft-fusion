package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	ch "github.com/ClickHouse/clickhouse-go/v2"

	"dcraft/platform/internal/connect"
)

// StartReload gives the version before which every stored row is from before the reload.
func (d *destination) StartReload(ctx context.Context, t *connect.Target, _ string) (string, error) {
	have, err := d.look(ctx, t.Schema, t.Name+"__versions")
	if err != nil || have == nil {
		return "", err
	}
	if have.comment != ours {
		return "", connect.Fatal(fmt.Errorf("the table %s.%s__versions was not made by this service", t.Schema, t.Name))
	}
	read, err := d.newest(ctx, t, have)
	if err != nil {
		return "", err
	}
	delete(d.seeded, store(t))
	if err := d.seed(read, t); err != nil {
		return "", err
	}
	return strconv.FormatInt(d.versions.Next(), 10), nil
}

// after makes the versions of a batch higher than the mark, also when no batch was stored since
// and the clock went back.
func (d *destination) after(mark string) error {
	if mark == "" {
		return nil
	}
	n, err := strconv.ParseInt(mark, 10, 64)
	if err != nil {
		return fmt.Errorf("%q is not the mark of a reload in ClickHouse", mark)
	}
	d.versions.After(n)
	return nil
}

// newest makes sure that queries see all rows that were stored, on every kind of server.
func (d *destination) newest(ctx context.Context, t *connect.Target, have *stored) (context.Context, error) {
	switch {
	case strings.Contains(have.engine, "Shared"): // ClickHouse Cloud
		return ch.Context(ctx, ch.WithSettings(ch.Settings{"select_sequential_consistency": 1})), nil
	case strings.Contains(have.engine, "Replicated"): // a row this server does not have yet would look as if it was not loaded again
		if err := d.db.Exec(ctx, "SYSTEM SYNC REPLICA "+store(t)); err != nil {
			return nil, explain(err)
		}
	}
	return ctx, nil
}

// EndReload marks the keys as deleted whose newest state is from before the reload.
func (d *destination) EndReload(ctx context.Context, t *connect.Target, mark string, remove bool) (int64, error) {
	if !remove {
		return 0, nil
	}
	if err := d.after(mark); err != nil {
		return 0, err
	}
	have, err := d.look(ctx, t.Schema, t.Name+"__versions")
	if err != nil || have == nil {
		return 0, err
	}
	if ctx, err = d.newest(ctx, t, have); err != nil {
		return 0, err
	}
	if err := d.seed(ctx, t); err != nil {
		return 0, err
	}
	var keys []string
	for _, k := range t.Keys {
		if !slices.Contains(have.names, k) {
			return 0, connect.Fatal(fmt.Errorf("the key column %s is not in the table %s.%s", k, t.Schema, t.Name))
		}
		keys = append(keys, quote(k))
	}
	key := strings.Join(keys, ", ")
	// The versions are compared after FINAL has chosen the newest state of each key.
	old := fmt.Sprintf("FROM (SELECT %s, %s AS v, %s AS gone FROM %s FINAL) WHERE gone = 0 AND v <= %s", key, quote(version), quote(deleted), store(t), mark)
	var count uint64
	if err := d.db.QueryRow(ctx, "SELECT count() "+old).Scan(&count); err != nil {
		return 0, explain(err)
	}
	if count == 0 {
		return 0, nil
	}
	if err := d.db.Exec(ctx, fmt.Sprintf("INSERT INTO %s (%s, %s, %s) SELECT %s, %d, 1 %s", store(t), key, quote(version), quote(deleted), key, d.versions.Next(), old)); err != nil {
		return 0, explain(err)
	}
	var left uint64
	if err := d.db.QueryRow(ctx, "SELECT count() "+old).Scan(&left); err != nil {
		return 0, explain(err)
	}
	if left > 0 {
		return 0, errors.New("ClickHouse still shows rows from before the reload; they are removed again")
	}
	return int64(count), nil
}
