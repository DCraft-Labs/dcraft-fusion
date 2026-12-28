package pgvector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/vectors"
)

func init() { vectors.RegisterSampler("pgvector", sample) }

const sortable = 200_000 // rows that may be sorted by chance; more are sampled by pages

func sample(ctx context.Context, login connect.Settings, o vectors.Outside, most int) (*vectors.Sample, error) {
	if o.ID == "" {
		return nil, connect.Fatal(errors.New("the column with the ID of an entry is missing"))
	}
	s, err := connectStore(ctx, login, vectors.Config{Reading: true})
	if err != nil {
		return nil, err
	}
	defer s.Close()
	name := full(o.Schema, o.Collection)
	var parts []string
	columns := slices.Compact(slices.Sorted(slices.Values(o.Names())))
	for _, c := range columns {
		parts = append(parts, "'"+strings.ReplaceAll(c, "'", "''")+"', t."+q(c))
	}
	out := &vectors.Sample{Random: true}
	err = pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		// The other database has other work to do.
		if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '2min'"); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, "SELECT reltuples::bigint FROM pg_class WHERE oid = $1::text::regclass", name).Scan(&out.Total); err != nil {
			return err
		}
		if out.Total < sortable { // also when nobody has counted yet
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM "+name).Scan(&out.Total); err != nil {
				return err
			}
		}
		pick := " ORDER BY random()"
		if out.Total >= sortable {
			pick = fmt.Sprintf(" TABLESAMPLE SYSTEM (%f)", min(100, 300*float64(most)/float64(out.Total)))
		}
		rows, err := tx.Query(ctx, fmt.Sprintf("SELECT jsonb_build_object(%s) FROM %s t%s LIMIT %d", strings.Join(parts, ", "), name, pick, most))
		if err != nil {
			return err
		}
		out.Entries, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (e vectors.Entry, err error) {
			var raw []byte
			if err = r.Scan(&raw); err == nil {
				err = json.Unmarshal(raw, &e.Fields)
			}
			e.ID = strings.Join(vectors.Texts(e.Get(o.ID)), ",")
			return e, err
		})
		return err
	})
	if err != nil {
		return nil, explain(err)
	}
	return out, nil
}
