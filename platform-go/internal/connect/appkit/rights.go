package appkit

import (
	"context"
	"encoding/json"
	"hash/fnv"
	"slices"
	"time"

	"dcraft/platform/internal/connect"
)

// Two tables say who may see what. They are the same for every source:
//
//	access      one row per item. A person may see the item only when the person matches at least
//	            one entry of readers AND at least one entry of limited_to.
//	principals  one row per person and per group. "matches" lists everything the person matches,
//	            nested groups included, so a reader needs one lookup and no joins.
//
// An item without a row in access, or with empty lists, is visible to nobody.
const (
	AccessTable     = "access"
	PrincipalsTable = "principals"

	// Anyone matches every person. It is used only for what the source itself shows to everybody,
	// and in limited_to when there is no second condition.
	Anyone = "anyone"
	// LinkOnly marks what opens for everybody who has the link. It is in no person's matches, so
	// such an item is not offered to people who were never given the link.
	LinkOnly = "link"
)

// How well the rights of an item, or the members of a group, are known.
const (
	Known   = "known"
	Partly  = "partly"  // some entries could not be read. They were left out, so fewer people see it
	Unknown = "unknown" // could not be read: visible to nobody
)

// Access is who may see one item.
type Access struct {
	Table, ID string // the item: its table and key
	Readers   []string
	LimitedTo []string // empty means no second condition
	State     string
	Note      string    // why it is not Known. Never names or content
	Until     time.Time // when the first entry ends by itself. No change feed tells about that
}

// Ends notes that an entry ends by itself.
func (a *Access) Ends(at time.Time) {
	if a.Until.IsZero() || at.Before(a.Until) {
		a.Until = at
	}
}

// Hidden is the answer when rights cannot be read.
func Hidden(note string) Access { return Access{State: Unknown, Note: note} }

// AccessLayout describes the table access.
func AccessLayout(schema string) connect.Table {
	return connect.Table{Schema: schema, Name: AccessTable, Keys: []string{"item_table", "item_id"}, Columns: []connect.Column{
		{Name: "item_table", Type: connect.String}, {Name: "item_id", Type: connect.String},
		{Name: "readers", Type: connect.List}, {Name: "limited_to", Type: connect.List},
		{Name: "state", Type: connect.String}, {Name: "note", Type: connect.String, Nullable: true},
		{Name: "read_at", Type: connect.Timestamptz}}}
}

func accessKey(table, id string) map[string]any {
	return map[string]any{"item_table": table, "item_id": id}
}

// PutAccess sends the rights of one item. Anything unclear becomes "nobody".
func (o *Out) PutAccess(ctx context.Context, a Access) error {
	row := accessKey(a.Table, a.ID)
	readers, limited := tidy(a.Readers), tidy(a.LimitedTo)
	if len(limited) == 0 {
		limited = []string{Anyone}
	}
	if a.State != Known && a.State != Partly {
		a.State, readers, limited = Unknown, []string{}, []string{}
	}
	row["readers"], row["limited_to"], row["state"], row["note"] = readers, limited, a.State, Text(a.Note)
	row["read_at"] = Stamp(time.Now())
	return o.Put(ctx, AccessTable, row)
}

func (o *Out) DeleteAccess(ctx context.Context, table, id string) error {
	return o.Delete(ctx, AccessTable, accessKey(table, id))
}

func tidy(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s != "" {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Principal is a person or a group.
type Principal struct {
	ID      string // of the source, stable, not a name or address
	Kind    string // "person" or "group"
	Name    string
	Email   string   // of a person, lower case. The policy service finds the person by it
	Matches []string // for a person: what to compare with readers and limited_to
	State   string
	Note    string
}

// PrincipalsLayout describes the table principals.
func PrincipalsLayout(schema string) connect.Table {
	return connect.Table{Schema: schema, Name: PrincipalsTable, Keys: []string{"principal_id"}, Columns: []connect.Column{
		{Name: "principal_id", Type: connect.String}, {Name: "kind", Type: connect.String},
		{Name: "name", Type: connect.String, Nullable: true}, {Name: "email", Type: connect.String, Nullable: true},
		{Name: "matches", Type: connect.List}, {Name: "state", Type: connect.String},
		{Name: "note", Type: connect.String, Nullable: true}}}
}

// Directory remembers which principals were sent, so that those who left are removed. Only IDs
// are stored; the sums live in memory, and after a restart every row is sent once more.
type Directory struct {
	Sent KeySet `json:"sent"`
	sums map[string]uint64
}

// Sync sends the whole list: new and changed rows, and deletes for those that are gone. Call it
// only with a complete list.
func (d *Directory) Sync(ctx context.Context, o *Out, list []Principal) error {
	if !o.Wants(PrincipalsTable) {
		return nil
	}
	if d.sums == nil {
		d.sums = map[string]uint64{}
	}
	seen := map[string]bool{}
	for _, p := range list {
		if p.State == "" {
			p.State = Known
		}
		matches := []string{}
		if p.Kind == "person" {
			matches = tidy(append(p.Matches, Anyone))
		}
		row := map[string]any{"principal_id": p.ID, "kind": p.Kind, "name": Text(p.Name), "email": Text(p.Email), "matches": matches,
			"state": p.State, "note": Text(p.Note)}
		raw, err := json.Marshal(row)
		if err != nil {
			return err
		}
		h := fnv.New64a()
		_, _ = h.Write(raw)
		seen[p.ID] = true
		if old, ok := d.sums[p.ID]; ok && old == h.Sum64() && o.first == nil {
			continue
		}
		if err := o.Put(ctx, PrincipalsTable, row); err != nil {
			return err
		}
		if o.first == nil { // during a load, connections that were loaded before did not get this row
			d.sums[p.ID] = h.Sum64()
		}
		if err := d.Sent.Add(p.ID); err != nil {
			return err
		}
	}
	for _, id := range d.Sent.All() {
		if !seen[id] {
			if err := o.Delete(ctx, PrincipalsTable, map[string]any{"principal_id": id}); err != nil {
				return err
			}
			if o.first == nil {
				d.Sent.Remove(id)
				delete(d.sums, id)
			}
		}
	}
	return nil
}

// Text turns an empty text into no value.
func Text(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// Stamp writes a time as the contract wants it, or no value for the zero time.
func Stamp(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format("2006-01-02T15:04:05.999999Z")
}
