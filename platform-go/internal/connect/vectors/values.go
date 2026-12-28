package vectors

import (
	"context"
	"fmt"
	"slices"

	"dcraft/platform/internal/connect"
)

var _ connect.Lister = (*Dest)(nil)

// Values lists what a column still holds, for the check after somebody was erased and for erasing
// again after a restore. each may get a value twice. Nothing is changed.
//
// Of a document's row only the columns next to the text are stored. Any other column is known by
// its hash alone: Erase can look a person up by it, but nobody can list it, so that is an error.
func (d *Dest) Values(ctx context.Context, t *connect.Target, name string, each func(value string) error) error {
	tb, err := d.table(ctx, t)
	if err != nil {
		return err
	}
	at := column(t, name)
	if at < 0 {
		return connect.Fatal(fmt.Errorf("%s has no column %s, so nobody can be found by it", ref(t), name))
	}
	some := func(list ...string) error {
		for _, v := range list {
			if v != "" && v != Anyone {
				if err := each(v); err != nil {
					return err
				}
			}
		}
		return nil
	}
	switch {
	case tb.isRights():
		if tb.grants != nil && at != tb.grants.who || tb.access != nil && at != tb.access.readers && at != tb.access.limited {
			return connect.Fatal(fmt.Errorf("people cannot be listed by the column %s of %s", name, ref(t)))
		}
		return d.bodies(ctx, tb.place, func(rec Record) error {
			if tb.grants != nil {
				list, err := readGrants(rec)
				if err != nil {
					return err
				}
				for _, g := range list {
					if err := some(g.Who); err != nil {
						return err
					}
				}
				return nil
			}
			e, err := readEntry(rec)
			if err != nil {
				return err
			}
			return some(slices.Concat(e.Readers, e.Limited)...) // Erase takes a person out of both as well
		})
	case tb.people != nil:
		if at != tb.people.email {
			return connect.Fatal(fmt.Errorf("people cannot be listed by the column %s of %s, only by email", name, ref(t)))
		}
		return d.bodies(ctx, tb.place, func(rec Record) error {
			p, err := readPerson(rec)
			if err != nil {
				return err
			}
			return some(p.Email)
		})
	}
	if !findable(t.Columns[at].Type) {
		return connect.Fatal(fmt.Errorf("people cannot be found by the column %s of %s, because it is a list, nested or binary", name, ref(t)))
	}
	if !slices.Contains(tb.keep, at) {
		return connect.Fatal(fmt.Errorf("the column %s of %s is not kept next to the text. Only a hash of it is stored, so its values cannot be listed", name, ref(t)))
	}
	return d.store.Column(ctx, tb.place, t.Columns[at], func(v any) error { return some(text(v)) })
}

func (d *Dest) bodies(ctx context.Context, p *Place, each func(Record) error) error {
	for from := ""; ; {
		recs, next, err := d.store.Search(ctx, p, nil, from)
		if err != nil {
			return err
		}
		for _, rec := range recs {
			if isNote(rec.ID) {
				continue
			}
			if err := each(rec); err != nil {
				return err
			}
		}
		if from = next; from == "" {
			return nil
		}
	}
}

// Values lists both copies.
func (b *Both) Values(ctx context.Context, t *connect.Target, name string, each func(string) error) error {
	return b.each(func(d *Dest) error { return d.Values(ctx, t, name, each) })
}
