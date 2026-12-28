package files

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
)

const (
	batchRows  = 5000
	batchBytes = 4 << 20
	saveEvery  = 10 * time.Second
	atOnce     = 10_000 // files that are held in memory while a listing goes on
)

// state is what is saved. Positions are [run, file, row]: run goes up with every start, so that
// they never go back.
type state struct {
	Run    uint64               `json:"run"`
	Tables map[string]*tabState `json:"tables"`
}

type tabState struct {
	Keys    []string         `json:"keys,omitempty"`
	Columns []connect.Column `json:"columns,omitempty"`
	Index   *indexState      `json:"index,omitempty"`
	Load    *loading         `json:"load,omitempty"`
	Open    *opened          `json:"open,omitempty"`
}

// loading is a first load that is going on.
type loading struct {
	At    contract.Pos `json:"at"`
	Fresh bool         `json:"fresh"` // nobody has the table yet
	After mark         `json:"after"` // the last file that was sent
	Rows  int64        `json:"rows"`
}

type mark struct {
	Time int64  `json:"time,omitempty"` // only when files are read in the order of their times
	Name string `json:"name,omitempty"`
}

func (m mark) compare(n mark) int {
	return cmp.Or(cmp.Compare(m.Time, n.Time), cmp.Compare(m.Name, n.Name))
}

// opened is a file that is partly sent.
type opened struct {
	ID   uint64 `json:"id"`
	Ver  uint64 `json:"ver"`
	Row  int64  `json:"row"`
	Old  int64  `json:"old"` // rows that an earlier version of it had
	Load bool   `json:"load"`
}

type reader struct {
	*source
	f     *connect.Feed
	st    state
	pos   contract.Pos
	tabs  []*tab
	saved time.Time
	dirty bool
}

func (s *source) Read(ctx context.Context, f *connect.Feed) error {
	r := &reader{source: s, f: f}
	if _, err := f.State(&r.st); err != nil {
		return err
	}
	if r.st.Tables == nil {
		r.st.Tables = map[string]*tabState{}
	}
	r.st.Run++
	r.pos = contract.Pos{r.st.Run, 0, 0}
	loaded := map[*tab]bool{}
	for _, w := range f.Tables() {
		p, err := s.o.table(w.Name)
		if err != nil {
			return err
		}
		st := r.st.Tables[w.Name]
		if st == nil {
			st = &tabState{}
			r.st.Tables[w.Name] = st
		}
		if want := s.keysOf(w.Name); st.Keys != nil && !slices.Equal(st.Keys, want) {
			return connect.Lost(fmt.Errorf("the key fields of %s were changed. Load this source again", w.Name))
		}
		t := s.newTab(p, st)
		if t.idx, err = loadIndex(st.Index); err != nil {
			return connect.Fatal(err)
		}
		if loaded[t] = w.Loaded; w.Loaded {
			t.Load = nil // it had finished and that was not saved, or it is void
		}
		r.tabs = append(r.tabs, t)
	}
	if err := r.save(ctx); err != nil { // the new run must be stored before its positions are used
		return err
	}
	for _, t := range r.tabs {
		if t.Keys == nil {
			if err := s.describe(ctx, t); err != nil {
				return err
			}
		}
		if err := r.resolve(ctx, t); err != nil {
			return err
		}
	}
	for {
		started := time.Now()
		for _, t := range r.tabs {
			if !loaded[t] {
				if err := r.load(ctx, t); err != nil {
					return err
				}
				loaded[t] = true
			}
			if err := r.sync(ctx, t); err != nil {
				return err
			}
		}
		if err := r.save(ctx); err != nil { // also without changes: it shows that the source is alive
			return err
		}
		for time.Since(started) < s.o.every {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(min(time.Minute, s.o.every-time.Since(started))):
			}
			if err := r.save(ctx); err != nil {
				return err
			}
		}
	}
}

// resolve compares saved groups with the bucket. Only needed after a restart with many files.
func (r *reader) resolve(ctx context.Context, t *tab) error {
	if t.idx.old == nil {
		return nil
	}
	var all []listed
	err := r.each(ctx, t.p, func(o object) error {
		all = append(all, listed{id: idOf(o.Name), ver: versionOf(o), modified: o.Modified.UnixMilli()})
		return nil
	})
	if err != nil {
		return err
	}
	return t.idx.resolve(all)
}

