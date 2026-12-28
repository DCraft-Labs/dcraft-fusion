package vectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"dcraft/platform/internal/connect"
)

// During a reload every record that is written carries the mark of the reload (moment.Load), also
// when the row itself was left out because the store has a newer one. At the end the records
// without it belong to rows that did not come again.

var _ connect.Reloader = (*Dest)(nil)

func (d *Dest) StartReload(_ context.Context, _ *connect.Target, id string) (string, error) {
	return id, nil
}

// EndReload needs only the names of the target.
func (d *Dest) EndReload(ctx context.Context, t *connect.Target, mark string, remove bool) (int64, error) {
	if !remove {
		return 0, nil
	}
	switch {
	case d.cfg.Rights == RightsAccess && is(t, d.cfg.RightsTable):
		return d.endRights(ctx, d.rightsPlace(t.Schema), func(rec Record) (*change, int64, error) {
			e, err := readEntry(rec)
			if err != nil || e.Gone || e.Load == mark || e.Item == "" {
				return nil, 0, err
			}
			e.Gone, e.Load, e.Readers, e.Limited = true, mark, nil, nil
			return e.change(), 1, nil
		})
	case d.cfg.Rights == RightsTable && is(t, d.cfg.RightsTable):
		tb := &table{t: t, grants: &grants{kind: -1}}
		if d.cfg.GranteeType != "" {
			tb.grants.kind = 0
		}
		return d.endRights(ctx, d.rightsPlace(t.Schema), func(rec Record) (*change, int64, error) {
			gs, err := readGrants(rec)
			if err != nil {
				return nil, 0, err
			}
			all := len(gs)
			gs = slices.DeleteFunc(gs, func(g grant) bool { return !g.Gone && g.Load != mark })
			if len(gs) == all {
				return nil, 0, nil
			}
			return d.grantsChange(tb, rec.ID, gs), int64(all - len(gs)), nil
		})
	}
	if d.cfg.Rights == RightsAccess && is(t, d.cfg.Principals) {
		return d.endPeople(ctx, d.recordsPlace(d.cfg.Principals, t.Schema), mark)
	}
	return d.endDocs(ctx, d.docs(where{t.Schema, t.Name}), mark)
}

// endPeople forgets the people that did not come again, so that they match nothing.
func (d *Dest) endPeople(ctx context.Context, p *Place, mark string) (int64, error) {
	ids, err := d.find(ctx, p, func(rec Record) (bool, error) {
		who, err := readPerson(rec)
		return !who.Gone && who.Load != mark, err
	})
	if err != nil {
		return 0, err
	}
	for _, part := range Batches(ids, docsAtOnce) {
		if err := d.store.DropRecords(ctx, p, part); err != nil {
			return 0, err
		}
	}
	return int64(len(ids)), nil
}

func (d *Dest) endDocs(ctx context.Context, p *Place, mark string) (int64, error) {
	old := func(rec Record) (s state, yes bool, err error) {
		if err := json.Unmarshal([]byte(rec.Body), &s); err != nil {
			return s, false, fmt.Errorf("the record of a document in %s cannot be read: %w", p.Name(), err)
		}
		return s, !s.Gone && s.Load != mark, nil
	}
	ids, err := d.find(ctx, p, func(rec Record) (bool, error) {
		_, yes, err := old(rec)
		return yes, err
	})
	if err != nil {
		return 0, err
	}
	gone := int64(0)
	for _, part := range Batches(ids, docsAtOnce) {
		recs, err := d.store.Records(ctx, p, part)
		if err != nil {
			return gone, err
		}
		var drops []Drop
		var after []Record
		for _, rec := range recs {
			s, yes, err := old(rec)
			if err != nil {
				return gone, err
			}
			if !yes {
				continue
			}
			if s.Pieces > 0 {
				drops = append(drops, Drop{Doc: rec.ID, To: s.Pieces})
			}
			raw, _ := json.Marshal(state{moment: moment{TS: s.TS, Epoch: s.Epoch, Pos: s.Pos, Load: mark}, Gone: true, Whole: true})
			after = append(after, Record{ID: rec.ID, Body: string(raw)})
		}
		// The pieces first: if this stops half way, the record still leads to them.
		if len(drops) > 0 {
			if err := d.store.Drop(ctx, p, drops); err != nil {
				return gone, err
			}
		}
		if len(after) > 0 {
			if err := d.store.PutRecords(ctx, p, after); err != nil {
				return gone, err
			}
		}
		gone += int64(len(after))
	}
	return gone, nil
}

// endRights takes away the rights that did not come again. without returns nil for a record that
// stays as it is.
func (d *Dest) endRights(ctx context.Context, rights *Place, without func(Record) (*change, int64, error)) (int64, error) {
	ids, err := d.find(ctx, rights, func(rec Record) (bool, error) {
		c, _, err := without(rec)
		return c != nil, err
	})
	if err != nil {
		return 0, err
	}
	gone := int64(0)
	for _, part := range Batches(ids, docsAtOnce) {
		recs, err := d.store.Records(ctx, rights, part)
		if err != nil {
			return gone, err
		}
		var list []*change
		count := int64(0)
		for _, rec := range recs {
			c, n, err := without(rec)
			if err != nil {
				return gone, err
			}
			if c != nil {
				list, count = append(list, c), count+n
			}
		}
		// The pieces first, as in eraseRights: a right that is gone must not stay visible.
		if refused, err := d.showRights(ctx, rights, list); err != nil || refused != nil {
			return gone, errors.Join(refused, err)
		}
		if refused, err := d.storeRights(ctx, rights, list); err != nil || refused != nil {
			return gone, errors.Join(refused, err)
		}
		gone += count
	}
	return gone, nil
}

// find reads all records of a place before anything is changed: pages of a list that changes
// could leave some out.
func (d *Dest) find(ctx context.Context, p *Place, wanted func(Record) (bool, error)) (ids []string, err error) {
	if err := d.store.Create(ctx, p); err != nil { // nothing was ever written
		return nil, err
	}
	for from := ""; ; {
		recs, next, err := d.store.Search(ctx, p, nil, from)
		if err != nil {
			return nil, err
		}
		for _, rec := range recs {
			if isNote(rec.ID) {
				continue
			}
			yes, err := wanted(rec)
			if err != nil {
				return nil, err
			}
			if yes {
				ids = append(ids, rec.ID)
			}
		}
		if from = next; from == "" {
			return ids, nil
		}
	}
}
