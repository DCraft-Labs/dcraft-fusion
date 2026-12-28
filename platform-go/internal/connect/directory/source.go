package directory

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/contract"
)

// source sends the tables to the destinations.
type source struct {
	kind  Kind
	sys   System
	every time.Duration
}

type state struct {
	Sent   map[string]*appkit.KeySet `json:"sent"` // table to the keys that were sent
	Rights appkit.Pulses             `json:"rights"`
	In     memberships               `json:"in"`

	sums map[string]uint64 // table and key to a sum of the row. Not stored: after a start each row is sent once more
}

func (s *source) Close() error { return s.sys.Close() }

func (s *source) Check(ctx context.Context) error { return appkit.Explain(s.sys.Check(ctx)) }

func (s *source) Discover(context.Context) ([]connect.Table, error) {
	return layouts(s.kind.Name), nil
}

func (s *source) Read(ctx context.Context, f *connect.Feed) error {
	return appkit.Explain(s.read(ctx, f))
}

func (s *source) read(ctx context.Context, f appkit.Feed) error {
	out, st := appkit.NewOut(f, s.kind.Name), state{sums: map[string]uint64{}}
	if _, err := f.State(&st); err != nil {
		return err
	}
	if st.Sent == nil {
		st.Sent = map[string]*appkit.KeySet{}
	}
	tables := layouts(s.kind.Name)
	for _, t := range tables {
		if out.Copied(t.Name) {
			if err := f.Schema(ctx, t); err != nil {
				return err
			}
		}
		if st.Sent[t.Name] == nil {
			st.Sent[t.Name] = &appkit.KeySet{}
		}
	}
	for {
		from := time.Now()
		all, err := s.sys.Roster(ctx)
		if err != nil {
			return err
		}
		rows := all.rows()
		if names := out.Unloaded(); len(names) > 0 {
			out.StartLoad(contract.Pos{})
			for _, t := range tables {
				if err := st.table(ctx, out, t, all, rows, true); err != nil {
					return err
				}
			}
			if err := out.Loaded(ctx, st, names...); err != nil {
				return err
			}
		}
		out.Now()
		for _, t := range tables {
			if err := st.table(ctx, out, t, all, rows, false); err != nil {
				return err
			}
		}
		if err := out.Flush(ctx); err != nil {
			return err
		}
		if st.Rights.People == nil {
			st.Rights.People = &appkit.Pulse{}
		}
		st.Rights.People.Done(from)
		if err := out.Save(ctx, st); err != nil {
			return err
		}
		if err := appkit.Sleep(ctx, s.every-time.Since(from)); err != nil {
			return err
		}
	}
}

func (st *state) table(ctx context.Context, out *appkit.Out, t connect.Table, all *Roster, rows map[string][]map[string]any, load bool) error {
	if !out.Wants(t.Name) {
		return nil
	}
	if t.Name == "members" {
		return st.In.send(ctx, out, all, load)
	}
	return st.send(ctx, out, t, rows[t.Name], load)
}

const sep = "\x1f"

// send brings one table up to date: new and changed rows, and deletes for those that are gone.
func (st *state) send(ctx context.Context, out *appkit.Out, t connect.Table, rows []map[string]any, load bool) error {
	sent, seen := st.Sent[t.Name], make(map[string]bool, len(rows))
	for _, row := range rows {
		parts := make([]string, len(t.Keys))
		for i, k := range t.Keys {
			parts[i] = fmt.Sprint(row[k])
		}
		key := strings.Join(parts, sep)
		seen[key] = true
		raw, err := json.Marshal(row)
		if err != nil {
			return err
		}
		h := fnv.New64a()
		_, _ = h.Write(raw)
		if old, ok := st.sums[t.Name+sep+key]; !load && ok && old == h.Sum64() {
			continue
		}
		if err := out.Put(ctx, t.Name, row); err != nil {
			return err
		}
		if err := sent.Add(key); err != nil {
			return err
		}
		if !load { // in a load, connections that were loaded before did not get this row
			st.sums[t.Name+sep+key] = h.Sum64()
		}
	}
	if load {
		return nil
	}
	for _, key := range sent.All() {
		if seen[key] {
			continue
		}
		gone := map[string]any{}
		for i, v := range strings.Split(key, sep) {
			gone[t.Keys[i]] = v
		}
		if err := out.Delete(ctx, t.Name, gone); err != nil {
			return err
		}
		sent.Remove(key)
		delete(st.sums, t.Name+sep+key)
	}
	return nil
}