// walk calls work for the files that pick chooses. Named keys can appear in several files, so
// all of them are sorted by time and the newest file wins. Otherwise the order does not matter,
// and only some files are held in memory.
func (r *reader) walk(ctx context.Context, t *tab, pick func(object) bool, work func(object) error) error {
	most, byTime := atOnce, false
	if !t.positional() {
		most, byTime = math.MaxInt, true
	}
	var held []object
	flush := func() error {
		if byTime {
			slices.SortFunc(held, func(a, b object) int {
				return cmp.Or(a.Modified.Compare(b.Modified), cmp.Compare(a.Name, b.Name))
			})
		}
		for _, o := range held {
			if err := work(o); err != nil {
				return r.inFile(o.Name, err)
			}
		}
		held = held[:0]
		return nil
	}
	err := r.each(ctx, t.p, func(o object) error {
		if !pick(o) {
			return nil
		}
		if held = append(held, o); len(held) >= most {
			return flush()
		}
		return nil
	})
	if err != nil {
		return err
	}
	return flush()
}

// load sends every file to the connections that do not have the table yet. A file that changes
// meanwhile, or arrives behind the place of the load, is found by sync afterwards.
func (r *reader) load(ctx context.Context, t *tab) error {
	if t.Load == nil {
		t.Load = &loading{At: r.pos, Fresh: len(t.idx.files) == 0}
	}
	at := func(o object) mark {
		if t.positional() {
			return mark{Name: o.Name}
		}
		return mark{Time: o.Modified.UnixNano(), Name: o.Name}
	}
	pick := func(o object) bool {
		if at(o).compare(t.Load.After) <= 0 {
			return false
		}
		known, ok := t.idx.files[idOf(o.Name)]
		if !ok {
			return t.Load.Fresh // otherwise it is new for every connection, so sync sends it
		}
		return known.ver == versionOf(o)
	}
	err := r.walk(ctx, t, pick, func(o object) error {
		id, ver := idOf(o.Name), versionOf(o)
		n, err := r.copy(ctx, t, o, 0, true)
		switch {
		case errors.Is(err, errChanged):
			if t.Load.Fresh {
				t.idx.files[id] = seen{rows: n} // sync reads it again
			}
		case err != nil:
			return err
		case t.Load.Fresh:
			t.idx.files[id] = seen{ver: ver, rows: n}
		}
		t.Load.After, t.Load.Rows = at(o), t.Load.Rows+n
		return r.finished(ctx, t)
	})
	if err != nil {
		return err
	}
	if err := r.save(ctx); err != nil {
		return err
	}
	if err := r.f.TableLoaded(ctx, tableSchema, t.p.name, t.Load.Rows); err != nil {
		return err
	}
	t.Load, r.dirty = nil, true
	return nil
}

// sync sends every file that is new or has another version than the one that was read.
func (r *reader) sync(ctx context.Context, t *tab) error {
	t.Load = nil // not empty when the load had finished, but that was not saved
	t.pass++
	pick := func(o object) bool {
		id := idOf(o.Name)
		known, ok := t.idx.files[id]
		if ok {
			known.pass, known.gone = t.pass, false
			t.idx.files[id] = known
		}
		return !ok || known.ver != versionOf(o)
	}
	err := r.walk(ctx, t, pick, func(o object) error {
		id, ver := idOf(o.Name), versionOf(o)
		old := t.idx.files[id].rows
		n, err := r.copy(ctx, t, o, old, false)
		if errors.Is(err, errChanged) {
			ver, n = 0, max(n, old) // read it again next time, and remember the rows to remove
		} else if err != nil {
			return err
		}
		t.idx.files[id] = seen{ver: ver, rows: n, pass: t.pass}
		return r.finished(ctx, t)
	})
	if err != nil {
		return err
	}
	for id, f := range t.idx.files { // the listing was complete
		if f.pass != t.pass && !f.gone {
			f.gone = true
			t.idx.files[id] = f
		}
	}
	return nil
}

func (r *reader) finished(ctx context.Context, t *tab) error {
	t.Open, r.dirty = nil, true
	return r.maybeSave(ctx, t)
}

