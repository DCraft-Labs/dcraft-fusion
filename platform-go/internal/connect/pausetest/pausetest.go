// Package pausetest copies a small database that changes all the time into a real destination,
// pauses the connection, changes and deletes rows meanwhile, resumes it, and compares every row.
// The writer is a process of its own that is killed at random moments.
package pausetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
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

const schema = "cdc_pause"

var tables = []string{"big", "small"}

// Target is a table as the destination has it.
func Target(table string) *connect.Target {
	return &connect.Target{Schema: schema, Name: table, Keys: []string{"id"},
		Columns: []connect.Column{{Name: "id", Type: connect.Long}, {Name: "v", Type: connect.String}, {Name: connect.Misfits, Type: connect.String}}}
}

type change struct {
	table string
	connect.Change
}

// database is the source.
type database struct {
	mu   sync.Mutex
	cut  uint64 // the log before this place is gone
	rows map[string]map[int]string
	log  []change
}

func (d *database) set(table string, id int, v string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := change{table, connect.Change{Op: "UPDATE", Pos: contract.Pos{uint64(len(d.log) + 1)}, TS: time.Now().UnixMilli()}}
	if _, had := d.rows[table][id]; v == "" {
		if !had {
			return
		}
		delete(d.rows[table], id)
		c.Op, c.Key = "DELETE", map[string]any{"id": id}
	} else {
		d.rows[table][id], c.Row = v, map[string]any{"id": id, "v": v}
	}
	d.log = append(d.log, c)
}

// forget cuts the log off, so that only a complete reload can bring what happened before.
func (d *database) forget() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cut = uint64(len(d.log))
}

func (d *database) lost(at uint64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return at < d.cut
}

func (d *database) read(table string) (map[int]string, uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := map[int]string{}
	for k, v := range d.rows[table] {
		out[k] = v
	}
	return out, uint64(len(d.log))
}

func (d *database) since(at uint64) []change {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.log[at:min(uint64(len(d.log)), at+50)]
}

func (*database) Check(context.Context) error                       { return nil }
func (*database) Discover(context.Context) ([]connect.Table, error) { return nil, nil }
func (*database) Close() error                                      { return nil }

