// Package feedtest runs a source against a fake control plane and a real, empty Redis, and
// shows the rows that a destination would have. Only tests use it.
package feedtest

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
)

const stream = "fusion:connect:stream:c"

type Run struct {
	t      *testing.T
	kind   string
	set    map[string]any
	schema string
	rdb    *redis.Client
	client *cp.Client
	stop   func()

	mu     sync.Mutex
	tables []string
	state  json.RawMessage
	early  json.RawMessage // the last state saved before this start sent its first message
	sent   int64           // messages in the stream when this start began
	epoch  int
	errs   []string
	loaded []string
}

// New prepares a source with the given tables. Every table has one connection, "c".
func New(t *testing.T, kind, schema string, set map[string]any, tables ...string) *Run {
	t.Helper()
	path, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skip("redis-server is not installed")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	cmd := exec.Command(path, "--port", fmt.Sprint(port), "--bind", "127.0.0.1", "--save", "", "--appendonly", "no", "--maxmemory", "200mb", "--dir", t.TempDir())
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	r := &Run{t: t, kind: kind, schema: schema, set: set, tables: tables, epoch: 1, stop: func() {},
		rdb: redis.NewClient(&redis.Options{Addr: fmt.Sprintf("127.0.0.1:%d", port)})}
	plane := httptest.NewServer(http.HandlerFunc(r.serve))
	r.client = cp.New(plane.URL, "x")
	t.Cleanup(func() {
		r.stop()
		plane.Close()
		_ = r.rdb.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	for range 100 {
		if r.rdb.Ping(context.Background()).Err() == nil {
			return r
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("redis-server did not start")
	return nil
}

func (r *Run) serve(w http.ResponseWriter, q *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var in map[string]json.RawMessage
	_ = json.NewDecoder(q.Body).Decode(&in)
	var out any = map[string]any{}
	switch path := strings.TrimPrefix(q.URL.Path, "/api/v1/internal"); {
	case path == "/connect/sources":
		var tables []any
		for _, name := range r.tables {
			tables = append(tables, map[string]any{"schema": r.schema, "name": name, "routes": []any{map[string]any{
				"connection_id": "c", "dest_connector_type": "memory", "dest_schema": "d", "dest_table": name}}})
		}
		out = []any{map[string]any{"source_id": "src", "connector_type": r.kind, "settings": r.set, "tables": tables, "state": r.state, "epoch": r.epoch}}
	case strings.HasSuffix(path, "/state") && q.Method == http.MethodGet:
		out = map[string]any{"state": r.state, "epoch": r.epoch}
	case strings.HasSuffix(path, "/state"):
		r.state = in["state"]
		if r.length() == r.sent {
			r.early = r.state
		}
		w.WriteHeader(http.StatusNoContent)
		return
	case path == "/table-schemas":
		out = map[string]any{"schema_id": 1}
	case strings.HasSuffix(path, "/first-load"):
		if strings.Contains(string(in["tables"]), "completed") {
			r.loaded = append(r.loaded, string(in["tables"]))
		}
	case strings.HasSuffix(path, "/capture-status"):
		if strings.Contains(string(in["status"]), "stopped") {
			r.errs = append(r.errs, string(in["reason"]))
		}
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (r *Run) length() int64 {
	return r.rdb.XLen(context.Background(), stream).Val()
}

func (r *Run) Start() {
	r.mu.Lock()
	r.early, r.sent = r.state, r.length()
	r.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&connect.Reader{CP: r.client, Redis: r.rdb, Every: 100 * time.Millisecond}).Run(ctx)
	}()
	r.stop = sync.OnceFunc(func() { cancel(); <-done })
}

func (r *Run) Stop() { r.stop() }

// Crash stops the source and puts back what was saved before this start sent its first message:
// the worst case of a crash, where everything was sent and none of it was saved.
func (r *Run) Crash() {
	r.stop()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state = r.early
}

// Set changes one setting before the next start.
func (r *Run) Set(key string, v any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.set[key] = v
}

func (r *Run) Loads() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.loaded)
}

func (r *Run) Errors() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.errs, "\n")
}

// Rows applies every message in its order and returns "key" to "row" as JSON. It fails when a
// live position goes back, because the lake keeps the row with the higher position.
func (r *Run) Rows(table string) map[string]string {
	r.t.Helper()
	all, err := r.rdb.XRange(context.Background(), stream, "-", "+").Result()
	if err != nil {
		r.t.Fatal(err)
	}
	rows, live := map[string]string{}, map[string]bool{}
	var last contract.Pos
	for _, one := range all {
		var m contract.Message
		if err := json.Unmarshal([]byte(one.Values["task"].(string)), &m); err != nil {
			r.t.Fatal(err)
		}
		if m.SourceTable != table {
			continue
		}
		if m.Type == contract.TypeTruncate {
			clear(rows)
		}
		for _, e := range m.Events {
			k := string(e.PK)
			if m.Snapshot {
				if !live[k] {
					rows[k] = string(e.After)
				}
				continue
			}
			if e.Pos.Compare(last) < 0 {
				r.t.Fatalf("the position went back from %v to %v", last, e.Pos)
			}
			last, live[k] = e.Pos, true
			if e.Op == "DELETE" {
				delete(rows, k)
			} else {
				rows[k] = string(e.After)
			}
		}
	}
	return rows
}

// Events counts the row changes that were sent for a table.
func (r *Run) Events(table string) (n int) {
	all, _ := r.rdb.XRange(context.Background(), stream, "-", "+").Result()
	for _, one := range all {
		var m contract.Message
		if json.Unmarshal([]byte(one.Values["task"].(string)), &m) == nil && m.SourceTable == table {
			n += len(m.Events)
		}
	}
	return n
}

// Wait waits until ok, and fails with what was seen.
func (r *Run) Wait(what string, ok func() bool) {
	r.t.Helper()
	for range 200 {
		if ok() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	r.t.Fatalf("not seen: %s. Errors: %s", what, r.Errors())
}
