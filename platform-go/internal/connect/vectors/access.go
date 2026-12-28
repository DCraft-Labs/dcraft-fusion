package vectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"dcraft/platform/internal/connect"
)

// The app sources (Google Drive, SharePoint, Jira, Salesforce) send their rights in one table
// with one row per document, for all of their other tables. item_table and item_id name the
// document. A person may see it who matches an entry of readers and also one of limited_to.
const (
	itemTable = "item_table"
	itemID    = "item_id"
	readers   = "readers"
	limitedTo = "limited_to"
	stateIs   = "state" // known, partly (entries are missing), or unknown
)

type accessColumns struct {
	table, item             int // in Target.Keys
	readers, limited, state int
}

func understandAccess(t *connect.Target) (*accessColumns, error) {
	a := &accessColumns{table: keyColumn(t, itemTable), item: keyColumn(t, itemID),
		readers: column(t, readers), limited: column(t, limitedTo), state: column(t, stateIs)}
	if a.table < 0 || a.item < 0 || len(t.Keys) != 2 {
		return nil, fmt.Errorf("its key must be %s and %s", itemTable, itemID)
	}
	if a.readers < 0 || a.limited < 0 || a.state < 0 {
		return nil, fmt.Errorf("it needs the columns %s, %s and %s, as the app sources send them. For other tables choose \"table\"", readers, limitedTo, stateIs)
	}
	return a, nil
}

// entry is a row of that table, as it is kept.
type entry struct {
	Table string `json:"n"`
	Item  string `json:"k"`
	moment
	Gone    bool     `json:"g,omitempty"` // stays, so that an older change cannot bring it back
	Readers []string `json:"r,omitempty"`
	Limited []string `json:"l,omitempty"`
}

func (e entry) who() Access { return access(e.Readers, e.Limited) }

func entryID(table, item string) string { return id("access", strings.ToLower(table), item) }

func readEntry(rec Record) (e entry, err error) {
	if rec.Body == "" {
		return e, nil
	}
	if err = json.Unmarshal([]byte(rec.Body), &e); err != nil {
		return entry{}, fmt.Errorf("the record with the rights of a document cannot be read: %w", err)
	}
	return e, nil
}

// exact reads a list of names as they are: the source says that they must be compared letter by
// letter. What is not a list is nobody.
func exact(v any) (out []string) {
	var names []any
	if json.Unmarshal([]byte(text(v)), &names) != nil {
		return nil
	}
	for _, n := range names {
		if s, ok := n.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (a *accessColumns) read(r connect.Row) entry {
	e := entry{Table: text(r.Key[a.table]), Item: text(r.Key[a.item]), moment: when(r), Gone: r.Delete}
	if r.Delete {
		return e
	}
	if s := normal(r.Values[a.state]); s == "known" || s == "partly" {
		who := access(exact(r.Values[a.readers]), exact(r.Values[a.limited]))
		e.Readers, e.Limited = who.Readers, who.Limited
	}
	return e
}

func (e entry) change() *change {
	raw, _ := json.Marshal(e)
	c := &change{rec: Record{ID: entryID(e.Table, e.Item), Body: string(raw)}, who: e.who(), table: e.Table, item: e.Item}
	for _, name := range slices.Concat(c.who.Readers, c.who.Limited) {
		if t := token(readers, normal(name)); name != Anyone && !slices.Contains(c.rec.Find, t) {
			c.rec.Find = append(c.rec.Find, t)
		}
	}
	return c
}

func (d *Dest) applyAccess(ctx context.Context, tb *table, rows []connect.Row) (refused, err error) {
	late := 0
	for _, part := range Batches(rows, docsAtOnce) {
		ids := make([]string, len(part))
		for i, r := range part {
			ids[i] = entryID(text(r.Key[tb.access.table]), text(r.Key[tb.access.item]))
		}
		recs, err := d.records(ctx, tb.place, ids)
		if err != nil {
			return refused, err
		}
		list := make([]*change, 0, len(part))
		for i, r := range part {
			old, err := readEntry(recs[ids[i]])
			if err != nil {
				return refused, err
			}
			if when(r).before(old.moment) {
				late++
				if !r.Delete && tb.mark != "" && old.Load != tb.mark {
					old.Load = tb.mark
					list = append(list, old.change())
				}
				continue
			}
			e := tb.access.read(r)
			e.Load = tb.mark
			list = append(list, e.change())
		}
		no, err := d.changeRights(ctx, tb.place, list)
		if err != nil {
			return refused, err
		}
		refused = errors.Join(refused, no)
	}
	if late > 0 {
		d.log.Warn("changes were left out because the store has newer ones", "table", ref(tb.t), "count", late)
	}
	return refused, nil
}

// withoutPeople takes people out of both lists of a record.
func withoutPeople(rec Record, people []string) (*change, int64, error) {
	e, err := readEntry(rec)
	if err != nil {
		return nil, 0, err
	}
	gone := func(name string) bool { return name != Anyone && slices.Contains(people, normal(name)) }
	e.Readers, e.Limited = slices.DeleteFunc(e.Readers, gone), slices.DeleteFunc(e.Limited, gone)
	who := e.who()
	e.Readers, e.Limited = who.Readers, who.Limited
	return e.change(), 1, nil
}
