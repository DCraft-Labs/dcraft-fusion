package sqlserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
)

// state is what a restart needs.
type state struct {
	At     lsn                  `json:"at"` // every change up to here was sent
	Tables map[string]*progress `json:"tables"`
}

type progress struct {
	Object   int64             `json:"object"`   // a table that was dropped and created again has another one
	Instance int64             `json:"instance"` // the capture instance that is being read
	Types    map[string]string `json:"types"`    // the columns that were copied, to notice new ones
	Keys     []string          `json:"keys"`
	Begin    lsn               `json:"begin"` // position before the first load
	Phase    string            `json:"phase,omitempty"`
	Again    bool              `json:"again,omitempty"` // read all rows again after the first load
	After    []string          `json:"after,omitempty"` // key of the last row that was read
	Rows     int64             `json:"rows,omitempty"`
}

const (
	loading = "load"  // the first load is running
	again   = "again" // all rows are read again, because a column was added
)

type reader struct {
	*source
	f      *connect.Feed
	st     state
	order  []string // the tables of the feed
	wanted map[string]connect.Wanted
	known  map[string]*table
	looks  map[string]string
	extra  uint64 // rows sent right after position extraAt
	at     lsn
	moved  time.Time // when SQL Server last captured something
	seen   lsn
	saved  time.Time
	span   int // transactions of the next window
}

func (s *source) Read(ctx context.Context, f *connect.Feed) error {
	r := &reader{source: s, f: f, wanted: map[string]connect.Wanted{}, known: map[string]*table{}, looks: map[string]string{}, moved: time.Now(), span: firstTx}
	found, err := f.State(&r.st)
	if err != nil {
		return err
	}
	for _, w := range f.Tables() {
		k := tableKey(w.Schema, w.Name)
		r.order, r.wanted[k] = append(r.order, k), w
	}
	if !found {
		if r.st.At, _, err = s.newest(ctx); err != nil {
			return err
		}
	}
	if r.st.Tables == nil {
		r.st.Tables = map[string]*progress{}
	}
	for k := range r.st.Tables {
		if _, ok := r.wanted[k]; !ok {
			delete(r.st.Tables, k) // when it comes back, its changes were not followed in between
		}
	}
	for k, p := range r.st.Tables {
		p.settle(r.wanted[k].Loaded, r.st.At)
	}
	// Saved before the first row: another start position later would hide deletes in between.
	if err := r.save(ctx); err != nil {
		return err
	}
	for ctx.Err() == nil {
		followed, err := r.follow(ctx)
		if err != nil {
			return err
		}
		loaded, err := r.load(ctx)
		if err != nil {
			return err
		}
		if followed || loaded || time.Since(r.saved) > 10*time.Second {
			if err := r.save(ctx); err != nil {
				return err
			}
		}
		if !followed && !loaded {
			select {
			case <-ctx.Done():
			case <-time.After(s.poll):
			}
		}
	}
	return ctx.Err()
}

// settle compares what was saved with what the base knows about the first load.
func (p *progress) settle(loaded bool, at lsn) {
	switch {
	case loaded && p.Phase == loading:
		p.finish() // it had finished, only this was not saved any more
	case !loaded && p.Phase != loading:
		// Another connection wants the table too. Its first load begins here.
		p.Again = p.Again || p.Phase == again
		p.Phase, p.Begin, p.After, p.Rows = loading, at, nil, 0
	}
}

// finish ends a pass over all rows of the table.
func (p *progress) finish() {
	p.Phase, p.After, p.Rows = "", nil, 0
	if p.Again {
		p.Phase, p.Again = again, false
	}
}

func (r *reader) save(ctx context.Context) error {
	r.saved = time.Now()
	if err := r.f.Save(ctx, r.st, r.st.At.safe()); err != nil {
		return err
	}
	r.tell(ctx)
	return nil
}

// refresh describes the tables that are new or changed since the last look.
func (r *reader) refresh(ctx context.Context) error {
	look, ids, err := r.glance(ctx)
	if err != nil {
		return err
	}
	for _, k := range r.order {
		id, ok := ids[k]
		if !ok {
			w := r.wanted[k]
			if r.st.Tables[k] != nil {
				return connect.Lost(fmt.Errorf("change data capture was switched off for %s.%s, or the table was dropped. Changes since then are missing. Enable it again and load this source again", w.Schema, w.Name))
			}
			return connect.Fatal(fmt.Errorf("%s.%s is not captured, or the login may not see it. A db_owner runs: EXEC sys.sp_cdc_enable_table @source_schema = N'%s', @source_name = N'%s', @role_name = NULL, @supports_net_changes = 0", w.Schema, w.Name, w.Schema, w.Name))
		}
		if r.known[k] != nil && r.looks[k] == look[id] {
			continue
		}
		all, err := r.tables(ctx, id)
		if err != nil {
			return err
		}
		if all[id] == nil {
			return fmt.Errorf("the table %s changed while it was looked at", r.wanted[k].Name)
		}
		if p := r.st.Tables[k]; p != nil && p.Object != id {
			return connect.Lost(fmt.Errorf("%s was dropped and created again. Load this source again", all[id]))
		}
		r.known[k], r.looks[k] = all[id], look[id]
		if p := r.st.Tables[k]; p != nil {
			if err := r.announce(ctx, k); err != nil {
				return err
			}
		}
	}
	return nil
}

