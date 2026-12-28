package appkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
)

// Mirror copies the tables of a business application: a first load, then what changed since a
// mark, and deletes. A source only describes how to ask its system.
//
// Deletes are noticed in one of three ways. A source chooses one per table:
//   - its changes name them (Kind has Changes and neither IDs nor Complete),
//   - the numeric IDs are listed again and compared (Kind.IDs), which millions of rows allow,
//   - everything is read again and compared (Kind.Complete), for at most 300,000 rows.
type Mirror struct {
	Schema  string
	Kinds   []*Kind
	Poll    time.Duration // between two looks for changes
	Compare time.Duration // between two comparisons of everything
	Failed  func(error) error
}

// Kind is one table.
type Kind struct {
	Name    string
	Keys    []string
	Columns map[string]string // declared types; other fields are learned from the rows

	// All reads every row. page is "" at the start; each call of emit gives rows and where to go on.
	// The mark it returns is followed from, unless it is "".
	All    func(ctx context.Context, page string, emit func(rows []map[string]any, next string) error) (string, error)
	Resume bool // a page of All is still valid after a restart

	Start   func(ctx context.Context) (string, error) // the mark, asked before the first load
	Changes func(ctx context.Context, mark string, c Changes) (string, error)

	IDs      func(ctx context.Context, emit func([]uint64) error) error
	Complete bool // All lists everything, so a row that is missing was deleted
	// Gone says which of the rows that All no longer lists are really deleted, for a list that is
	// not sure to be complete. Without it a row has to be missing twice.
	Gone func(ctx context.Context, keys []map[string]any) ([]map[string]any, error)
}

// Changes takes what a source found since the mark.
type Changes struct {
	Put    func(row map[string]any) error
	Delete func(key map[string]any) error
}

// ErrMarkGone says that the system no longer knows what changed since the mark.
var ErrMarkGone = errors.New("the system no longer knows what changed since the last look")

const maxRecent = 100_000

type mirrorState struct {
	Load   *mirrorLoad             `json:"load,omitempty"`
	Tables map[string]*mirrorTable `json:"tables"`
}

type mirrorTable struct {
	Columns  map[string]string `json:"columns,omitempty"`
	Mark     string            `json:"mark,omitempty"`
	Known    KeySet            `json:"known"` // keys, with a sum of the row
	IDs      IDSet             `json:"ids"`
	Compared int64             `json:"compared,omitempty"` // unix seconds
}

type mirrorLoad struct {
	At     contract.Pos `json:"at"`
	Tables []string     `json:"tables"`
	Done   []string     `json:"done,omitempty"`
	Table  string       `json:"table,omitempty"`
	Page   string       `json:"page,omitempty"`
}

type mirrorRun struct {
	*Mirror
	out    *Out
	st     mirrorState
	recent map[string]map[string]string // rows sent lately, so that an overlap is not sent again
	saved  time.Time
	sent   bool
}

var errEnough = errors.New("enough")

// Discover reads the first rows of every table, which also tests the rights.
func (m *Mirror) Discover(ctx context.Context) ([]connect.Table, error) {
	var out []connect.Table
	for _, k := range m.Kinds {
		t := &mirrorTable{}
		t.learn(k, nil)
		_, err := k.All(ctx, "", func(rows []map[string]any, _ string) error {
			t.learn(k, rows)
			for _, row := range rows {
				if _, _, err := rowKey(k, row); err != nil {
					return err
				}
			}
			return errEnough
		})
		if err != nil && !errors.Is(err, errEnough) {
			return nil, m.explain(fmt.Errorf("%s: %w", k.Name, err))
		}
		out = append(out, t.layout(m.Schema, k))
	}
	return out, nil
}

func (m *Mirror) explain(err error) error {
	if m.Failed != nil {
		err = m.Failed(err)
	}
	return Explain(err)
}

// Read loads and follows until ctx ends.
func (m *Mirror) Read(ctx context.Context, f Feed) error {
	r := &mirrorRun{Mirror: m, out: NewOut(f, m.Schema), recent: map[string]map[string]string{}}
	if err := r.read(ctx, f); err != nil {
		return m.explain(err)
	}
	return nil
}

