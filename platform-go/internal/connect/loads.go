package connect

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/contract"
)

// saved is what the control plane keeps for a source.
type saved struct {
	Reload string `json:"reload,omitempty"`
	Kept   bool   `json:"kept,omitempty"` // a reload runs with the position from before it
	// These three are by connection and table, see loadedKey.
	Loaded map[string]bool `json:"loaded,omitempty"`
	Begun  map[string]bool `json:"begun,omitempty"`  // takes part in the load that is running
	Before map[string]bool `json:"before,omitempty"` // has rows of an earlier load
	// Half are the tables of which the source may have saved a load halfway.
	Half map[string]bool `json:"half,omitempty"`
	Open map[string]bool `json:"open,omitempty"` // connections that were not told yet that their load ended
	Safe contract.Pos    `json:"safe"`
	// Tables holds the reload of a single table that was done last.
	Tables map[string]string `json:"tables,omitempty"`
	Source json.RawMessage   `json:"source,omitempty"`
}

func loadedKey(t assigned, r route) string {
	return r.ConnectionID + "\x1f" + tableKey(t.Schema, t.Name)
}

// known are the connections and tables that have rows of a load.
func (s *saved) known() (out []string) {
	for _, m := range []map[string]bool{s.Loaded, s.Begun} {
		for k := range m {
			out = append(out, k)
		}
	}
	return out
}

func (s *saved) forget(k string) {
	delete(s.Loaded, k)
	delete(s.Begun, k)
	s.Before[k] = true
}

// startOver drops the position when a source cannot go on from it and a person asked for a load.
func (f *Feed) startOver(ctx context.Context, why error) error {
	s := &f.saved
	for _, k := range s.known() {
		s.forget(k)
	}
	s.Kept, s.Half, s.Safe, s.Source = false, map[string]bool{}, contract.Pos{}, nil
	f.a.Epoch++ // makes all older positions lose
	if err := f.store(ctx); err != nil {
		return err
	}
	told := map[string]bool{}
	for _, t := range f.a.Tables {
		for _, r := range t.Routes {
			if told[r.ConnectionID] {
				continue
			}
			told[r.ConnectionID] = true
			f.tell(ctx, r.ConnectionID, "The reload could not go on from the saved position",
				"All rows are loaded again, but rows that were deleted at the source in between stay in the copy until the reload is complete. Reason: "+why.Error())
		}
	}
	return nil
}

// settle compares what was saved with what the connections want now.
func (f *Feed) settle() {
	s := &f.saved
	for _, m := range []*map[string]bool{&s.Loaded, &s.Begun, &s.Before, &s.Half, &s.Open} {
		if *m == nil {
			*m = map[string]bool{}
		}
	}
	if f.a.Reload != s.Reload {
		// A person asked to load this source again. The position stays, so that rows deleted until
		// the load begins are deleted in the copies too. See startOver for when it is of no use.
		for _, k := range s.known() {
			s.forget(k)
		}
		s.Reload, s.Kept = f.a.Reload, len(s.Source) > 0
		f.a.Epoch++ // what the readers noted during an unfinished load no longer counts
	}
	if s.Tables == nil {
		s.Tables = map[string]string{}
	}
	listed, conns, gone := map[string]bool{}, map[string]bool{}, false
	for _, t := range f.a.Tables {
		for _, r := range t.Routes {
			k := loadedKey(t, r)
			listed[k], conns[r.ConnectionID] = true, true
			if r.Reload != "" && r.Reload != s.Tables[k] {
				if s.Loaded[k] || s.Begun[k] {
					s.forget(k)
					gone = true
				}
				s.Tables[k] = r.Reload
			}
		}
	}
	// A paused connection or a table that was switched off misses changes from here on. When it
	// comes back it needs all rows again, and what its reader noted until now no longer counts.
	for _, k := range s.known() {
		if listed[k] {
			continue
		}
		if conn, _, _ := strings.Cut(k, "\x1f"); s.Begun[k] && s.Before[k] && !namesLoads(f.kindOf(conn)) {
			delete(s.Open, conn) // its reload did not finish, so nothing may be removed at the destination
		}
		s.forget(k)
		gone = true
	}
	if f.a.Once && len(s.known()) == 0 && len(s.Source) > 0 {
		// The next copy of a source that nobody follows. What changed since the last one is in the
		// tables, so there is nothing to read from the old position, which may be long gone.
		s.Kept, s.Half, s.Safe, s.Source = false, map[string]bool{}, contract.Pos{}, nil
		gone = true
	}
	if gone {
		f.a.Epoch++
	}
	for conn := range s.Open {
		if !conns[conn] {
			delete(s.Open, conn)
		}
	}
	// Who joins a table that is loaded halfway would get only the rest. It waits until that load
	// is over, and then Read starts again and loads the table for it.
	for _, t := range f.a.Tables {
		for _, r := range t.Routes {
			if k := loadedKey(t, r); s.Half[tableKey(t.Schema, t.Name)] && !s.Loaded[k] && !s.Begun[k] {
				f.late[k] = true
			}
		}
	}
}

// isLoaded leaves out who is late: for the load that runs now they do not count.
func (f *Feed) isLoaded(t assigned) bool {
	for _, r := range t.Routes {
		if k := loadedKey(t, r); !f.saved.Loaded[k] && !f.late[k] {
			return false
		}
	}
	return true
}

func (f *Feed) allLoaded() bool {
	return !slices.ContainsFunc(f.a.Tables, func(t assigned) bool { return len(f.late) > 0 || !f.isLoaded(t) })
}

