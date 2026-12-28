package connect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
)

// Limits of one message. The lake writer reads several at a time, so they stay small.
const (
	maxEvents = 1000
	maxBytes  = 4 << 20
	maxQueued = 5000
	// maxTogether messages go to Redis in one trip.
	maxTogether = 8
)

// assignment is one source as the control plane hands it out.
type assignment struct {
	SourceID  string          `json:"source_id"`
	Kind      string          `json:"connector_type"`
	Settings  Settings        `json:"settings"`
	Tables    []assigned      `json:"tables"`
	Reload    string          `json:"reload"`
	Decided   string          `json:"decided"`       // changes when somebody decided about a change of a table, see held
	PagePause int64           `json:"page_pause_ms"` // how gently to load, see pause
	SlowPage  *int64          `json:"slow_page_ms"`
	Once      bool            `json:"once"` // nobody follows the changes, see settle
	State     json.RawMessage `json:"state"`
	Epoch     uint64          `json:"epoch"`
}

type assigned struct {
	Schema string   `json:"schema"`
	Name   string   `json:"name"`
	Keys   []string `json:"keys"`
	Cursor string   `json:"cursor_field"`
	Routes []route  `json:"routes"`
}

type route struct {
	ConnectionID string            `json:"connection_id"`
	DestKind     string            `json:"dest_connector_type"`
	DestSchema   string            `json:"dest_schema"`
	DestTable    string            `json:"dest_table"`
	Keys         []string          `json:"primary_keys"`
	Steps        []json.RawMessage `json:"transform_steps"`
	Choice       *choice           `json:"column_choice"` // nil: every column
	Reload       string            `json:"reload"`        // the last reload asked for on this table alone
}

// Wanted is a table that some connection copies.
type Wanted struct {
	Schema, Name string
	Cursor       string   // the column a person chose to follow changes by, if any
	Keys         []string // the key columns chosen in the connections. A Change needs a value for each, also a DELETE. Empty: those of the table
	Loaded       bool     // its first load has finished. A load that was saved halfway is void then: forget it before the next Save
}

// Feed takes the rows of one source and brings them to every connection that wants them.
// Its methods must not be called at the same time.
type Feed struct {
	cp      *cp.Client
	rdb     *redis.Client
	a       assignment
	saved   saved
	schemas map[string]int64 // connection and table to schema_id
	columns map[string]Table
	begun   map[string]bool // connection and table that were told, in this run, that a load began
	late    map[string]bool // connection and table that joined while others were loading, see settle
	warned  map[string]bool
	restart bool   // Read must begin again, for connections that were late
	stop    func() // ends Read
	alive   func() // called when something was delivered
	beat    time.Time
	logTold time.Time
	shown   map[string]time.Time // when people were told how far the load of a table is
	asked   time.Time            // when the source was asked for the next page of a load; zero when something else came between
	mu      sync.Mutex
	sample  *sample // set: only look at rows, see sample.go
}

func newFeed(c *cp.Client, rdb *redis.Client, a assignment, alive func()) (*Feed, error) {
	f := &Feed{cp: c, rdb: rdb, a: a, schemas: map[string]int64{}, columns: map[string]Table{}, begun: map[string]bool{}, late: map[string]bool{}, warned: map[string]bool{}, shown: map[string]time.Time{}, stop: func() {}, alive: alive}
	if len(a.State) > 0 {
		if err := json.Unmarshal(a.State, &f.saved); err != nil {
			return nil, Fatal(fmt.Errorf("the saved position cannot be read: %w", err))
		}
	}
	f.settle()
	return f, nil
}

// State fills v with what Save stored last. It returns false for a new or reloaded source.
func (f *Feed) State(v any) (bool, error) {
	if len(f.saved.Source) == 0 {
		return false, nil
	}
	if err := json.Unmarshal(f.saved.Source, v); err != nil {
		return false, Lost(fmt.Errorf("the saved position cannot be read: %w. Load this source again", err))
	}
	return true, nil
}

// Safe is the position up to which everything was delivered before the last stop.
func (f *Feed) Safe() contract.Pos { return f.saved.Safe }

// Tables lists what to read. A change to this list restarts Read.
func (f *Feed) Tables() []Wanted {
	out := make([]Wanted, len(f.a.Tables))
	for i, t := range f.a.Tables {
		out[i] = Wanted{Schema: t.Schema, Name: t.Name, Cursor: t.Cursor, Keys: chosenKeys(t), Loaded: f.isLoaded(t)}
	}
	return out
}

func tableKey(schema, name string) string { return schema + "\x1f" + name }

// chosenKeys are all key columns that some connection needs.
func chosenKeys(t assigned) []string {
	var out []string
	for _, r := range t.Routes {
		for _, k := range keysOf(t, r, Table{}) {
			if !slices.Contains(out, k) {
				out = append(out, k)
			}
		}
	}
	return out
}