// Read loads what is not loaded, in small parts between which the log goes on.
func (d *database) Read(ctx context.Context, f *connect.Feed) error {
	st := struct{ At uint64 }{}
	if found, err := f.State(&st); err != nil {
		return err
	} else if !found {
		_, st.At = d.read(tables[0])
	} else if d.lost(st.At) {
		return connect.Lost(errors.New("the log is gone"))
	}
	follow := func() error {
		for _, c := range d.since(st.At) {
			for _, t := range f.Tables() {
				if t.Name != c.table {
					continue
				}
				if err := f.Rows(ctx, "s", c.table, []connect.Change{c.Change}); err != nil {
					return err
				}
			}
			st.At++
		}
		return nil
	}
	for _, t := range f.Tables() {
		if err := f.Schema(ctx, connect.Table{Schema: "s", Name: t.Name, Keys: []string{"id"}, Columns: Target(t.Name).Columns[:2]}); err != nil {
			return err
		}
	}
	for _, t := range f.Tables() {
		if t.Loaded {
			continue
		}
		rows, at := d.read(t.Name)
		var part []connect.Change
		n := 0
		for id, v := range rows {
			part = append(part, connect.Change{Row: map[string]any{"id": id, "v": v}, TS: time.Now().UnixMilli()})
			if n++; len(part) < 40 && n < len(rows) {
				continue
			}
			if err := f.Load(ctx, "s", t.Name, contract.Pos{at}, part); err != nil {
				return err
			}
			part = nil
			if err := follow(); err != nil {
				return err
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err := f.TableLoaded(ctx, "s", t.Name, int64(len(rows))); err != nil {
			return err
		}
	}
	for ctx.Err() == nil {
		if err := follow(); err != nil {
			return err
		}
		if err := f.Save(ctx, st, contract.Pos{st.At}); err != nil {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
	return ctx.Err()
}

type bench struct {
	*testing.T
	db   *database
	kind string
	set  connect.Settings
	env  []string

	mu      sync.Mutex
	paused  bool
	reload  string
	state   json.RawMessage
	epoch   uint64
	schemas []json.RawMessage
	reports []string
	alerts  []string
}

func (b *bench) answer(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var raw json.RawMessage
	_ = json.NewDecoder(r.Body).Decode(&raw)
	say := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/internal")
	switch {
	case path == "/connect/sources":
		list := []any{}
		for _, t := range tables {
			if !b.paused {
				list = append(list, map[string]any{"schema": "s", "name": t, "keys": []string{"id"}, "routes": []any{map[string]any{"connection_id": "p", "dest_connector_type": b.kind,
					"dest_schema": schema, "dest_table": t, "primary_keys": []string{"id"}, "transform_steps": []any{}}}})
			}
		}
		say([]any{map[string]any{"source_id": "src", "connector_type": "pausetest", "epoch": b.epoch, "state": b.state, "tables": list, "reload": b.reload}})
	case strings.HasSuffix(path, "/state") && r.Method == http.MethodPut:
		var in struct {
			State json.RawMessage `json:"state"`
			Epoch uint64          `json:"epoch"`
		}
		_ = json.Unmarshal(raw, &in)
		b.state, b.epoch = in.State, in.Epoch
	case strings.HasSuffix(path, "/state"):
		say(map[string]any{"state": b.state, "epoch": b.epoch})
	case path == "/connect/destinations/p":
		say(map[string]any{"connector_type": b.kind, "settings": b.set})
	case path == "/connect/connections/p/tables":
		list := []any{}
		for _, t := range tables {
			list = append(list, map[string]any{"source_schema": "s", "source_table": t, "dest_schema": schema, "dest_table": t, "enabled": true, "shared": false})
		}
		say(map[string]any{"tables": list})
	case path == "/connect/connections/p/reloaded":
		b.reports = append(b.reports, string(raw))
	case path == "/privacy/suppressed":
		say(map[string]any{"valid_for_seconds": 150, "tables": map[string]any{}})
	case path == "/lake/alerts":
		b.alerts = append(b.alerts, string(raw))
	case path == "/table-schemas":
		b.schemas = append(b.schemas, raw)
		say(map[string]any{"schema_id": len(b.schemas)})
	case strings.HasPrefix(path, "/table-schemas/"):
		n := 0
		_, _ = fmt.Sscan(strings.TrimPrefix(path, "/table-schemas/"), &n)
		say(b.schemas[n-1])
	default:
		say(map[string]any{})
	}
}

// Run needs a Redis that may be emptied, and a destination in which the schema cdc_pause may be
// filled. read gives the rows people see, by the text of the id.
func Run(t *testing.T, kind string, set connect.Settings, read func(t *testing.T, target *connect.Target) map[string]map[string]string) {
	at := os.Getenv("CONNECT_TEST_REDIS")
	if plane := os.Getenv("PAUSETEST_PLANE"); plane != "" { // this is the writer
		opt, _ := redis.ParseURL(at)
		(&connect.Writer{CP: cp.New(plane, "x"), Redis: redis.NewClient(opt), Every: 50 * time.Millisecond, Batch: 100, Wait: 20 * time.Millisecond}).Run(context.Background())
		return
	}
	if at == "" {
		t.Skip("CONNECT_TEST_REDIS is not set")
	}
	opt, err := redis.ParseURL(at)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	rdb := redis.NewClient(opt)
	rdb.FlushDB(ctx)
	b := &bench{T: t, db: &database{rows: map[string]map[int]string{"big": {}, "small": {}}}, kind: kind, set: set, epoch: 1, state: json.RawMessage("{}")}
	plane := httptest.NewServer(http.HandlerFunc(b.answer))
	defer plane.Close()
	b.env = append(os.Environ(), "PAUSETEST_PLANE="+plane.URL)
	connect.RegisterSource("pausetest", func(context.Context, connect.Settings) (connect.Source, error) { return b.db, nil })
	go (&connect.Reader{CP: cp.New(plane.URL, "x"), Redis: rdb, Every: 50 * time.Millisecond}).Run(ctx)

	for id := range 300 {
		b.db.set("big", id, "first")
	}
	for id := range 20 {
		b.db.set("small", id, "first")
	}
	next, kills := 1000, 0
	change := func(n int) {
		for range n {
			b.db.set("big", rand.IntN(300), fmt.Sprint("changed ", rand.IntN(1000)))
			b.db.set("big", rand.IntN(next), "")
			b.db.set("big", next, "new")
			next++
		}
	}
	b.same("the first load", b.writer(), read)
	for round := range 3 {
		b.pause(true)
		time.Sleep(300 * time.Millisecond)
		change(40)
		for id := range 20 {
			if round > 0 || id%2 == 0 {
				b.db.set("small", id, "")
			}
		}
		b.db.forget()
		b.mu.Lock()
		b.reload = fmt.Sprint("after pause ", round) // the button in the console
		b.mu.Unlock()
		b.pause(false)
		for range 6 { // killed while the reload runs
			w := b.writer()
			for until := time.Now().Add(time.Duration(300+rand.IntN(900)) * time.Millisecond); time.Now().Before(until); time.Sleep(15 * time.Millisecond) {
				change(1)
			}
			w()
			kills++
		}
		b.same(fmt.Sprint("after pause ", round+1), b.writer(), read)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.reports) < 3 || strings.Contains(strings.Join(b.alerts, ""), "critical") {
		t.Errorf("%d reports, alerts %v", len(b.reports), b.alerts)
	}
	if left := rdb.Keys(ctx, "fusion:connect:guard:*").Val(); len(left) > 0 {
		t.Errorf("left in Redis: %v", left)
	}
	reports := strings.Join(b.reports, " ")
	if !strings.Contains(reports, `"table_ref":"cdc_pause.small","removed":10}`) && !strings.Contains(reports, `"removed":10,"table_ref":"cdc_pause.small"`) {
		t.Error("the table small lost 10 rows, but no report says so")
	}
	t.Logf("%s: every row is the same after 3 pauses and %d kills, %d changes. Reports: %s", kind, kills, len(b.db.log), reports)
}

func (b *bench) pause(yes bool) { b.mu.Lock(); b.paused = yes; b.mu.Unlock() }

// writer starts the writer and returns what kills it.
func (b *bench) writer() func() {
	c := exec.Command(os.Args[0], "-test.run=^"+b.Name()+"$")
	c.Env = b.env
	if err := c.Start(); err != nil {
		b.Fatal(err)
	}
	return func() { _ = c.Process.Kill(); _ = c.Wait() }
}

func (b *bench) same(what string, kill func(), read func(*testing.T, *connect.Target) map[string]map[string]string) {
	b.Helper()
	defer kill()
	diff := ""
	for range 100 {
		time.Sleep(300 * time.Millisecond)
		diff = ""
		for _, table := range tables {
			want, _ := b.db.read(table)
			got := read(b.T, Target(table))
			for id, v := range want {
				if r := got[fmt.Sprint(id)]; r["v"] != v {
					diff += fmt.Sprintf("%s %d is %q, not %q; ", table, id, r["v"], v)
				}
				delete(got, fmt.Sprint(id))
			}
			for id := range got {
				diff += fmt.Sprintf("%s %s is gone at the source; ", table, id)
			}
		}
		if diff == "" {
			return
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.Fatalf("%s: %.1500s\nalerts %v", what, diff, b.alerts)
}