// namesLoads says whether the reader of a kind of destination understands Message.Loaded.
func namesLoads(destKind string) bool { return !strings.Contains(strings.ToLower(destKind), "iceberg") }

func (f *Feed) loadedOf(conn string) []contract.LoadedTable {
	out := []contract.LoadedTable{} // never nil: that would mean all
	for _, t := range f.a.Tables {
		for _, r := range t.Routes {
			if r.ConnectionID == conn && f.saved.Loaded[loadedKey(t, r)] {
				out = append(out, contract.LoadedTable{Schema: t.Schema, Table: t.Name})
			}
		}
	}
	return out
}

func (f *Feed) connectionLoaded(conn string) bool {
	for _, t := range f.a.Tables {
		for _, r := range t.Routes {
			if r.ConnectionID == conn && !f.saved.Loaded[loadedKey(t, r)] {
				return false
			}
		}
	}
	return true
}

// begin tells a connection that a table is being loaded. Its reader notes changed keys from then
// on, so that loaded rows cannot replace them.
func (f *Feed) begin(ctx context.Context, t assigned, r route) error {
	k := loadedKey(t, r)
	if f.saved.Loaded[k] || f.late[k] || f.begun[k] {
		return nil
	}
	if !f.saved.Begun[k] || !f.saved.Open[r.ConnectionID] {
		f.saved.Begun[k], f.saved.Open[r.ConnectionID] = true, true
		if err := f.store(ctx); err != nil {
			return err
		}
	}
	msg := f.message(contract.TypeSnapshotBegin, t, r)
	msg.Reload = f.saved.Before[k]
	if err := f.send(ctx, r, msg); err != nil {
		return err
	}
	f.begun[k] = true
	return nil
}

// TableLoaded marks the first load of a table as sent. rows is how many it had.
func (f *Feed) TableLoaded(ctx context.Context, schema, name string, rows int64) error {
	t, err := f.find(schema, name)
	if err != nil {
		return err
	}
	if f.sample != nil {
		f.sample.ended = true
		return errSampled
	}
	var reports []map[string]any
	for _, r := range t.Routes {
		k := loadedKey(t, r)
		if f.saved.Loaded[k] || f.late[k] {
			continue
		}
		if err := f.begin(ctx, t, r); err != nil { // a table without rows
			return err
		}
		f.saved.Loaded[k] = true
		reports = append(reports, map[string]any{"connection_id": r.ConnectionID, "schema_name": schema, "table_name": name,
			"status": "completed", "rows": rows, "tag": tagOf(r)})
	}
	if err := f.closeLoads(ctx); err != nil {
		return err
	}
	if err := f.store(ctx); err != nil || len(reports) == 0 {
		return err
	}
	return f.report(ctx, reports)
}

// closeLoads tells connections that all their tables are loaded.
func (f *Feed) closeLoads(ctx context.Context) error {
	for conn := range f.saved.Open {
		if !f.connectionLoaded(conn) {
			continue
		}
		msg := f.message(contract.TypeSnapshotComplete, assigned{}, route{ConnectionID: conn})
		if namesLoads(f.kindOf(conn)) {
			msg.Loaded = f.loadedOf(conn)
		}
		if err := f.send(ctx, route{ConnectionID: conn}, msg); err != nil {
			return err
		}
		delete(f.saved.Open, conn)
	}
	return nil
}

// noteLoads records, with the state of the source, which loads it may have saved halfway. It
// says whether a connection waited for one that is over now.
func (f *Feed) noteLoads() (late bool) {
	f.saved.Kept = f.saved.Kept && !f.allLoaded()
	for _, t := range f.a.Tables {
		table, loaded := tableKey(t.Schema, t.Name), f.isLoaded(t)
		if loaded {
			delete(f.saved.Half, table)
		} else {
			f.saved.Half[table] = true
		}
		for _, r := range t.Routes {
			switch k := loadedKey(t, r); {
			case f.late[k]:
				late = late || loaded
			case loaded:
				delete(f.saved.Begun, k)
			case !f.saved.Loaded[k]:
				f.saved.Begun[k] = true
			}
		}
	}
	return late
}

const showEvery = 2 * time.Second

// Progress reports how far the load of a table is, now and then: a load must not wait for every answer.
// estimated may be 0 when it is not known.
func (f *Feed) Progress(ctx context.Context, schema, name string, rows, estimated int64) {
	t, err := f.find(schema, name)
	key := tableKey(schema, name)
	if err != nil || f.sample != nil || time.Since(f.shown[key]) < showEvery {
		return
	}
	f.shown[key] = time.Now()
	var reports []map[string]any
	for _, r := range t.Routes {
		one := map[string]any{"connection_id": r.ConnectionID, "schema_name": schema, "table_name": name, "status": "running", "rows": rows, "tag": tagOf(r)}
		if estimated > 0 {
			one["rows_estimated"] = estimated
		}
		reports = append(reports, one)
	}
	_ = f.report(ctx, reports) // only shown to people; the load goes on without it
}

func tagOf(r route) any {
	if r.Reload == "" {
		return nil
	}
	return r.Reload
}

func (f *Feed) report(ctx context.Context, tables []map[string]any) error {
	in := map[string]any{"tables": tables}
	if f.a.Reload != "" {
		in["reload"] = f.a.Reload
	}
	_, err := f.cp.Do(ctx, http.MethodPost, "/sources/"+f.a.SourceID+"/first-load", nil, in, nil)
	return err
}