func (f *Feed) find(schema, name string) (assigned, error) {
	for _, t := range f.a.Tables {
		if t.Schema == schema && t.Name == name {
			return t, nil
		}
	}
	return assigned{}, fmt.Errorf("table %s.%s is not part of any connection", schema, name)
}

// Schema tells the columns of a table. Call it before its first rows and whenever they change.
func (f *Feed) Schema(ctx context.Context, t Table) error {
	want, err := f.find(t.Schema, t.Name)
	if err != nil {
		return err
	}
	if len(t.Columns) == 0 {
		return Fatal(fmt.Errorf("%s.%s has no columns", t.Schema, t.Name))
	}
	if f.sample != nil {
		f.sample.table = t
		if f.sample.whole != nil {
			f.sample.whole.columns(t)
		}
		return nil
	}
	f.columns[tableKey(t.Schema, t.Name)] = t
	for _, r := range want.Routes {
		keys := keysOf(want, r, t)
		if len(keys) == 0 {
			return Fatal(fmt.Errorf("%s.%s has no key. Choose key columns in the connection", t.Schema, t.Name))
		}
		if told := "keys " + loadedKey(want, r); !sameNames(keys, t.Keys) && !f.warned[told] {
			f.warned[told] = true
			f.tell(ctx, r.ConnectionID, "Check the key columns of "+t.Schema+"."+t.Name, otherKeys(keys, t.Keys))
		}
		columns, err := r.Choice.columns(t, keys)
		if err != nil {
			return err
		}
		in := map[string]any{"connection_id": r.ConnectionID, "source_schema": t.Schema, "source_table": t.Name,
			"columns": columns, "primary_keys": keys}
		var out struct {
			ID int64 `json:"schema_id"`
		}
		if code, err := f.cp.Do(ctx, http.MethodPost, "/table-schemas", nil, in, &out); err != nil {
			return held(code, err)
		}
		k := loadedKey(want, r)
		before, known := f.schemas[k]
		if f.schemas[k] = out.ID; known && before != out.ID {
			if err := f.send(ctx, r, f.message(contract.TypeSchemaChange, want, r)); err != nil {
				return err
			}
		}
	}
	return nil
}

// sameNames also says yes when the source named no key.
func sameNames(chosen, own []string) bool {
	return len(own) == 0 || len(chosen) == len(own) && !slices.ContainsFunc(chosen, func(k string) bool { return !slices.Contains(own, k) })
}

func otherKeys(chosen, own []string) string {
	return fmt.Sprintf("The connection tells rows apart by %s, but this source does it by %s. A row that is deleted or replaced at the source can therefore stay "+
		"at the destination, or rows can overwrite each other. Choose the source's own key columns in the connection, unless this is what you want.",
		strings.Join(chosen, ", "), strings.Join(own, ", "))
}

func keysOf(t assigned, r route, live Table) []string {
	for _, keys := range [][]string{r.Keys, t.Keys, live.Keys} {
		if len(keys) > 0 {
			return keys
		}
	}
	return nil
}

// Load sends rows of a first load. at is the position read before the load began, so that every
// live change wins over it. Rows go only to connections that have not loaded the table yet.
func (f *Feed) Load(ctx context.Context, schema, name string, at contract.Pos, rows []Change) error {
	for i := range rows {
		rows[i].Op, rows[i].Pos = "INSERT", at
	}
	var took time.Duration
	if !f.asked.IsZero() {
		took = time.Since(f.asked)
	}
	if err := f.rows(ctx, schema, name, true, rows); err != nil {
		return err
	}
	f.Rest(ctx, took)
	f.asked = time.Now()
	return nil
}

// Rows sends live changes, in source order. It returns once Redis has stored them.
func (f *Feed) Rows(ctx context.Context, schema, name string, rows []Change) error {
	f.asked = time.Time{}
	return f.rows(ctx, schema, name, false, rows)
}

func (f *Feed) rows(ctx context.Context, schema, name string, load bool, rows []Change) error {
	t, err := f.find(schema, name)
	if err != nil || len(rows) == 0 {
		return err
	}
	if f.sample != nil {
		return f.sample.add(load, rows)
	}
	live, ok := f.columns[tableKey(schema, name)]
	if !ok {
		return fmt.Errorf("rows of %s.%s were sent before its columns", schema, name)
	}
	for _, r := range t.Routes {
		if k := loadedKey(t, r); load && (f.saved.Loaded[k] || f.late[k]) {
			continue
		}
		// Also before live changes: one that comes before the first loaded row must win over it.
		if err := f.begin(ctx, t, r); err != nil {
			return err
		}
		keys := keysOf(t, r, live)
		msg, size := f.message(contract.TypeRows, t, r), 0
		msg.Snapshot, msg.PrimaryKeys = load, keys
		events, err := eventsOf(rows, keys, r.Choice)
		if err != nil {
			return fmt.Errorf("%s.%s: %w", schema, name, err)
		}
		var together []contract.Message // they go to Redis in one trip
		bytes := 0
		for _, e := range events {
			if len(msg.Events) > 0 && (len(msg.Events) == maxEvents || size+len(e.After) > maxBytes) {
				if together, bytes = append(together, msg), bytes+size; len(together) == maxTogether || bytes > maxBytes {
					if err := f.send(ctx, r, together...); err != nil {
						return err
					}
					together, bytes = nil, 0
				}
				msg.Events, size = nil, 0
			}
			msg.Events = append(msg.Events, e)
			size += len(e.After) + len(e.PK)
		}
		if err := f.send(ctx, r, append(together, msg)...); err != nil {
			return err
		}
	}
	return nil
}

