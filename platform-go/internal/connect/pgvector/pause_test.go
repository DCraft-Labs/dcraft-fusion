package pgvector

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/pausetest"
	"dcraft/platform/internal/connect/vectors"
	"dcraft/platform/internal/connect/vectors/storetest"
)

// Needs PGVECTOR_TEST (see TestStore) and CONNECT_TEST_REDIS. The schema cdc_pause is dropped.
func TestPause(t *testing.T) {
	var login connect.Settings
	if json.Unmarshal([]byte(os.Getenv("PGVECTOR_TEST")), &login) != nil {
		t.Skip("PGVECTOR_TEST is not set")
	}
	ctx, e := context.Background(), storetest.NewEmbeds(t)
	set := storetest.Settings(e, login)
	set["text_columns"], set["rights"] = "v", "everyone"
	var raw *store
	if _, err := vectors.New(ctx, set, func(ctx context.Context, login connect.Settings, c vectors.Config) (vectors.Store, error) {
		d, err := connectStore(ctx, login, c)
		raw = d
		return d, err
	}); err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	drop := func() {
		if _, err := raw.pool.Exec(ctx, "DROP SCHEMA IF EXISTS cdc_pause CASCADE"); err != nil {
			t.Fatal(err)
		}
	}
	if os.Getenv("PAUSETEST_PLANE") == "" {
		drop()
		defer drop()
	}
	pausetest.Run(t, "pgvector", set, func(t *testing.T, target *connect.Target) map[string]map[string]string {
		out, there := map[string]map[string]string{}, false
		// The writer makes the table first and adds the columns right after it.
		if err := raw.pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_attribute
			WHERE attrelid = to_regclass($1) AND attname = 'id')`, full(target.Schema, target.Name)).Scan(&there); err != nil || !there {
			return out
		}
		rows, err := raw.pool.Query(ctx, "SELECT id::text, _cdc_text FROM "+full(target.Schema, target.Name))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, v string
			if err := rows.Scan(&id, &v); err != nil {
				t.Fatal(err)
			}
			if out[id] != nil {
				t.Fatalf("the document %s is there twice", id)
			}
			out[id] = map[string]string{"v": v}
		}
		return out
	})
}