func (r *mirrorRun) read(ctx context.Context, f Feed) error {
	if _, err := f.State(&r.st); err != nil {
		return err
	}
	if r.st.Tables == nil {
		r.st.Tables = map[string]*mirrorTable{}
	}
	var used []*Kind
	offered := map[string]bool{}
	for _, k := range r.Kinds {
		offered[k.Name] = true
		if !r.out.Copied(k.Name) {
			continue
		}
		used = append(used, k)
		if r.st.Tables[k.Name] == nil {
			r.st.Tables[k.Name] = &mirrorTable{}
		}
		if t := r.st.Tables[k.Name]; len(t.Columns) > 0 {
			t.learn(k, nil)
			if err := f.Schema(ctx, t.layout(r.Schema, k)); err != nil {
				return err
			}
		}
	}
	for _, w := range f.Tables() {
		if !offered[w.Name] {
			return connect.Fatal(fmt.Errorf("this source no longer has the table %q, which a connection copies", w.Name))
		}
	}
	if err := r.load(ctx, used); err != nil {
		return err
	}
	for {
		r.out.Now()
		r.sent = false
		for _, k := range used {
			if err := r.follow(ctx, k, r.st.Tables[k.Name]); err != nil {
				return fmt.Errorf("%s: %w", k.Name, err)
			}
		}
		if r.sent || time.Since(r.saved) > 10*time.Second {
			if err := r.save(ctx); err != nil {
				return err
			}
		}
		if err := Sleep(ctx, r.Poll); err != nil {
			return err
		}
	}
}

func (r *mirrorRun) save(ctx context.Context) error {
	r.saved = time.Now()
	return r.out.Save(ctx, r.st)
}

func (r *mirrorRun) load(ctx context.Context, used []*Kind) error {
	tables := r.out.Unloaded()
	if len(tables) == 0 {
		r.st.Load = nil
		return nil
	}
	l := r.st.Load
	if l == nil || !slices.Equal(l.Tables, tables) {
		l = &mirrorLoad{At: r.out.StartLoad(contract.Pos{}), Tables: tables}
		r.st.Load = l
		if err := r.save(ctx); err != nil {
			return err
		}
	} else {
		r.out.StartLoad(l.At)
	}
	for _, k := range used {
		if !r.out.Wants(k.Name) || slices.Contains(l.Done, k.Name) {
			continue
		}
		t := r.st.Tables[k.Name]
		if l.Table != k.Name || !k.Resume {
			l.Table, l.Page = k.Name, ""
		}
		if t.Mark == "" && k.Start != nil {
			mark, err := k.Start(ctx)
			if err != nil {
				return fmt.Errorf("%s: %w", k.Name, err)
			}
			t.Mark = mark
		}
		mark, err := k.All(ctx, l.Page, func(rows []map[string]any, next string) error {
			if _, err := r.send(ctx, k, t, rows, true); err != nil {
				return err
			}
			r.out.Progress(ctx, r.Schema, k.Name, r.out.Sent[k.Name], 0)
			if l.Page = next; !k.Resume || time.Since(r.saved) < 10*time.Second {
				return nil
			}
			return r.save(ctx)
		})
		if err != nil {
			return fmt.Errorf("%s: %w", k.Name, err)
		}
		if mark != "" && t.Mark == "" {
			t.Mark = mark
		}
		if len(t.Columns) == 0 { // no rows yet
			t.learn(k, nil)
			if err := r.out.Feed.Schema(ctx, t.layout(r.Schema, k)); err != nil {
				return err
			}
		}
		t.Compared = time.Now().Unix()
		l.Done = append(l.Done, k.Name)
		if err := r.save(ctx); err != nil {
			return err
		}
	}
	r.st.Load = nil
	r.saved = time.Now()
	return r.out.Loaded(ctx, r.st, tables...)
}