func eventOf(c Change, keys []string, chosen *choice) (contract.Event, error) {
	pk := make(map[string]any, len(keys))
	for _, k := range keys {
		v, ok := c.Key[k]
		if !ok || v == nil {
			v = c.Row[k]
		}
		if v == nil {
			return contract.Event{}, fmt.Errorf("a row has no value in the key column %s", k)
		}
		pk[k] = v
	}
	e := contract.Event{Op: c.Op, PK: marshal(pk), Pos: c.Pos, TS: c.TS}
	switch c.Op {
	case "DELETE":
	case "INSERT", "UPDATE":
		if c.Row == nil {
			return e, errors.New("a change has no row")
		}
		e.After = marshal(chosen.row(c.Row))
	default:
		return e, fmt.Errorf("unknown operation %q", c.Op)
	}
	return e, nil
}

// Truncated says that the table was emptied at the source at this position. Call Schema first.
func (f *Feed) Truncated(ctx context.Context, schema, name string, at contract.Pos) error {
	t, err := f.find(schema, name)
	if err != nil || f.sample != nil {
		return err
	}
	for _, r := range t.Routes {
		msg := f.message(contract.TypeTruncate, t, r)
		msg.SafePos, msg.PrimaryKeys = at, keysOf(t, r, f.columns[tableKey(schema, name)])
		if err := f.send(ctx, r, msg); err != nil {
			return err
		}
	}
	return nil
}

// Save stores where to go on after a restart. Call it only for what was sent before: everything
// up to safe must have been given to Load or Rows. Confirm to the source after it returns.
func (f *Feed) Save(ctx context.Context, state any, safe contract.Pos) error {
	if safe.Compare(f.saved.Safe) < 0 {
		return fmt.Errorf("the position went back from %v to %v", f.saved.Safe, safe)
	}
	f.asked = time.Time{}
	f.saved.Safe, f.saved.Source = safe, marshal(state)
	if f.sample != nil {
		return nil
	}
	late := f.noteLoads()
	if err := f.closeLoads(ctx); err != nil {
		return err
	}
	if err := f.store(ctx); err != nil {
		return err
	}
	if late {
		f.restart = true
		f.stop()
		return nil
	}
	if time.Since(f.beat) < 10*time.Second {
		return nil
	}
	f.beat = time.Now()
	told := map[string]bool{}
	for _, t := range f.a.Tables {
		for _, r := range t.Routes {
			if !told[r.ConnectionID] {
				told[r.ConnectionID] = true
				if err := f.send(ctx, r, f.message(contract.TypeHeartbeat, assigned{}, route{ConnectionID: r.ConnectionID})); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (f *Feed) store(ctx context.Context) error {
	_, err := f.cp.Do(ctx, http.MethodPut, "/connect/sources/"+f.a.SourceID+"/state", nil,
		map[string]any{"state": f.saved, "epoch": f.a.Epoch}, nil)
	return err
}

// Warn tells people about something that does not stop the source, once per start. Nothing from
// rows may be in text.
func (f *Feed) Warn(ctx context.Context, schema, name, text string) {
	t, err := f.find(schema, name)
	if err != nil || f.sample != nil || f.warned[tableKey(schema, name)+text] {
		return
	}
	f.warned[tableKey(schema, name)+text] = true
	for _, r := range t.Routes {
		f.tell(ctx, r.ConnectionID, "Check "+schema+"."+name+" at the source", text)
	}
}

func (f *Feed) tell(ctx context.Context, conn, title, text string) {
	in := map[string]any{"connection_id": conn, "alert_type": "connect_source_warning", "severity": "warning",
		"title": cut(title, 500), "message": cut(text, 2000)}
	if _, err := f.cp.Do(ctx, http.MethodPost, "/lake/alerts", nil, in, nil); err != nil {
		slog.Error("a warning was not delivered", "source", f.a.SourceID, "warning", text, "err", err)
	}
}

func (f *Feed) message(kind string, t assigned, r route) contract.Message {
	return contract.Message{Format: 2, Type: kind, ConnectionID: r.ConnectionID, SourceSchema: t.Schema, SourceTable: t.Name,
		DestSchema: r.DestSchema, DestTable: r.DestTable, PrimaryKeys: slices.Clone(r.Keys), SchemaID: f.schemas[loadedKey(t, r)],
		Epoch: f.a.Epoch, SafePos: f.saved.Safe, TransformSteps: r.Steps, Events: []contract.Event{}, TS: time.Now().UnixMilli()}
}
