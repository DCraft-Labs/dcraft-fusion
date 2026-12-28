// Package apptest is a destination in memory, for tests of the app sources.
package apptest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
)

// Feed keeps what a destination would hold. It survives a restart of the source.
type Feed struct {
	over  chan struct{} // closed when the source that Start began has ended, with this error
	ended error

	t      *testing.T
	mu     sync.Mutex
	tables []connect.Wanted
	keys   map[string][]string
	rows   map[string]map[string]map[string]any
	ops    []string
	state  []byte
	safe   contract.Pos
	last   contract.Pos
}

func New(t *testing.T, schema string, tables ...string) *Feed {
	f := &Feed{t: t, keys: map[string][]string{}, rows: map[string]map[string]map[string]any{}}
	for _, name := range tables {
		f.tables = append(f.tables, connect.Wanted{Schema: schema, Name: name})
	}
	return f
}

// Add plays that a connection now wants one more table.
func (f *Feed) Add(schema, table string) {
	f.tables = append(f.tables, connect.Wanted{Schema: schema, Name: table})
}

// Local lets the guarded client reach test servers.
func Local(t *testing.T) { t.Setenv("CONNECT_ALLOWED_INTERNAL_HOSTS", "127.0.0.1") }

// Run reads until the condition holds, then stops the source like a shutdown does.
func (f *Feed) Run(read func(context.Context) error, until func() bool) {
	f.t.Helper()
	stop := f.Start(read)
	defer stop()
	f.Until(until)
}

// Start lets a source run until stop is called.
func (f *Feed) Start(read func(context.Context) error) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	over := make(chan struct{})
	f.over = over
	go func() { f.ended = read(ctx); close(over) }()
	return func() { cancel(); <-over }
}

// Until waits for something while the source runs.
func (f *Feed) Until(until func() bool) {
	f.t.Helper()
	for end := time.Now().Add(8 * time.Second); !until(); time.Sleep(5 * time.Millisecond) {
		select {
		case <-f.over:
			f.t.Fatalf("the source stopped: %v\n%s", f.ended, f.Dump())
		default:
		}
		if time.Now().After(end) {
			f.t.Fatalf("it did not happen in time\n%s", f.Dump())
		}
	}
}

// Row returns a row, or nil.
func (f *Feed) Row(table string, key ...string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rows[table][fmt.Sprint(key)]
}

// Ops lists what arrived, in order: "files DELETE [a]".
func (f *Feed) Ops() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ops...)
}

func (f *Feed) Len(table string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.rows[table])
}

func (f *Feed) Dump() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, _ := json.MarshalIndent(f.rows, "", " ")
	return string(raw)
}

// Sees says whether the person may read the item, exactly as a consumer has to decide it.
func (f *Feed) Sees(mail, table, id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	may := f.rows["access"][fmt.Sprint([]string{table, id})]
	for _, p := range f.rows["principals"] {
		if p["kind"] == "person" && p["email"] == mail && may != nil {
			return overlap(p["matches"], may["readers"]) && overlap(p["matches"], may["limited_to"])
		}
	}
	return false
}

func overlap(a, b any) bool {
	have := map[any]bool{}
	x, _ := a.([]any)
	y, _ := b.([]any)
	for _, v := range x {
		have[v] = true
	}
	for _, v := range y {
		if have[v] {
			return true
		}
	}
	return false
}

// Edit changes the stored state between two runs, to play an old one.
func (f *Feed) Edit(change func(string) string) { f.state = []byte(change(string(f.state))) }

func (f *Feed) State(v any) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.state == nil {
		return false, nil
	}
	return true, json.Unmarshal(f.state, v)
}

func (f *Feed) Safe() contract.Pos { return f.safe }

func (f *Feed) Tables() []connect.Wanted {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]connect.Wanted(nil), f.tables...)
}
func (f *Feed) Progress(context.Context, string, string, int64, int64) {}

func (f *Feed) Schema(_ context.Context, t connect.Table) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys[t.Name] = t.Keys
	return nil
}

func (f *Feed) Load(ctx context.Context, schema, name string, at contract.Pos, rows []connect.Change) error {
	for _, w := range f.Tables() {
		if w.Name == name && w.Loaded {
			return nil
		}
	}
	return f.put(name, rows)
}

func (f *Feed) Rows(ctx context.Context, schema, name string, rows []connect.Change) error {
	for _, c := range rows {
		if c.Pos.Compare(f.safe) < 0 {
			f.t.Errorf("%s: a change went back to %v, before %v", name, c.Pos, f.safe)
		}
	}
	return f.put(name, rows)
}

func (f *Feed) put(name string, rows []connect.Change) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.keys[name] == nil {
		return fmt.Errorf("rows of %s came before its columns", name)
	}
	if f.rows[name] == nil {
		f.rows[name] = map[string]map[string]any{}
	}
	for _, c := range rows {
		from := c.Row
		if c.Op == "DELETE" {
			from = c.Key
		}
		var key []string
		for _, k := range f.keys[name] {
			if from[k] == nil {
				return fmt.Errorf("a row of %s has no key", name)
			}
			key = append(key, fmt.Sprint(from[k]))
		}
		f.ops = append(f.ops, fmt.Sprint(name, " ", c.Op, " ", key))
		if c.Op == "DELETE" {
			delete(f.rows[name], fmt.Sprint(key))
			continue
		}
		raw, err := json.Marshal(c.Row)
		if err != nil {
			return err
		}
		var row map[string]any
		if err := json.Unmarshal(raw, &row); err != nil {
			return err
		}
		f.rows[name][fmt.Sprint(key)] = row
	}
	return nil
}

func (f *Feed) TableLoaded(_ context.Context, _, name string, _ int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.tables {
		if f.tables[i].Name == name {
			f.tables[i].Loaded = true
		}
	}
	return nil
}

func (f *Feed) Truncated(_ context.Context, _, name string, _ contract.Pos) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[name] = nil
	f.ops = append(f.ops, name+" TRUNCATE")
	return nil
}

func (f *Feed) Save(_ context.Context, state any, safe contract.Pos) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if safe.Compare(f.safe) < 0 {
		f.t.Errorf("the safe position went back from %v to %v", f.safe, safe)
	}
	f.state, f.safe = raw, safe
	return nil
}

// JSON answers a request of a source.
func JSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// M is short for a JSON object.
type M = map[string]any
