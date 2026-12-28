// Package copytest runs a source against a real server and keeps the copy a destination would
// have. The live tests of the sqlserver and oracle sources use it.
package copytest

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/sshtunnel/sshtest"
)

type held struct {
	row map[string]any // nil after a delete
	pos contract.Pos
}

// Copy is a running source and the rows it sent.
type Copy struct {
	T        *testing.T
	Kind     string
	Settings map[string]any
	Tables   []string // schema.name

	mu      sync.Mutex
	state   json.RawMessage
	reload  string
	status  []string
	log     map[string]any
	schemas map[string]any
	arrived map[string]map[string]any  // newest by arrival
	byPos   map[string]map[string]held // newest by position, as the lake keeps it
	noted   map[string]bool            // keys that changed since the first load began; nil outside of one
	last    string
	rdb     *redis.Client
	plane   *httptest.Server
	stop    context.CancelFunc
	done    chan struct{}
}

// Settings reads the settings of a test server from a JSON file named by an environment variable.
func Settings(t *testing.T, name string) map[string]any {
	path := os.Getenv(name)
	if path == "" || os.Getenv("CONNECT_TEST_REDIS") == "" {
		t.Skip(name + " or CONNECT_TEST_REDIS is not set")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// Start needs a Redis that may be emptied.
func (c *Copy) Start() {
	opt, err := redis.ParseURL(os.Getenv("CONNECT_TEST_REDIS"))
	if err != nil {
		c.T.Fatal(err)
	}
	if every, err := time.ParseDuration(os.Getenv("CONNECT_TEST_SSH_BREAKS")); err == nil {
		c.throughTunnel(every)
	}
	c.rdb = redis.NewClient(opt)
	c.rdb.FlushDB(context.Background())
	c.last, c.schemas = "0", map[string]any{}
	c.arrived, c.byPos = map[string]map[string]any{}, map[string]map[string]held{}
	c.plane = httptest.NewServer(http.HandlerFunc(c.answer))
	c.T.Cleanup(func() { c.Stop(); c.plane.Close(); c.rdb.Close() })
	c.Resume()
}

// throughTunnel makes the source go through an SSH server that ends all connections now and then.
// CONNECT_TEST_SSH_BREAKS=5s runs every live test that way.
func (c *Copy) throughTunnel(breaks time.Duration) {
	server := sshtest.Start(c.T)
	c.Settings = maps.Clone(c.Settings)
	maps.Copy(c.Settings, map[string]any{"ssh": true, "ssh_host": server.Settings.Host, "ssh_port": server.Settings.Port, "ssh_username": server.Settings.User,
		"ssh_auth": "Private key", "ssh_private_key": server.Key, "ssh_host_key": server.Settings.HostKey})
	ended := make(chan struct{})
	c.T.Cleanup(func() { close(ended) })
	go func() {
		for tick := time.Tick(breaks); ; server.Break() {
			select {
			case <-ended:
				return
			case <-tick:
			}
		}
	}()
}

func (c *Copy) Resume() {
	ctx, stop := context.WithCancel(context.Background())
	c.stop, c.done = stop, make(chan struct{})
	r := &connect.Reader{CP: cp.New(c.plane.URL, "x"), Redis: c.rdb, Every: 200 * time.Millisecond}
	go func() { r.Run(ctx); close(c.done) }()
}

func (c *Copy) Stop() {
	if c.stop != nil {
		c.stop()
		<-c.done
		c.stop = nil
	}
}

// Reload does what the button in the console does.
func (c *Copy) Reload(tag string) { c.mu.Lock(); c.reload = tag; c.mu.Unlock() }

func (c *Copy) answer(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	say := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch path := strings.TrimPrefix(r.URL.Path, "/api/v1/internal"); {
	case path == "/connect/sources":
		var tables []any
		for _, name := range c.Tables {
			schema, table, _ := strings.Cut(name, ".")
			tables = append(tables, map[string]any{"schema": schema, "name": table, "routes": []any{map[string]any{"connection_id": "c",
				"dest_connector_type": "memory", "dest_schema": "d", "dest_table": table, "transform_steps": []any{}}}})
		}
		a := map[string]any{"source_id": "src", "connector_type": c.Kind, "epoch": 1, "tables": tables, "settings": c.Settings, "reload": c.reload}
		if c.state != nil {
			a["state"] = c.state
		}
		say([]any{a})
	case strings.HasSuffix(path, "/state") && r.Method == http.MethodGet:
		say(map[string]any{"state": c.state, "epoch": 1})
	case strings.HasSuffix(path, "/state"):
		c.state, _ = json.Marshal(in["state"])
		w.WriteHeader(http.StatusNoContent)
	case path == "/table-schemas":
		c.schemas[fmt.Sprint(in["source_schema"], ".", in["source_table"])] = in["columns"]
		say(map[string]any{"schema_id": len(c.schemas)})
	case strings.HasSuffix(path, "/capture-status"):
		c.status = append(c.status, fmt.Sprint(in["status"], ": ", in["reason"]))
		say(map[string]any{})
	case strings.HasSuffix(path, "/log-status"):
		c.log = in
		say(map[string]any{})
	default:
		say(map[string]any{})
	}
}

// Log is what the reader last told about the log of the source, as soon as there is something.
func (c *Copy) Log(within time.Duration) map[string]any {
	c.T.Helper()
	for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		c.mu.Lock()
		told := c.log
		c.mu.Unlock()
		if told != nil {
			return told
		}
	}
	c.T.Fatal("nothing was told about the log of the source")
	return nil
}

// Status are the messages a person would have seen.
func (c *Copy) Status() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string{}, c.status...)
}

