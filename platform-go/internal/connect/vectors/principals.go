package vectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"dcraft/platform/internal/connect"
)

// The app sources also send who belongs to which group, as one row per person with all entries
// that the person matches. The search looks a person up by a verified mail address.
const (
	principalID = "principal_id"
	matchColumn = "matches"
)

type personColumns struct{ id, kind, name, email, matches, state int }

func understandPeople(t *connect.Target) (*personColumns, error) {
	p := &personColumns{id: keyColumn(t, principalID), kind: column(t, "kind"), name: column(t, "name"), email: column(t, "email"),
		matches: column(t, matchColumn), state: column(t, stateIs)}
	if p.id < 0 || len(t.Keys) != 1 {
		return nil, fmt.Errorf("its key must be %s", principalID)
	}
	if p.kind < 0 || p.email < 0 || p.matches < 0 || p.state < 0 {
		return nil, fmt.Errorf("it needs the columns kind, email, %s and %s, as the app sources send them", matchColumn, stateIs)
	}
	return p, nil
}

// person is a row of that table, as it is kept.
type person struct {
	ID string `json:"i"`
	moment
	Gone    bool     `json:"g,omitempty"`
	Email   string   `json:"m,omitempty"`
	Matches []string `json:"r,omitempty"` // to be compared letter by letter
}

func personID(id_ string) string { return id("principal", id_) }

func readPerson(rec Record) (p person, err error) {
	if rec.Body == "" {
		return p, nil
	}
	if err = json.Unmarshal([]byte(rec.Body), &p); err != nil {
		return person{}, fmt.Errorf("the record of a person cannot be read: %w", err)
	}
	return p, nil
}

func (c *personColumns) read(r connect.Row) (p person, find []string) {
	key := text(r.Key[c.id])
	p = person{ID: key, moment: when(r), Gone: r.Delete}
	find = []string{token(principalID, normal(key))}
	if r.Delete || normal(r.Values[c.kind]) != "person" {
		return p, find
	}
	if s := normal(r.Values[c.state]); s == "known" || s == "partly" { // partly: entries are missing, so less is shown
		p.Email, p.Matches = normal(r.Values[c.email]), exact(r.Values[c.matches])
	}
	for _, at := range []int{c.name, c.email} {
		if at < 0 {
			continue
		}
		if v := normal(r.Values[at]); v != "" {
			find = append(find, token("principal", v))
		}
	}
	return p, find
}

func (d *Dest) applyPeople(ctx context.Context, tb *table, rows []connect.Row) (refused, err error) {
	for _, part := range Batches(rows, docsAtOnce) {
		ids := make([]string, len(part))
		for i, r := range part {
			ids[i] = personID(text(r.Key[tb.people.id]))
		}
		recs, err := d.records(ctx, tb.place, ids)
		if err != nil {
			return refused, err
		}
		var next []Record
		for i, r := range part {
			old, err := readPerson(recs[ids[i]])
			if err != nil {
				return refused, err
			}
			p, find := tb.people.read(r)
			if when(r).before(old.moment) {
				if old.Load == tb.mark {
					continue
				}
				p, find = old, recs[ids[i]].Find // it came again, even though the store has a newer one
			}
			p.Load = tb.mark
			raw, _ := json.Marshal(p)
			next = append(next, Record{ID: ids[i], Find: find, Body: string(raw)})
		}
		no, err := d.putPeople(ctx, tb.place, next)
		if refused = errors.Join(refused, no); err != nil {
			return refused, err
		}
	}
	return refused, nil
}

// putPeople writes records. A person whose groups do not fit into the store matches nothing: the
// old entries could be more than the new ones.
func (d *Dest) putPeople(ctx context.Context, p *Place, recs []Record) (refused, err error) {
	if len(recs) == 0 {
		return nil, nil
	}
	if err = d.store.PutRecords(ctx, p, recs); !errors.Is(err, ErrContent) {
		return nil, err
	}
	for _, rec := range recs {
		err := d.store.PutRecords(ctx, p, []Record{rec})
		if errors.Is(err, ErrContent) {
			refused = err
			err = d.store.PutRecords(ctx, p, []Record{{ID: rec.ID, Find: rec.Find, Body: "{}"}})
		}
		if err != nil {
			return refused, err
		}
	}
	return refused, nil
}

func (d *Dest) erasePeople(ctx context.Context, tb *table, at int, people []string) (int64, error) {
	name := "principal"
	switch at {
	case tb.people.email, tb.people.name:
	case column(tb.t, principalID):
		name = principalID
	default:
		return 0, connect.Fatal(fmt.Errorf("people can be found in %s only by the columns %s, name and email", ref(tb.t), principalID))
	}
	var erased int64
	for {
		recs, _, err := d.store.Search(ctx, tb.place, tokens(name, people), "")
		if err != nil {
			return erased, err
		}
		if len(recs) == 0 {
			return erased, d.store.Purge(ctx, tb.place)
		}
		ids := make([]string, len(recs))
		for i, r := range recs {
			ids[i] = r.ID
		}
		if err := d.store.DropRecords(ctx, tb.place, ids); err != nil {
			return erased, err
		}
		erased += int64(len(ids))
	}
}

var errSeveral = errors.New("several accounts have this mail address")

// lookUp returns what a person matches. known is false when nobody, or more than one account, has
// the address: then nothing may be shown.
func (d *Dest) lookUp(ctx context.Context, p *Place, mail string) (matches []string, known bool, err error) {
	mail = normal(mail)
	if mail == "" {
		return nil, false, nil
	}
	recs, more, err := d.store.Search(ctx, p, []string{token("principal", mail)}, "")
	if err != nil {
		return nil, false, err
	}
	if more != "" {
		return nil, false, errSeveral
	}
	for _, rec := range recs {
		one, err := readPerson(rec)
		if err != nil {
			return nil, false, err
		}
		if one.Gone || one.Email != mail { // found by its name
			continue
		}
		if known && !slices.Equal(matches, one.Matches) {
			return nil, false, errSeveral
		}
		matches, known = one.Matches, true
	}
	return matches, known && len(matches) > 0, nil
}
