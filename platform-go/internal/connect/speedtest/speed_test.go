// Package speedtest tells how fast each source gets rows into Redis, against stand-ins that are
// themselves quick, or against a real server where a stand-in would say nothing.
//
//	CONNECT_TEST_SPEED=1000000 CONNECT_TEST_REDIS=redis://127.0.0.1:6379/9 go test -v -run Speed/files ./internal/connect/speedtest
//
// The Redis database is emptied.
package speedtest

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"dcraft/platform/internal/connect"
	_ "dcraft/platform/internal/connect/files"
	_ "dcraft/platform/internal/connect/kafka"
	_ "dcraft/platform/internal/connect/kinesis"
	_ "dcraft/platform/internal/connect/mcp_tool"
	_ "dcraft/platform/internal/connect/mqtt"
	_ "dcraft/platform/internal/connect/rest"
	_ "dcraft/platform/internal/connect/webhook"
	"dcraft/platform/internal/cp"
)

const stream = "fusion:connect:stream:c"

// lab is a running source whose rows are counted and thrown away.
type lab struct {
	*testing.T
	rows   int
	rdb    *redis.Client
	loaded chan struct{} // the first load has ended
	closed bool
	first  time.Time // when the first row came
	last   time.Time
	seen   int
}

// run reads a table until all rows have arrived. feed, if any, starts sending after the first load.
func run(t *testing.T, kind, schema, table string, rows int, settings map[string]any, feed func()) {
	t.Helper()
	opt, err := redis.ParseURL(os.Getenv("CONNECT_TEST_REDIS"))
	if err != nil {
		t.Fatal(err)
	}
	l := &lab{T: t, rows: rows, rdb: redis.NewClient(opt), loaded: make(chan struct{})}
	defer l.rdb.Close()
	l.rdb.FlushDB(context.Background())
	var state json.RawMessage
	plane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&in)
		var out any = map[string]any{}
		switch path := r.URL.Path; {
		case strings.HasSuffix(path, "/connect/sources"):
			out = []any{map[string]any{"source_id": "src", "connector_type": kind, "settings": settings, "state": state, "epoch": 1, "tables": []any{map[string]any{"schema": schema, "name": table,
				"routes": []any{map[string]any{"connection_id": "c", "dest_connector_type": "memory", "dest_schema": "d", "dest_table": table}}}}}}
		case strings.HasSuffix(path, "/state"):
			if r.Method != http.MethodGet {
				state = in["state"]
				w.WriteHeader(http.StatusNoContent)
				return
			}
			out = map[string]any{"state": state, "epoch": 1}
		case strings.HasSuffix(path, "/table-schemas"):
			out = map[string]any{"schema_id": 1}
		case strings.HasSuffix(path, "/first-load") && strings.Contains(string(in["tables"]), "completed") && !l.closed:
			l.closed = true
			close(l.loaded)
		case strings.HasSuffix(path, "/capture-status") && strings.Contains(string(in["status"]), "stopped"):
			t.Error("the source stopped:", string(in["reason"]))
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer plane.Close()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&connect.Reader{CP: cp.New(plane.URL, "x"), Redis: l.rdb, Every: 100 * time.Millisecond}).Run(ctx)
	}()
	defer func() { stop(); <-done }()
	begun := time.Now()
	if feed != nil {
		select {
		case <-l.loaded:
		case <-time.After(30 * time.Second):
			t.Fatal("the first load did not end")
		}
		for last := time.Now(); time.Since(last) < 200*time.Millisecond; { // rows of the first load do not count
			if l.read() {
				last = time.Now()
			}
		}
		if l.seen > 0 {
			t.Logf("%-8s %d rows in the first load: %.0f rows/s", kind, l.seen, float64(l.seen)/l.last.Sub(begun).Seconds())
		}
		begun, l.seen, l.first = time.Now(), 0, time.Time{}
		go feed()
	}
	for last := time.Now(); l.seen < rows; {
		if l.read() {
			last = time.Now()
		} else if time.Since(last) > 20*time.Second || t.Failed() {
			t.Fatalf("only %d of %d rows arrived", l.seen, rows)
		}
	}
	took := time.Since(l.first)
	t.Logf("%-8s %d rows in %.1f s after the first one (%.1f s in all): %.0f rows/s", kind, l.seen, took.Seconds(), time.Since(begun).Seconds(), float64(l.seen)/took.Seconds())
}

func (l *lab) read() bool {
	got, err := l.rdb.XRead(context.Background(), &redis.XReadArgs{Streams: []string{stream, "0"}, Count: 100, Block: 20 * time.Millisecond}).Result()
	if err != nil || len(got) == 0 {
		return false
	}
	var ids []string
	for _, m := range got[0].Messages {
		ids = append(ids, m.ID)
		l.seen += strings.Count(m.Values["task"].(string), `{"op":`)
	}
	if l.seen > 0 && l.first.IsZero() {
		l.first = time.Now()
	}
	l.rdb.XDel(context.Background(), stream, ids...)
	l.last = time.Now()
	return true
}

func wanted(t *testing.T) int {
	n, _ := strconv.Atoi(os.Getenv("CONNECT_TEST_SPEED"))
	if n == 0 || os.Getenv("CONNECT_TEST_REDIS") == "" {
		t.Skip("CONNECT_TEST_SPEED or CONNECT_TEST_REDIS is not set")
	}
	t.Setenv("ALLOWED_INTERNAL_HOSTS", cmp.Or(os.Getenv("ALLOWED_INTERNAL_HOSTS"), "127.0.0.1"))
	t.Setenv("CONNECT_ALLOWED_INTERNAL_HOSTS", "127.0.0.1") // plain HTTP to the stand-ins
	return n
}
