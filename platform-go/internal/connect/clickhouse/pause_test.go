package clickhouse

import (
	"context"
	"net"
	"os"
	"testing"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/pausetest"
)

// Needs CONNECT_TEST_CLICKHOUSE, CONNECT_TEST_CLICKHOUSE_PASSWORD and CONNECT_TEST_REDIS. The database cdc_pause is dropped.
func TestPause(t *testing.T) {
	host, port, err := net.SplitHostPort(os.Getenv("CONNECT_TEST_CLICKHOUSE"))
	if err != nil {
		t.Skip("CONNECT_TEST_CLICKHOUSE is not set")
	}
	ctx := context.Background()
	set := connect.Settings{"host": host, "port": port, "username": "default", "password": os.Getenv("CONNECT_TEST_CLICKHOUSE_PASSWORD"), "tls": false}
	one, err := open(ctx, set)
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	d := one.(*destination)
	drop := func() {
		if err := d.db.Exec(ctx, "DROP DATABASE IF EXISTS cdc_pause SYNC"); err != nil {
			t.Fatal(err)
		}
	}
	if os.Getenv("PAUSETEST_PLANE") == "" { // not in the writer
		drop()
		defer drop()
	}
	pausetest.Run(t, "clickhouse", set, func(t *testing.T, target *connect.Target) map[string]map[string]string {
		out := map[string]map[string]string{}
		var there uint8
		if err := d.db.QueryRow(ctx, "EXISTS VIEW "+view(target)).Scan(&there); err != nil || there == 0 {
			return out
		}
		rows, err := d.db.Query(ctx, "SELECT toString(id), ifNull(v, 'NULL') FROM "+view(target))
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
				t.Fatalf("the key %s is there twice", id)
			}
			out[id] = map[string]string{"v": v}
		}
		return out
	})
}
