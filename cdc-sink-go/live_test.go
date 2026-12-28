package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog/hadoop"
	"github.com/redis/go-redis/v9"
)

// TestLive runs the whole pipeline against real servers: Redis, a catalog and S3. Without LAKE_TEST_REDIS it is skipped.
//
//	LAKE_TEST_REDIS     redis://localhost:6379/0
//	LAKE_TEST_SETTINGS  what the control plane answers for the destination, as JSON (settings.go)
func TestLive(t *testing.T) {
	at := os.Getenv("LAKE_TEST_REDIS")
	if at == "" {
		t.Skip("LAKE_TEST_REDIS is not set")
	}
	var alerts []string
	var mu sync.Mutex
	alertsNow := func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(alerts) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/destination"):
			_, _ = w.Write([]byte(os.Getenv("LAKE_TEST_SETTINGS")))
		case strings.HasSuffix(r.URL.Path, "/alerts"):
			var a struct {
				Kind string `json:"alert_type"`
			}
			_ = json.NewDecoder(r.Body).Decode(&a)
			mu.Lock()
			alerts = append(alerts, a.Kind)
			mu.Unlock()
		default:
			_, _ = w.Write([]byte(`{"valid_for_seconds":300,"tables":{}}`)) // the do-not-load list
		}
	}))
	defer srv.Close()
	t.Setenv("CONTROL_PLANE_URL", srv.URL)
	t.Setenv("WORKER_SHARED_SECRET", "x")
	opt, err := redis.ParseURL(at)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	rdb, cp := redis.NewClient(opt), newControlPlane()
	cfg := loadConfig()
	cfg.StreamPrefix, cfg.MaxWait, cfg.Buckets = "test:stream:", 100*time.Millisecond, 2
	conn := fmt.Sprintf("live%d", time.Now().UnixNano())
	schema, key := conn, cfg.StreamPrefix+conn
	go runConnection(ctx, rdb, cfg, cp, "sink-1", conn)

	send := func(raws ...string) {
		t.Helper()
		for _, raw := range raws {
			raw = strings.ReplaceAll(raw, `"dest_schema":"s"`, `"dest_schema":"`+schema+`"`)
			if err := rdb.XAdd(ctx, &redis.XAddArgs{Stream: key, Values: []any{"task", raw}}).Err(); err != nil {
				t.Fatal(err)
			}
		}
		for deadline := time.Now().Add(40 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if n, err := rdb.XLen(ctx, key).Result(); err == nil && n == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("the sink did not finish: %v", alertsNow())
			}
		}
	}
	settings, err := loadSettings(ctx, cfg, cp, conn)
	if err != nil {
		t.Fatal(err)
	}
	cat, err := OpenCatalog(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	reader := &Writer{cat: cat}
	want := func(what string, rows map[string]string) {
		t.Helper()
		got, tbl := contentsOf(t, reader, schema)
		if !maps.Equal(got, rows) {
			t.Fatalf("%s: %d rows, want %d", what, len(got), len(rows))
		}
		t.Logf("%s: %d rows, format v%d, %+v", what, len(got), tbl.Metadata().FormatVersion(), liveDeletes(t, tbl))
	}
	loaded := func(c []change) string {
		return strings.Replace(message(t, c), `"format"`, `"snapshot":true,"format"`, 1)
	}
	model := map[string]string{}
	var all []change
	for i := range 2000 {
		all = append(all, change{"INSERT", i, "first"})
		model[fmt.Sprint(i)] = "first"
	}
	send(beginLoad, message(t, []change{{"UPDATE", 5, "live"}}), loaded(all[:1000]), loaded(all[1000:]),
		`{"format":2,"type":"snapshot_complete"}`)
	model["5"] = "live"
	want("first load", model)

	send(message(t, []change{{"UPDATE", 1, "new"}, {"DELETE", 2, ""}, {"INSERT", 5000, "x"}}))
	model["1"], model["5000"] = "new", "x"
	delete(model, "2")
	want("changes", model)

	// Rows 0 to 99 are gone at the source, and nobody said so.
	for i := range 100 {
		delete(model, fmt.Sprint(i))
	}
	send(beginReload, loaded(all[100:]), message(t, []change{{"UPDATE", 200, "during"}}))
	send(loaded([]change{{"INSERT", 5000, "x"}}), complete)
	model["200"] = "during"
	want("reload", model)
	if slices.Contains(alertsNow(), "sink_reload_kept") {
		t.Fatal("the reload kept old rows")
	}
	fmt.Printf("table %s.t\n", schema) // for a look with other programs

	// Another program merges the files during a reload: nothing may be removed, and somebody must be told.
	send(beginReload, loaded(all[100:1000]))
	rewriteWithoutJob(t, reader, schema)
	send(message(t, []change{{"INSERT", 6000, "y"}}), complete)
	for k := range model {
		if n, _ := strconv.Atoi(k); n < 1000 {
			model[k] = "first"
		}
	}
	model["6000"] = "y"
	want("reload with a foreign merge", model)
	for range 50 {
		if slices.Contains(alertsNow(), "sink_reload_kept") {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("nobody was told: %v", alertsNow())
}

// TestLiveFormat3 writes a table with deletion vectors to S3, for a look with another program. It needs no catalog
// server, because Nessie has no format 3 yet.
func TestLiveFormat3(t *testing.T) {
	if os.Getenv("LAKE_TEST_REDIS") == "" {
		t.Skip("LAKE_TEST_REDIS is not set")
	}
	var s Settings
	if err := json.Unmarshal([]byte(os.Getenv("LAKE_TEST_SETTINGS")), &s); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	identity, err := s.AWS.config(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	props := iceberg.Properties{"allow-unsafe-commits": "true"} // this test is the only writer
	maps.Copy(props, s.Properties)
	r := newSinkRun(t, 3)
	r.w.cat, err = hadoop.NewCatalog(ctx, "live", fmt.Sprintf("s3://lake/v3-%d", time.Now().UnixNano()), props, hadoop.WithIORegistry(s.storageAs(identity, true, &area{})))
	if err != nil {
		t.Fatal(err)
	}
	model, rnd := map[string]string{}, rand.New(rand.NewPCG(1, 2))
	for i := range 12 {
		r.live(randomChanges(rnd, model, 200, 1000, i, func(k int) any { return k })...)
	}
	r.want("changes", model)
	r.send(beginReload)
	delete(model, "7") // gone at the source
	r.loaded("t", model)
	r.live(randomChanges(rnd, model, 200, 1000, 99, func(k int) any { return k })...)
	r.send(complete)
	r.want("reload", model)
	r.live(randomChanges(rnd, model, 200, 1000, 100, func(k int) any { return k })...)
	r.want("more changes", model)
	_, tbl := contents(t, r.w)
	if d := liveDeletes(t, tbl); d.vectors == 0 || d.equality != 0 {
		t.Fatalf("%+v", d)
	}
	sum := 0
	for k := range model {
		n, _ := strconv.Atoi(k)
		sum += n
	}
	fmt.Printf("format 3: %d rows, sum of id %d, %s\n", len(model), sum, tbl.MetadataLocation())
}
