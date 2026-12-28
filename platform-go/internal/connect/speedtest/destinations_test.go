package speedtest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"dcraft/platform/internal/connect"
	_ "dcraft/platform/internal/connect/clickhouse"
	_ "dcraft/platform/internal/connect/delta"
	"dcraft/platform/internal/cp"
)

// TestSpeedInto tells how fast rows that wait in Redis get into a destination. SPEED_INTO is a JSON file with
// {"clickhouse": {settings}, "delta": {settings}}. Each run makes a new table in the schema speed. The rows are
// written once as new ones, and once more as changes of the rows that are there.
func TestSpeedInto(t *testing.T) {
	n, path := wanted(t), os.Getenv("SPEED_INTO")
	if path == "" {
		t.Skip("SPEED_INTO is not set")
	}
	raw, err := os.ReadFile(path)
	ok(t, err)
	var all map[string]map[string]any
	ok(t, json.Unmarshal(raw, &all))
	for kind, settings := range all {
		t.Run(kind, func(t *testing.T) { into(t, kind, settings, n) })
	}
}

func into(t *testing.T, kind string, settings map[string]any, n int) {
	opt, err := redis.ParseURL(os.Getenv("CONNECT_TEST_REDIS"))
	ok(t, err)
	rdb, ctx := redis.NewClient(opt), context.Background()
	defer rdb.Close()
	rdb.FlushDB(ctx)
	name := fmt.Sprint("t", time.Now().UnixMilli())
	send := func(op string, epoch int) {
		for at := 1; at <= n; at += 1000 {
			var b strings.Builder
			for i := at; i < min(at+1000, n+1); i++ {
				if i > at {
					b.WriteByte(',')
				}
				row := rowOf(i)
				if op == "UPDATE" {
					row = strings.Replace(row, `"note":"`, `"note":"changed `, 1)
				}
				fmt.Fprintf(&b, `{"op":%q,"pk":{"id":%d},"pos":[%d,0,0],"ts":1798477137000,"after":%s}`, op, i, i, row)
			}
			task := fmt.Sprintf(`{"format":2,"type":"cdc_transform","connection_id":"c","schema_id":7,"source_schema":"s","source_table":"t","dest_schema":"speed","dest_table":%q,"primary_keys":["id"],"transform_steps":[],"epoch":%d,"events":[%s]}`, name, epoch, b.String())
			ok(t, rdb.XAdd(ctx, &redis.XAddArgs{Stream: stream, Values: []any{"task", task}}).Err())
		}
	}
	send("INSERT", 1)
	ok(t, rdb.SAdd(ctx, "fusion:connect:active_connections", "c").Err())
	plane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var out any = map[string]any{}
		switch path := r.URL.Path; {
		case strings.HasSuffix(path, "/connect/destinations/c"):
			out = map[string]any{"connector_type": kind, "settings": settings}
		case strings.HasSuffix(path, "/privacy/suppressed"):
			out = map[string]any{"valid_for_seconds": 150, "tables": map[string]any{}}
		case strings.Contains(path, "/table-schemas/"):
			out = map[string]any{"schema_id": 7, "columns": []map[string]any{{"name": "id", "type": "long"}, {"name": "name", "type": "string", "nullable": true},
				{"name": "price", "type": "decimal", "precision": 12, "scale": 2, "nullable": true}, {"name": "note", "type": "string", "nullable": true}}}
		case strings.HasSuffix(path, "/lake/alerts"):
			t.Error("an alert was sent")
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer plane.Close()
	write := func(what string) {
		live, stop := context.WithCancel(ctx)
		done, begun := make(chan struct{}), time.Now()
		go func() {
			defer close(done)
			(&connect.Writer{CP: cp.New(plane.URL, "x"), Redis: rdb, Every: 100 * time.Millisecond, Batch: 10_000, Wait: time.Second}).Run(live)
		}()
		defer func() { stop(); <-done }()
		for {
			g, err := rdb.XInfoGroups(ctx, stream).Result()
			if err == nil && len(g) == 1 && g[0].Pending == 0 && g[0].EntriesRead > 0 && g[0].Lag == 0 {
				break
			}
			if t.Failed() || time.Since(begun) > 3*time.Minute {
				t.Fatal("it was not finished", g)
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Logf("%-10s %d %s rows into speed.%s in %.1f s: %.0f rows/s", kind, n, what, name, time.Since(begun).Seconds(), float64(n)/time.Since(begun).Seconds())
	}
	write("new")
	send("UPDATE", 2)
	write("changed")
}
