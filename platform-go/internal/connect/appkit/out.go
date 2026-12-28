package appkit

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
)

// Feed is the part of connect.Feed that the sources use. Tests give their own.
type Feed interface {
	State(v any) (bool, error)
	Safe() contract.Pos
	Tables() []connect.Wanted
	Schema(ctx context.Context, t connect.Table) error
	Load(ctx context.Context, schema, name string, at contract.Pos, rows []connect.Change) error
	Rows(ctx context.Context, schema, name string, rows []connect.Change) error
	TableLoaded(ctx context.Context, schema, name string, rows int64) error
	Progress(ctx context.Context, schema, name string, rows, estimated int64)
	Truncated(ctx context.Context, schema, name string, at contract.Pos) error
	Save(ctx context.Context, state any, safe contract.Pos) error
}

const (
	fullRows  = 5000
	fullBytes = 3 << 20
)

// Out sends rows of several tables and gives them positions. During a first load only the
// tables that are not loaded yet get rows; afterwards every row is a live change.
type Out struct {
	Feed
	Schema string
	clock  connect.Clock
	pos    contract.Pos    // of the last row
	first  *contract.Pos   // during a first load: its position
	wanted map[string]bool // table to "is loaded"
	queue  map[string][]connect.Change
	bytes  int
	Sent   map[string]int64 // rows of the first load, for reports
}

func NewOut(f Feed, schema string) *Out {
	o := &Out{Feed: f, Schema: schema, clock: connect.Clock{Last: f.Safe()}, pos: f.Safe(),
		wanted: map[string]bool{}, queue: map[string][]connect.Change{}, Sent: map[string]int64{}}
	for _, t := range f.Tables() {
		o.wanted[t.Name] = t.Loaded
	}
	return o
}

// Unloaded lists the tables whose first load is not finished, in a fixed order.
func (o *Out) Unloaded() []string {
	var out []string
	for name, loaded := range o.wanted {
		if !loaded {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// Wants says whether rows of a table are of use now.
func (o *Out) Wants(table string) bool {
	loaded, ok := o.wanted[table]
	return ok && (o.first == nil || !loaded)
}

// Copied says whether any connection copies the table.
func (o *Out) Copied(table string) bool { _, ok := o.wanted[table]; return ok }

// Now starts a poll: the rows that follow are newer than everything before.
func (o *Out) Now() contract.Pos {
	o.first, o.pos = nil, o.clock.Next()
	return o.pos
}

// StartLoad begins or continues a first load. The zero position makes a new one. Read the
// source's own position before calling it.
func (o *Out) StartLoad(at contract.Pos) contract.Pos {
	if at == (contract.Pos{}) {
		at = o.clock.Next()
	}
	if at.Compare(o.clock.Last) > 0 {
		o.clock.Last = at
	}
	o.first = &at
	return at
}

// Aside does live work in the middle of a first load, which goes on afterwards. A live change
// is newer than every loaded row, also when the row is loaded later.
func (o *Out) Aside(ctx context.Context, work func() error) error {
	if o.first == nil {
		return work()
	}
	at := *o.first
	if err := o.Flush(ctx); err != nil {
		return err
	}
	o.Now()
	if err := work(); err != nil {
		return err
	}
	if err := o.Flush(ctx); err != nil {
		return err
	}
	o.first = &at
	return nil
}

// Put sends a whole row.
func (o *Out) Put(ctx context.Context, table string, row map[string]any) error {
	return o.add(ctx, table, connect.Change{Op: "UPDATE", Row: row})
}

// PutNew sends a row that was never sent before. Should it be there all the same, it is replaced: it is only that
// destinations can write new rows more quickly.
func (o *Out) PutNew(ctx context.Context, table string, row map[string]any) error {
	return o.add(ctx, table, connect.Change{Op: "INSERT", Row: row})
}

// Delete removes a row. During a first load there is nothing to remove.
func (o *Out) Delete(ctx context.Context, table string, key map[string]any) error {
	if o.first != nil {
		return nil
	}
	return o.add(ctx, table, connect.Change{Op: "DELETE", Key: key})
}

func (o *Out) add(ctx context.Context, table string, c connect.Change) error {
	if !o.Wants(table) {
		return nil
	}
	// The time of reading, never the time the source gives: a file that comes back from the bin
	// still has its old time, and would look older than its own delete.
	c.TS = time.Now().UnixMilli()
	if o.first == nil {
		o.pos[2]++
		c.Pos = o.pos
	} else {
		o.Sent[table]++
	}
	o.queue[table] = append(o.queue[table], c)
	for _, v := range c.Row {
		if s, ok := v.(string); ok {
			o.bytes += len(s)
		}
		o.bytes += 16
	}
	if o.bytes > fullBytes || len(o.queue[table]) >= fullRows {
		return o.Flush(ctx)
	}
	return nil
}

// Flush sends what is waiting. Rights go first, so that no content arrives before them.
func (o *Out) Flush(ctx context.Context) error {
	names := make([]string, 0, len(o.queue))
	for name := range o.queue {
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int { return rank(a) - rank(b) })
	for _, name := range names {
		rows := o.queue[name]
		if len(rows) == 0 {
			continue
		}
		var err error
		if o.first != nil {
			err = o.Feed.Load(ctx, o.Schema, name, *o.first, rows)
		} else {
			err = o.Feed.Rows(ctx, o.Schema, name, rows)
		}
		if err != nil {
			return err
		}
		o.queue[name] = nil
	}
	o.bytes = 0
	return nil
}

func rank(table string) int {
	switch table {
	case PrincipalsTable:
		return 0
	case AccessTable:
		return 1
	}
	return 2
}

// Save flushes and stores where to go on.
func (o *Out) Save(ctx context.Context, state any) error {
	if err := o.Flush(ctx); err != nil {
		return err
	}
	safe := o.pos
	if o.first != nil && o.first.Compare(safe) > 0 {
		safe = *o.first
	}
	return o.Feed.Save(ctx, state, safe)
}

// Loaded marks tables as loaded, and stores the state with the first of them.
func (o *Out) Loaded(ctx context.Context, state any, tables ...string) error {
	if err := o.Save(ctx, state); err != nil {
		return err
	}
	for _, t := range tables {
		if err := o.Feed.TableLoaded(ctx, o.Schema, t, o.Sent[t]); err != nil {
			return err
		}
		o.wanted[t] = true
	}
	return nil
}

// Empty removes all rows of tables at the destination. Used when changes were missed and all
// rows must be sent again.
func (o *Out) Empty(ctx context.Context, tables ...string) error {
	if err := o.Flush(ctx); err != nil {
		return err
	}
	at := o.Now()
	for _, t := range tables {
		if o.Copied(t) {
			if err := o.Feed.Truncated(ctx, o.Schema, t, at); err != nil {
				return err
			}
		}
	}
	o.Now()
	return nil
}

// JSONText writes a value as JSON text, or nil when there is none.
func JSONText(v any) any {
	raw, err := json.Marshal(v)
	if err != nil || v == nil || string(raw) == "null" {
		return nil
	}
	return string(raw)
}
