package connect

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
)

// memory is a destination that keeps its rows in a map.
type memory struct {
	mu   sync.Mutex
	rows map[string]Row
	fail int // Apply fails this many times
}

func (m *memory) Check(context.Context) error             { return nil }
func (m *memory) Prepare(context.Context, *Target) error  { return nil }
func (m *memory) Truncate(context.Context, *Target) error { m.rows = map[string]Row{}; return nil }
func (m *memory) Close() error                            { return nil }
func (m *memory) Apply(_ context.Context, _ *Target, rows []Row) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail > 0 {
		m.fail--
		return fmt.Errorf("the destination is away")
	}
	for _, r := range rows {
		if r.Delete {
			delete(m.rows, fmt.Sprint(r.Key))
		} else {
			m.rows[fmt.Sprint(r.Key)] = r
		}
	}
	return nil
}

// scripted loads two rows while one of them changes, then follows changes.
type scripted struct{}

func (scripted) Check(context.Context) error               { return nil }
func (scripted) Discover(context.Context) ([]Table, error) { return nil, nil }
func (scripted) Close() error                              { return nil }
func (scripted) Read(ctx context.Context, f *Feed) error {
	table := Table{Schema: "s", Name: "t", Keys: []string{"id"}, Columns: []Column{{Name: "id", Type: Long}, {Name: "price", Type: Decimal}, {Name: "who", Type: String}}}
	if err := f.Schema(ctx, table); err != nil {
		return err
	}
	row := func(id int, price, who string) map[string]any {
		return map[string]any{"id": id, "price": price, "who": who}
	}
	if found, err := f.State(&struct{}{}); err != nil || found {
		<-ctx.Done()
		return err
	}
	start := contract.Pos{100}
	steps := []func() error{
		func() error { return f.Load(ctx, "s", "t", start, []Change{{Row: row(1, "1.00", "a")}}) },
		func() error {
			return f.Rows(ctx, "s", "t", []Change{{Op: "UPDATE", Row: row(2, "2.50", "new"), Pos: contract.Pos{101}}, {Op: "DELETE", Key: map[string]any{"id": 3}, Pos: contract.Pos{102}}})
		},
		func() error {
			return f.Load(ctx, "s", "t", start, []Change{{Row: row(2, "2.00", "old")}, {Row: row(3, "3.00", "gone")}, {Row: row(4, "bad", "misfit")}})
		},
		func() error { return f.TableLoaded(ctx, "s", "t", 4) },
		func() error {
			return f.Rows(ctx, "s", "t", []Change{{Op: "INSERT", Row: row(5, "5.00", "live"), Pos: contract.Pos{103}}})
		},
		func() error { return f.Save(ctx, map[string]int{"at": 103}, contract.Pos{103}) },
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}
	<-ctx.Done()
	return nil
}

// Needs a Redis that may be emptied: CONNECT_TEST_REDIS=redis://localhost:6379/9
func TestSourceToDestination(t *testing.T) {
	at := os.Getenv("CONNECT_TEST_REDIS")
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
	mem := &memory{rows: map[string]Row{}, fail: 1}
	RegisterSource("scripted", func(context.Context, Settings) (Source, error) { return scripted{}, nil })
	RegisterDestination("memory", func(context.Context, Settings) (Destination, error) { return mem, nil })

	var mu sync.Mutex
	var state json.RawMessage
	var loaded, alerts []string
	var schema map[string]any
	plane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		say := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		switch path := strings.TrimPrefix(r.URL.Path, "/api/v1/internal"); {
		case path == "/connect/sources":
			a := map[string]any{"source_id": "src", "connector_type": "scripted", "epoch": 1, "tables": []any{map[string]any{"schema": "s", "name": "t",
				"routes": []any{map[string]any{"connection_id": "c", "dest_connector_type": "memory", "dest_schema": "d", "dest_table": "t", "transform_steps": []any{}}}}}}
			if state != nil {
				a["state"] = state
			}
			say([]any{a})
		case strings.HasSuffix(path, "/state"):
			state = marshal(in["state"])
			w.WriteHeader(http.StatusNoContent)
		case path == "/table-schemas":
			schema = in
			say(map[string]any{"schema_id": 7})
		case path == "/table-schemas/7":
			say(schema)
		case path == "/connect/destinations/c":
			say(map[string]any{"connector_type": "memory", "settings": map[string]any{}})
		case strings.HasSuffix(path, "/first-load"):
			loaded = append(loaded, fmt.Sprint(in["tables"]))
			say(map[string]any{})
		case path == "/privacy/suppressed":
			say(map[string]any{"valid_for_seconds": 150, "tables": map[string]any{}})
		case path == "/lake/alerts":
			alerts = append(alerts, fmt.Sprint(in["alert_type"]))
			w.WriteHeader(http.StatusNoContent)
		default:
			say(map[string]any{})
		}
	}))
	defer plane.Close()
	client := cp.New(plane.URL, "x")
	go (&Reader{CP: client, Redis: rdb, Every: 100 * time.Millisecond}).Run(ctx)
	go (&Writer{CP: client, Redis: rdb, Every: 100 * time.Millisecond, Batch: 100, Wait: 50 * time.Millisecond}).Run(ctx)

	want := "[1]=1.00 a|[2]=2.50 new|[4]=<nil> misfit|[5]=5.00 live|"
	got := ""
	for range 150 {
		time.Sleep(100 * time.Millisecond)
		mem.mu.Lock()
		got = ""
		for _, id := range []int{1, 2, 3, 4, 5} {
			if r, ok := mem.rows[fmt.Sprintf("[%d]", id)]; ok {
				got += fmt.Sprintf("[%d]=%v %v|", id, r.Values[1], r.Values[2])
			}
		}
		mem.mu.Unlock()
		if got == want {
			break
		}
	}
	mem.mu.Lock()
	for key, pos := range map[string]contract.Pos{"[1]": {100}, "[2]": {101}, "[5]": {103}} {
		if r := mem.rows[key]; r.Pos != pos || r.Epoch != 1 {
			t.Errorf("%s has epoch %d and position %v, want 1 and %v", key, r.Epoch, r.Pos, pos)
		}
	}
	mem.mu.Unlock()
	mu.Lock()
	defer mu.Unlock()
	if got != want {
		t.Fatalf("got  %s\nwant %s\nalerts %v", got, want, alerts)
	}
	if len(loaded) != 1 || !strings.Contains(strings.Join(alerts, ","), "sink_misfit") {
		t.Fatalf("load reports %v, alerts %v", loaded, alerts)
	}
	if n := rdb.Exists(ctx, "fusion:connect:guard:c").Val(); n != 0 {
		t.Fatal("the load guard is still open")
	}
	if p := rdb.XPending(ctx, streamPrefix()+"c", group).Val(); p.Count != 0 {
		t.Fatalf("%d messages were not acknowledged", p.Count)
	}
}

func TestFailedOpenGivesNoDestination(t *testing.T) {
	RegisterDestination("broken", func(context.Context, Settings) (Destination, error) {
		var none *memory
		return none, fmt.Errorf("no route")
	})
	if d, err := openDestination(context.Background(), "broken", nil); d != nil || err == nil {
		t.Fatalf("got %v, %v", d, err)
	}
}
