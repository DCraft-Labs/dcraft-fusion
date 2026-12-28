package vectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"

	"dcraft/platform/internal/connect"
)

// Counts is what the records of one copy say.
type Counts struct {
	Model      string           `json:"model"`
	Documents  int64            `json:"documents"`
	Pieces     int64            `json:"pieces"`
	Unfinished int64            `json:"unfinished"` // hidden: they are being written, or were set aside
	Nobody     int64            `json:"nobody"`     // nobody may see them
	Replaced   map[string]int64 `json:"replaced"`   // personal values that were taken out, per kind
}

// Difference is what another copy does not have the same.
type Difference struct {
	Missing int64    `json:"missing"` // not there, or not whole
	Extra   int64    `json:"extra"`   // there, but not here
	Rights  int64    `json:"rights"`  // other people may see them
	IDs     []string `json:"ids"`     // some of them
}

const someIDs = 50

func (d *Difference) name(id string, s state) {
	if len(d.IDs) < someIDs {
		if s.Item != "" {
			id = s.Item
		}
		d.IDs = append(d.IDs, id)
	}
}

// Count reads every record. With another copy it also compares the two.
func (r *Reader) Count(ctx context.Context, other *Reader) (c Counts, diff *Difference, err error) {
	c = Counts{Model: r.d.cfg.Model, Replaced: map[string]int64{}}
	if other != nil {
		diff = &Difference{IDs: []string{}}
	}
	err = r.each(ctx, func(here map[string]state) error {
		for _, s := range here {
			if s.Gone {
				continue
			}
			c.Documents, c.Pieces = c.Documents+1, c.Pieces+int64(s.Pieces)
			if !s.Whole {
				c.Unfinished++
			}
			if s.Allowed == hash(nobody()) {
				c.Nobody++
			}
			addTaken(c.Replaced, s.Taken)
		}
		if other == nil {
			return nil
		}
		there, err := other.states(ctx, here)
		for id, s := range here {
			o, ok := there[id]
			switch {
			case s.Gone:
			case !ok || o.Gone || !o.Whole:
				diff.Missing++
				diff.name(id, s)
			case s.Allowed != o.Allowed:
				diff.Rights++
				diff.name(id, s)
			}
		}
		return err
	})
	if err != nil || other == nil {
		return c, diff, err
	}
	return c, diff, other.each(ctx, func(there map[string]state) error {
		here, err := r.states(ctx, there)
		for id, o := range there {
			if s, ok := here[id]; !o.Gone && (!ok || s.Gone) {
				diff.Extra++
				diff.name(id, o)
			}
		}
		return err
	})
}

func (r *Reader) each(ctx context.Context, do func(map[string]state) error) error {
	for from := ""; ; {
		recs, next, err := r.d.store.Search(ctx, r.place, nil, from)
		if err != nil {
			return err
		}
		page, err := readStates(recs)
		if err != nil {
			return err
		}
		if err := do(page); err != nil {
			return err
		}
		if from = next; from == "" {
			return nil
		}
	}
}

func (r *Reader) states(ctx context.Context, like map[string]state) (map[string]state, error) {
	ids := make([]string, 0, len(like))
	for id := range like {
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	recs, err := r.d.store.Records(ctx, r.place, ids)
	if err != nil {
		return nil, err
	}
	return readStates(recs)
}

func readStates(recs []Record) (map[string]state, error) {
	out := make(map[string]state, len(recs))
	for _, rec := range recs {
		if isNote(rec.ID) {
			continue
		}
		var s state
		if err := json.Unmarshal([]byte(rec.Body), &s); err != nil {
			return nil, fmt.Errorf("the record of a document cannot be read: %w", err)
		}
		out[rec.ID] = s
	}
	return out, nil
}

// Known is what we know about a document of the source, for comparing another store with it.
type Known struct {
	There   bool
	Readers []string
}

// Known reads documents by their keys.
func (r *Reader) Known(ctx context.Context, keys []string) (map[string]Known, error) {
	docs := make(map[string]state, len(keys))
	for _, k := range keys {
		docs[r.DocID(k)] = state{Item: k}
	}
	have, err := r.states(ctx, docs)
	if err != nil {
		return nil, err
	}
	for id, asked := range docs {
		s := have[id]
		s.Item = asked.Item
		docs[id] = s
	}
	rights, err := r.rightsNow(ctx, docs)
	if err != nil {
		return nil, err
	}
	out := map[string]Known{}
	for id, s := range docs {
		out[s.Item] = Known{There: s.Pieces > 0 && !s.Gone, Readers: rights[id].Readers}
	}
	return out, nil
}

// RemoveCopy takes a copy that nobody uses any more out of the store, with the records of its
// rights and people. s are the settings in use now; name and index belong to the old copy.
func RemoveCopy(ctx context.Context, kind string, s connect.Settings, name, index string, tables [][2]string) error {
	open, ok := stores[kind]
	if !ok {
		return connect.Fatal(fmt.Errorf("%s is not a vector store", clip(kind, 50)))
	}
	return Remove(ctx, open, s, name, index, tables)
}

// Remove is RemoveCopy for a store that is not registered.
func Remove(ctx context.Context, open Opener, s connect.Settings, name, index string, tables [][2]string) error {
	if name == s.Str("copy") || s.Bool("change_model", false) && name == s.Str("next_copy") {
		return connect.Fatal(errors.New("this copy is in use, so it was not removed"))
	}
	s = maps.Clone(s)
	s["copy"], s["change_model"] = name, false
	if index != "" {
		s["index"] = index
	}
	d, err := newDest(ctx, s, open)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.store.Ready(ctx); err != nil {
		return err
	}
	names := map[string]*Place{}
	for _, t := range tables {
		add := []*Place{d.docs(where{t[0], t[1]})}
		if d.cfg.Rights == RightsAccess || d.cfg.Rights == RightsTable {
			add = append(add, d.rightsPlace(t[0]))
		}
		if d.cfg.Rights == RightsAccess {
			add = append(add, d.recordsPlace(d.cfg.Principals, t[0]))
		}
		for _, p := range add {
			if names[p.Name()] == nil {
				names[p.Name()] = p
			}
		}
	}
	for _, p := range names {
		if err := d.store.Remove(ctx, p); err != nil {
			return err
		}
	}
	return nil
}