// copy sends the rows of one file and returns how many it has. old is how many an earlier
// version had: rows after the last one are deleted when the key is file and row.
func (r *reader) copy(ctx context.Context, t *tab, o object, old int64, load bool) (n int64, err error) {
	id, ver := idOf(o.Name), versionOf(o)
	if p := t.Open; p != nil && p.ID == id && p.Load == load {
		if p.Ver == ver {
			n, old = p.Row, max(old, p.Old)
		} else {
			old = max(old, p.Old, p.Row) // its rows were sent from a version that is gone
		}
	}
	r.pos = contract.Pos{r.pos[0], r.pos[1] + 1, uint64(n)}
	c, err := r.openRows(ctx, t, o)
	if err != nil {
		return max(n, old), err
	}
	if c.close != nil {
		defer c.close()
	}
	if err := c.skip(n); err != nil {
		if err == io.EOF {
			err = errors.New("it ended earlier than before, although its version is the same")
		}
		return max(n, old), err
	}
	ts := o.Modified.UnixMilli()
	flush := func(rows []connect.Change) error {
		if len(rows) == 0 {
			return nil
		}
		if err := r.tell(ctx, t); err != nil {
			return err
		}
		if load {
			err = r.f.Load(ctx, tableSchema, t.p.name, t.Load.At, rows)
		} else {
			err = r.f.Rows(ctx, tableSchema, t.p.name, rows)
		}
		if err != nil {
			return err
		}
		t.Open, r.dirty = &opened{ID: id, Ver: ver, Row: n, Old: old, Load: load}, true
		return r.maybeSave(ctx, t)
	}
	err = c.batches(ctx, func(all []given, end error) error {
		rows := make([]connect.Change, 0, len(all))
		for _, g := range all {
			n++
			r.pos[2]++
			change, err := t.change(o.Name, n, g.row, g.raw, c.cols)
			if err != nil {
				return err
			}
			change.Pos, change.TS = r.pos, ts
			if n <= old {
				change.Op = "UPDATE"
			}
			rows = append(rows, change)
		}
		if err := flush(rows); err != nil {
			return err
		}
		if end == nil || end == io.EOF {
			return nil
		}
		if !errors.Is(end, errChanged) { // so that a file with a mistake is not sent again and again
			if err := r.save(ctx); err != nil {
				return err
			}
		}
		return end
	})
	if err != nil {
		return max(n, old), err
	}
	if t.positional() && !load {
		return n, r.removeRest(ctx, t, o.Name, n, old, ts)
	}
	return n, nil
}

// change makes a row of the values and learns new columns.
func (t *tab) change(name string, n int64, row map[string]any, raw []byte, cols []connect.Column) (connect.Change, error) {
	if t.learn(cols, row, raw) {
		t.told = false
	}
	t.Columns = t.cols.List
	if len(t.Columns) > mostColumns { // every row can name new ones
		return connect.Change{}, errColumns
	}
	if t.positional() {
		row[colFile], row[colRow] = name, n
	}
	key := make(map[string]any, len(t.Keys))
	for _, k := range t.Keys {
		if key[k] = row[k]; key[k] == nil {
			return connect.Change{}, connect.Fatal(fmt.Errorf("row %d has no value in the key field %s", n, k))
		}
	}
	return connect.Change{Op: "INSERT", Key: key, Row: row}, nil
}

func (r *reader) tell(ctx context.Context, t *tab) error {
	if t.told {
		return nil
	}
	if err := r.f.Schema(ctx, t.table()); err != nil {
		return err
	}
	t.told = true
	return nil
}

// removeRest deletes the rows that a file had before and has no longer.
func (r *reader) removeRest(ctx context.Context, t *tab, name string, n, old, ts int64) error {
	for at := n + 1; at <= old; {
		if err := r.tell(ctx, t); err != nil {
			return err
		}
		var rows []connect.Change
		for ; at <= old && len(rows) < 1000; at++ {
			r.pos[2]++
			rows = append(rows, connect.Change{Op: "DELETE", Key: map[string]any{colFile: name, colRow: at}, Pos: r.pos, TS: ts})
		}
		if err := r.f.Rows(ctx, tableSchema, t.p.name, rows); err != nil {
			return err
		}
	}
	return nil
}

func (r *reader) maybeSave(ctx context.Context, t *tab) error {
	if !r.dirty || time.Since(r.saved) < saveEvery {
		return ctx.Err()
	}
	if t.Load != nil {
		done := t.Load.Rows
		if t.Open != nil {
			done += t.Open.Row
		}
		r.f.Progress(ctx, tableSchema, t.p.name, done, 0)
	}
	return r.save(ctx)
}

func (r *reader) save(ctx context.Context) error {
	for _, t := range r.tabs {
		t.Index = t.idx.save()
	}
	if err := r.f.Save(ctx, r.st, r.pos); err != nil {
		return err
	}
	r.saved, r.dirty = time.Now(), false
	return nil
}