func (r *mirrorRun) follow(ctx context.Context, k *Kind, t *mirrorTable) error {
	// Without Changes, reading everything is the only way to see anything.
	due := k.Changes == nil || (k.IDs != nil || k.Complete) && time.Since(time.Unix(t.Compared, 0)) >= r.Compare
	if k.Changes != nil && t.Mark == "" { // loaded without following changes, under other settings
		if !k.Complete {
			return r.again(ctx, k, t)
		}
		due = true
	}
	if k.Changes != nil && t.Mark != "" {
		mark, err := k.Changes(ctx, t.Mark, Changes{
			Put: func(row map[string]any) error {
				_, err := r.send(ctx, k, t, []map[string]any{row}, false)
				return err
			},
			Delete: func(key map[string]any) error {
				return r.remove(ctx, k, t, key)
			}})
		switch {
		case errors.Is(err, ErrMarkGone):
			if k.Complete {
				t.Mark, due = "", true
			} else {
				return r.again(ctx, k, t)
			}
		case err != nil:
			return err
		case mark != "":
			t.Mark = mark
		}
	}
	switch {
	case !due:
		return nil
	case k.IDs != nil:
		return r.compareIDs(ctx, k, t)
	}
	return r.compareAll(ctx, k, t)
}

// again empties the table and reads it whole: for changes that were missed and whose deletes
// cannot be found any other way.
func (r *mirrorRun) again(ctx context.Context, k *Kind, t *mirrorTable) error {
	mark := ""
	if k.Start != nil {
		var err error
		if mark, err = k.Start(ctx); err != nil {
			return err
		}
	}
	if err := r.out.Empty(ctx, k.Name); err != nil {
		return err
	}
	delete(r.recent, k.Name)
	t.Known, t.IDs = KeySet{}, IDSet{}
	found, err := k.All(ctx, "", func(rows []map[string]any, _ string) error {
		_, err := r.send(ctx, k, t, rows, false)
		return err
	})
	if err != nil {
		return err
	}
	if mark == "" {
		mark = found
	}
	t.Mark, t.Compared, r.sent = mark, time.Now().Unix(), true
	return nil
}

func (r *mirrorRun) compareAll(ctx context.Context, k *Kind, t *mirrorTable) error {
	missing := map[string]bool{}
	for _, id := range t.Known.All() {
		missing[id] = true
	}
	mark := ""
	passes := 1
	if k.Gone == nil {
		passes = 2 // pages can shift while they are read
	}
	for pass := 0; pass == 0 || pass < passes && len(missing) > 0; pass++ {
		found, err := k.All(ctx, "", func(rows []map[string]any, _ string) error {
			ids, err := r.send(ctx, k, t, rows, false)
			for _, id := range ids {
				delete(missing, id)
			}
			return err
		})
		if err != nil {
			return err
		}
		mark = found
	}
	var keys []map[string]any
	for id := range missing {
		var values []any
		d := json.NewDecoder(strings.NewReader(id))
		d.UseNumber()
		if d.Decode(&values) != nil || len(values) != len(k.Keys) {
			t.Known.Remove(id) // the key fields were changed
			continue
		}
		key := map[string]any{}
		for i, name := range k.Keys {
			key[name] = values[i]
		}
		keys = append(keys, key)
	}
	if k.Gone != nil && len(keys) > 0 {
		var err error
		if keys, err = k.Gone(ctx, keys); err != nil {
			return err
		}
	}
	for _, key := range keys {
		if err := r.remove(ctx, k, t, key); err != nil {
			return err
		}
	}
	if t.Mark == "" {
		t.Mark = mark
	}
	t.Compared = time.Now().Unix()
	return nil
}

func (r *mirrorRun) compareIDs(ctx context.Context, k *Kind, t *mirrorTable) error {
	left := t.IDs.Clone()
	err := k.IDs(ctx, func(ids []uint64) error {
		for _, id := range ids {
			left.Remove(id)
		}
		return nil
	})
	if err != nil {
		return err // an incomplete list deletes nothing
	}
	for _, id := range left.All() {
		if err := r.remove(ctx, k, t, map[string]any{k.Keys[0]: strconv.FormatUint(id, 10)}); err != nil {
			return err
		}
	}
	t.Compared = time.Now().Unix()
	return nil
}

func (r *mirrorRun) remove(ctx context.Context, k *Kind, t *mirrorTable, key map[string]any) error {
	id, where, err := rowKey(k, key)
	if err != nil {
		return err
	}
	if err := r.out.Delete(ctx, k.Name, where); err != nil {
		return err
	}
	t.Known.Remove(id)
	delete(r.recent[k.Name], id)
	if k.IDs != nil {
		if n, err := number(where[k.Keys[0]]); err == nil {
			t.IDs.Remove(n)
		}
	}
	r.sent = true
	return nil
}