func (c *Copy) Columns(table string) any { c.mu.Lock(); defer c.mu.Unlock(); return c.schemas[table] }

// drain applies what was sent since the last call.
func (c *Copy) drain() {
	for {
		got, err := c.rdb.XRead(context.Background(), &redis.XReadArgs{Streams: []string{"fusion:connect:stream:c", c.last}, Count: 500, Block: 50 * time.Millisecond}).Result()
		if err != nil || len(got) == 0 {
			return
		}
		for _, m := range got[0].Messages {
			c.last = m.ID
			var msg contract.Message
			d := json.NewDecoder(strings.NewReader(m.Values["task"].(string)))
			d.UseNumber()
			if err := d.Decode(&msg); err != nil {
				c.T.Fatal(err)
			}
			c.apply(msg)
			c.rdb.XDel(context.Background(), "fusion:connect:stream:c", m.ID)
		}
	}
}

func (c *Copy) apply(msg contract.Message) {
	name := msg.SourceSchema + "." + msg.SourceTable
	switch { // as connect's guard does it
	case msg.Type == contract.TypeSnapshotBegin && c.noted == nil:
		c.noted = map[string]bool{}
	case msg.Type == contract.TypeSnapshotComplete:
		c.noted = nil
	}
	if msg.Type == contract.TypeTruncate {
		c.arrived[name], c.byPos[name] = map[string]any{}, map[string]held{}
		return
	}
	if c.arrived[name] == nil {
		c.arrived[name], c.byPos[name] = map[string]any{}, map[string]held{}
	}
	for _, e := range msg.Events {
		var row map[string]any
		if e.Op != "DELETE" {
			d := json.NewDecoder(strings.NewReader(string(e.After)))
			d.UseNumber()
			if err := d.Decode(&row); err != nil {
				c.T.Fatal(err)
			}
		}
		key := string(e.PK)
		old, had := c.byPos[name][key]
		if msg.Snapshot && c.noted[name+key] {
			continue // a loaded row never replaces a change
		}
		if !msg.Snapshot && c.noted != nil {
			c.noted[name+key] = true
		}
		if !had || e.Pos.Compare(old.pos) >= 0 {
			c.byPos[name][key] = held{row: row, pos: e.Pos}
		}
		if row == nil {
			delete(c.arrived[name], key)
		} else {
			c.arrived[name][key] = row
		}
	}
}

func text(rows map[string]any) string { raw, _ := json.Marshal(rows); return string(raw) }

// Rows are the rows of the copy, by key.
func (c *Copy) Rows(table string) map[string]any { c.drain(); return c.arrived[table] }

// Expect waits until the copy equals the rows that want returns, by both ways of ordering.
func (c *Copy) Expect(table string, patience time.Duration, want func() map[string]any) {
	c.T.Helper()
	var a, b, w string
	for end := time.Now().Add(patience); time.Now().Before(end); time.Sleep(300 * time.Millisecond) {
		c.drain()
		byPos := map[string]any{}
		for k, h := range c.byPos[table] {
			if h.row != nil {
				byPos[k] = h.row
			}
		}
		a, b, w = text(c.arrived[table]), text(byPos), text(want())
		if a == w && b == w {
			return
		}
	}
	c.T.Fatalf("%s is not the same as at the source\nby arrival  %s\nby position %s\nat source   %s\nstatus %v", table, cut(a), cut(b), cut(w), c.Status())
}

func cut(s string) string {
	if len(s) > 3000 {
		return s[:3000] + "..."
	}
	return s
}
