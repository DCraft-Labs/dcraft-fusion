package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/table"
	"github.com/redis/go-redis/v9"
)

// TestLiveOneStepAndHistory writes two tables that every transaction changes alike, in one step and with their history, to
// the servers of TestLive. Whoever looks at both tables at any moment must see the same rows.
func TestLiveOneStepAndHistory(t *testing.T) {
	at := os.Getenv("LAKE_TEST_REDIS")
	if at == "" {
		t.Skip("LAKE_TEST_REDIS is not set")
	}
	conn := fmt.Sprintf("bank%d", time.Now().UnixNano())
	var answer map[string]any
	if err := json.Unmarshal([]byte(os.Getenv("LAKE_TEST_SETTINGS")), &answer); err != nil {
		t.Fatal("LAKE_TEST_SETTINGS cannot be read")
	}
	answer["one_step"] = true
	answer["history"] = map[string]History{conn + ".a": {"beside", 1}, conn + ".b": {"instead", 1}, conn + ".c": {"beside", 1}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/destination") {
			_ = json.NewEncoder(w).Encode(answer)
			return
		}
		_, _ = w.Write([]byte(`{"valid_for_seconds":300,"tables":{}}`))
	}))
	defer srv.Close()
	t.Setenv("CONTROL_PLANE_URL", srv.URL)
	t.Setenv("WORKER_SHARED_SECRET", "x")
	opt, err := redis.ParseURL(at)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	rdb, cp, cfg := redis.NewClient(opt), newControlPlane(), loadConfig()
	cfg.StreamPrefix, cfg.MaxWait, cfg.Buckets = "test:stream:", 50*time.Millisecond, 2
	go runConnection(ctx, rdb, cfg, cp, "sink-1", conn)

	settings, err := loadSettings(ctx, cfg, cp, conn)
	if err != nil {
		t.Fatal(err)
	}
	cat, err := OpenCatalog(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	rows := func(name string) (map[string]string, int64) {
		tbl, err := cat.LoadTable(ctx, table.Identifier{conn, name})
		if errors.Is(err, catalog.ErrNoSuchTable) || errors.Is(err, catalog.ErrNoSuchNamespace) {
			return nil, 0
		}
		if err != nil {
			t.Fatal(err)
		}
		if tbl.CurrentSnapshot() == nil {
			return nil, 0
		}
		return rowsOf(t, tbl), tbl.CurrentSnapshot().SnapshotID
	}

	// Each transaction changes the same rows of a and c, in two messages, and ends in the message after the next one.
	const many = 60
	model := map[string]string{}
	sent := make(chan error, 1)
	go func() {
		sent <- func() error {
			for n := 1; n <= many; n++ {
				for i, name := range []string{"a", "c", "b"} {
					var events []map[string]any
					for k := range 40 {
						key := (n*7 + k) % 300
						e := map[string]any{"op": "UPDATE", "pk": map[string]any{"id": key}, "pos": []int{n, i*100 + k + 1, 0}, "ts": time.Now().UnixMilli()}
						if (n+k)%9 == 0 {
							e["op"] = "DELETE"
							delete(model, fmt.Sprint(key))
						} else {
							e["after"] = map[string]any{"id": key, "val": fmt.Sprint("v", n)}
							model[fmt.Sprint(key)] = fmt.Sprint("v", n)
						}
						events = append(events, e)
					}
					safe := []int{n - 1, 1 << 30, 0}
					if n == many && name == "b" {
						safe[0] = n
					}
					raw, err := json.Marshal(map[string]any{"format": 2, "type": "cdc_transform", "dest_schema": conn, "dest_table": name,
						"primary_keys": []string{"id"}, "epoch": 1, "safe_pos": safe, "events": events})
					if err != nil {
						return err
					}
					if err := rdb.XAdd(ctx, &redis.XAddArgs{Stream: cfg.StreamPrefix + conn, Values: []any{"task", raw}}).Err(); err != nil {
						return err
					}
				}
				time.Sleep(100 * time.Millisecond)
			}
			return nil
		}()
	}()
	looks, done := 0, false
	for deadline := time.Now().Add(50 * time.Second); ; {
		n, err := rdb.XLen(ctx, cfg.StreamPrefix+conn).Result()
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("the sink did not finish: %d messages left (%v)", n, err)
		}
		a, first := rows("a")
		c, _ := rows("c")
		if _, again := rows("a"); first == again { // nothing was committed between the two looks
			if looks++; fmt.Sprint(a) != fmt.Sprint(c) {
				t.Fatalf("a has %d rows and c %d, or they differ", len(a), len(c))
			}
		}
		if done && n == 0 {
			break
		}
		select {
		case err := <-sent:
			if done = true; err != nil {
				t.Fatal(err)
			}
		default:
		}
	}
	a, _ := rows("a")
	if fmt.Sprint(a) != fmt.Sprint(model) {
		t.Fatalf("%d rows, want %d", len(a), len(model))
	}
	if b, _ := rows("b"); len(b) != 0 {
		t.Fatalf("b keeps %d rows although only its history is wanted", len(b))
	}
	t.Logf("%d looks at both tables, %d rows", looks, len(a))
	fmt.Printf("bank %s\n", conn)
}