// announce tells the base the present columns. Rows are read again when a column is new or has
// another type, because SQL Server records neither for the rows that are there already.
func (r *reader) announce(ctx context.Context, k string) error {
	t, p := r.known[k], r.st.Tables[k]
	in := t.instance(p.Instance)
	if in == nil {
		return nil // follow decides which one takes over
	}
	if err := t.usable(in); err != nil {
		return err
	}
	if p.Keys != nil && !slices.Equal(p.Keys, t.keys) {
		return connect.Lost(fmt.Errorf("the key of %s changed. Load this source again", t))
	}
	if err := r.wanted[k].OnlyOwnKeys(t.keys); err != nil {
		return err
	}
	p.Keys = t.keys
	shape, err := t.describe(in)
	if err != nil {
		return err
	}
	types, fresh := map[string]string{}, false
	for _, c := range shape.Columns {
		types[c.Name] = c.Type
		fresh = fresh || p.Types != nil && p.Types[c.Name] != c.Type
	}
	if _, missing := t.copied(in); len(missing) > 0 {
		r.f.Warn(ctx, t.schema, t.name, fmt.Sprintf("These columns are not captured, so they are not copied: %s. To copy them, enable a second capture instance with sys.sp_cdc_enable_table and another @capture_instance.", strings.Join(missing, ", ")))
	}
	r.f.ColumnIDs(ctx, t.schema, t.name, t.ids())
	if err := r.f.Schema(ctx, shape); err != nil {
		return err
	}
	if p.Types = types; fresh && p.Phase == "" {
		p.Phase, p.After, p.Rows = again, nil, 0
		slog.Info("the columns changed, all rows are read again", "table", t.String())
	} else if fresh && p.Phase == loading {
		p.Again = true // a loaded row does not replace one that has changed since the load began
	} else if fresh {
		p.After, p.Rows = nil, 0
	}
	return nil
}

func (t *table) ids() map[string]int64 {
	out := map[string]int64{}
	for _, c := range t.columns {
		out[c.name] = c.id
	}
	return out
}

func (t *table) instance(id int64) *instance {
	for i := range t.instances {
		if t.instances[i].id == id {
			return &t.instances[i]
		}
	}
	return nil
}

// start begins with a table once SQL Server captures it from a position that was reached.
func (r *reader) start(ctx context.Context, k string) error {
	t, w := r.known[k], r.wanted[k]
	in, _ := t.covering(r.st.At.next())
	if in == nil {
		return nil // enabled a moment ago: the position gets there with the next changes
	}
	p := &progress{Object: t.id, Instance: in.id, Begin: r.st.At, Phase: loading}
	if w.Loaded {
		// It was copied before, then left out for a while. Its changes in between are gone.
		p.Phase = again
	}
	r.st.Tables[k] = p
	return r.announce(ctx, k)
}

// follow sends the changes of the next transactions. It returns false when there are none.
func (r *reader) follow(ctx context.Context) (bool, error) {
	newest, quiet, err := r.newest(ctx) // read first: instances that are new after it start later
	if err != nil {
		return false, err
	}
	if newest != r.seen {
		r.seen, r.moved = newest, time.Now()
	} else if !r.azure && quiet > quietFor && time.Since(r.moved) > 10*time.Minute {
		return false, r.stopped(quiet)
	}
	if newest.compare(r.st.At) < 0 {
		return false, connect.Lost(errors.New("the database is older than what was already read. It was probably restored from a backup. Load this source again"))
	}
	if err := r.refresh(ctx); err != nil {
		return false, err
	}
	begun := false
	for _, k := range r.order {
		if r.st.Tables[k] == nil {
			if err := r.start(ctx, k); err != nil {
				return false, err
			}
			begun = begun || r.st.Tables[k] != nil
		}
	}
	if begun {
		if err := r.save(ctx); err != nil {
			return false, err
		}
	}
	if newest == r.st.At {
		return false, nil
	}
	from := r.st.At.next()
	to, err := r.window(ctx, from, newest)
	if err != nil {
		return false, err
	}
	reading := map[string]*instance{}
	for _, k := range r.order {
		p := r.st.Tables[k]
		if p == nil {
			continue
		}
		in, until := r.known[k].covering(from)
		if in == nil {
			return false, r.lost(k)
		}
		if until != (lsn{}) && until.compare(to) <= 0 {
			to = until.before()
		}
		if in.id != p.Instance {
			p.Instance = in.id
			if err := r.announce(ctx, k); err != nil {
				return false, err
			}
		}
		reading[k] = in
	}
	if err := r.switched(ctx, from); err != nil {
		return false, err
	}
	times, err := r.times(ctx, from, to)
	if err != nil {
		return false, err
	}
	rows := 0
	for _, k := range r.order {
		if in := reading[k]; in != nil {
			n, err := r.changes(ctx, k, in, from, to, times)
			if err != nil {
				return false, err
			}
			rows += n
		}
	}
	// The clean-up job moves the start before it removes changes. If it did not pass this
	// window, nothing was removed while it was read.
	starts, err := r.starts(ctx)
	if err != nil {
		return false, err
	}
	for k, in := range reading {
		if start, ok := starts[in.id]; !ok || start.compare(from) > 0 {
			return false, r.lost(k)
		}
	}
	r.st.At, r.span = to, nextSpan(r.span, rows)
	return true, nil
}
