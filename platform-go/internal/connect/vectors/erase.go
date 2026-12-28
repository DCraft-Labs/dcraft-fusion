package vectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"dcraft/platform/internal/connect"
)

// Erase removes every document whose row has one of the values in this column, with all of its
// pieces, and checks that nothing is found afterwards. In the table with the rights it takes
// the person out of the lists.
func (d *Dest) Erase(ctx context.Context, t *connect.Target, name string, values []string) (int64, error) {
	tb, err := d.table(ctx, t)
	if err != nil {
		return 0, err
	}
	var people []string
	for _, v := range values {
		if v = normal(v); v != "" && !slices.Contains(people, v) {
			people = append(people, v)
		}
	}
	if len(people) == 0 {
		return 0, nil
	}
	at := column(t, name)
	if at < 0 {
		return 0, connect.Fatal(fmt.Errorf("%s has no column %s, so nobody can be found by it", ref(t), name))
	}
	if tb.isRights() {
		return d.eraseRights(ctx, tb, at, people)
	}
	if tb.people != nil {
		return d.erasePeople(ctx, tb, at, people)
	}
	if !findable(t.Columns[at].Type) {
		return 0, connect.Fatal(fmt.Errorf("people cannot be found by the column %s of %s, because it is a list, nested or binary", name, ref(t)))
	}
	find := tokens(t.Columns[at].Name, people)
	var erased int64
	for {
		// Always the first page: what was found is gone in the next round.
		recs, _, err := d.store.Search(ctx, tb.place, find, "")
		if err != nil {
			return erased, err
		}
		if len(recs) == 0 {
			break
		}
		var drops []Drop
		var ids []string
		rows := int64(0)
		for _, rec := range recs {
			var s state
			if err := json.Unmarshal([]byte(rec.Body), &s); err != nil {
				return erased, fmt.Errorf("the record of a document in %s cannot be read: %w", ref(t), err)
			}
			if !s.Gone {
				rows++
			}
			if s.Pieces > 0 {
				drops = append(drops, Drop{Doc: rec.ID, To: s.Pieces})
			}
			ids = append(ids, rec.ID)
		}
		if len(drops) > 0 {
			if err := d.store.Drop(ctx, tb.place, drops); err != nil {
				return erased, err
			}
		}
		left, err := d.store.Left(ctx, tb.place, ids)
		if err != nil {
			return erased, err
		}
		if left > 0 { // the records stay, so that the next try finds the pieces again
			return erased, fmt.Errorf("pieces of %s are still found after they were deleted (%d or more)", ref(t), left)
		}
		if err := d.store.DropRecords(ctx, tb.place, ids); err != nil {
			return erased, err
		}
		erased += rows
	}
	return erased, d.store.Purge(ctx, tb.place)
}

func tokens(name string, people []string) []string {
	out := make([]string, len(people))
	for i, p := range people {
		out[i] = token(name, p)
	}
	return out
}

func (d *Dest) eraseRights(ctx context.Context, tb *table, at int, people []string) (int64, error) {
	var find []string
	var without func(Record) (*change, int64, error)
	switch {
	case tb.grants != nil && at == tb.grants.who:
		find = tokens(d.cfg.Grantee, people)
		without = func(rec Record) (*change, int64, error) { return d.withoutGrants(tb, rec, people) }
	case tb.grants != nil:
		return 0, connect.Fatal(fmt.Errorf("people can be found in %s only by the column %s", ref(tb.t), d.cfg.Grantee))
	case at == tb.access.readers || at == tb.access.limited: // both are searched, whichever is named
		find = tokens(readers, people)
		without = func(rec Record) (*change, int64, error) { return withoutPeople(rec, people) }
	default:
		return 0, connect.Fatal(fmt.Errorf("people can be found in %s only by the columns %s and %s", ref(tb.t), readers, limitedTo))
	}
	var erased int64
	for {
		recs, _, err := d.store.Search(ctx, tb.place, find, "")
		if err != nil {
			return erased, err
		}
		if len(recs) == 0 {
			break
		}
		var list []*change
		var count int64
		for _, rec := range recs {
			c, n, err := without(rec)
			if err != nil {
				return erased, err
			}
			list, count = append(list, c), count+n
		}
		// The pieces first: if this stops half way, the record still leads to them.
		if refused, err := d.showRights(ctx, tb.place, list); err != nil || refused != nil {
			return erased, errors.Join(refused, err)
		}
		if refused, err := d.storeRights(ctx, tb.place, list); err != nil || refused != nil {
			return erased, errors.Join(refused, err)
		}
		erased += count
	}
	if err := d.store.Purge(ctx, tb.place); err != nil {
		return erased, err
	}
	places, err := d.places(ctx, tb.place)
	for _, w := range places {
		err = errors.Join(err, d.store.Purge(ctx, d.docs(w)))
	}
	return erased, err
}
