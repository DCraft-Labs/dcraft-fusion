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

// grants are the columns of a table with rights in which one row says that one person, group or
// domain may see one document.
type grants struct {
	key  []int // in Target.Keys: the key of the document
	who  int
	kind int // -1 when there is no such column
}

func (d *Dest) understandGrants(t *connect.Target) (*grants, error) {
	g := &grants{who: column(t, d.cfg.Grantee), kind: -1}
	if g.who < 0 {
		return nil, fmt.Errorf("it has no column %s with the people who may see a document", d.cfg.Grantee)
	}
	if d.cfg.GranteeType != "" {
		if g.kind = column(t, d.cfg.GranteeType); g.kind < 0 {
			return nil, fmt.Errorf("it has no column %s with the type of the grantee", d.cfg.GranteeType)
		}
	}
	for _, name := range d.cfg.DocumentKey {
		at := keyColumn(t, name)
		if at < 0 {
			// A deleted row brings only its key. Without the document in it, a right that was
			// taken away could not be found.
			return nil, fmt.Errorf("its key must contain the column %s, or rights that are taken away would stay", name)
		}
		g.key = append(g.key, at)
	}
	return g, nil
}

func keyColumn(t *connect.Target, name string) int {
	return slices.IndexFunc(t.Keys, func(k string) bool { return strings.EqualFold(k, name) })
}

// grant is one row of the table with the rights, kept in the record of its document.
type grant struct {
	Row string `json:"i"` // hash of the row's key
	Who string `json:"w,omitempty"`
	moment
	Gone bool `json:"g,omitempty"` // stays for a week, so that an older change cannot bring it back
}

const keepGone = int64(7 * 24 * 3600 * 1000)

func readGrants(rec Record) (out []grant, err error) {
	if rec.Body == "" {
		return nil, nil
	}
	if err = json.Unmarshal([]byte(rec.Body), &out); err != nil {
		return nil, fmt.Errorf("the record with the rights of a document cannot be read: %w", err)
	}
	return out, nil
}

// who may see a document, sorted. Never nil.
func who(gs []grant) []string {
	out := []string{}
	for _, g := range gs {
		if !g.Gone && g.Who != "" {
			out = append(out, g.Who)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// grantee writes a person or group the way a search has to ask for it: "user:ann@example.com",
// "group:sales@example.com", "domain:example.com", "anyone".
func grantee(kind, name string) string {
	switch {
	case kind == "":
		return name
	case name == "" && kind != Anyone:
		return "" // a right for nobody in particular counts for nobody
	case kind == Anyone:
		return Anyone
	}
	return kind + ":" + name
}

// name is the grantee without its type.
func (g *grants) name(who string) string {
	if g.kind < 0 {
		return who
	}
	return who[strings.Index(who, ":")+1:]
}

func (d *Dest) applyGrants(ctx context.Context, tb *table, rows []connect.Row) (refused, err error) {
	doc, err := d.documents(ctx, tb.place)
	if err != nil {
		return refused, err
	}
	byDoc := map[string][]connect.Row{}
	var ids []string
	for _, r := range rows {
		key := make([]string, len(tb.grants.key))
		for i, at := range tb.grants.key {
			key[i] = text(r.Key[at])
		}
		doc := docID(doc.Schema, doc.Table, key)
		if byDoc[doc] == nil {
			ids = append(ids, doc)
		}
		byDoc[doc] = append(byDoc[doc], r)
	}
	for _, part := range Batches(ids, docsAtOnce) {
		recs, err := d.records(ctx, tb.place, part)
		if err != nil {
			return refused, err
		}
		var list []*change
		for _, doc := range part {
			gs, err := readGrants(recs[doc])
			if err != nil {
				return refused, err
			}
			for _, r := range byDoc[doc] {
				gs = mergeGrant(tb, gs, r)
			}
			list = append(list, d.grantsChange(tb, doc, gs))
		}
		no, err := d.changeRights(ctx, tb.place, list)
		if err != nil {
			return refused, err
		}
		refused = errors.Join(refused, no)
	}
	return refused, nil
}

func mergeGrant(tb *table, gs []grant, r connect.Row) []grant {
	next := grant{Row: hash(texts(r.Key))[:12], moment: when(r), Gone: r.Delete}
	next.Load = tb.mark
	if !r.Delete {
		kind := ""
		if tb.grants.kind >= 0 {
			if kind = normal(r.Values[tb.grants.kind]); kind == "" {
				kind = "unknown"
			}
		}
		next.Who = grantee(kind, normal(r.Values[tb.grants.who]))
	}
	at := slices.IndexFunc(gs, func(g grant) bool { return g.Row == next.Row })
	switch {
	case at < 0:
		gs = append(gs, next)
	case next.before(gs[at].moment):
		if !r.Delete && tb.mark != "" {
			gs[at].Load = tb.mark
		}
	default:
		gs[at] = next
	}
	newest := int64(0)
	for _, g := range gs {
		newest = max(newest, g.TS)
	}
	return slices.DeleteFunc(gs, func(g grant) bool { return g.Gone && (g.TS == 0 || g.TS < newest-keepGone) })
}

func (d *Dest) grantsChange(tb *table, doc string, gs []grant) *change {
	raw, _ := json.Marshal(gs)
	c := &change{rec: Record{ID: doc, Body: string(raw)}, drop: len(gs) == 0, who: only(who(gs))}
	for _, w := range who(gs) {
		c.rec.Find = append(c.rec.Find, token(d.cfg.Grantee, tb.grants.name(w)))
	}
	return c
}

// documents returns the table that the rights are about, as its name is written there.
func (d *Dest) documents(ctx context.Context, rights *Place) (where, error) {
	list, err := d.places(ctx, rights)
	if err != nil {
		return where{}, err
	}
	if len(list) > 0 {
		return list[0], nil
	}
	if s, t, both := strings.Cut(d.cfg.Documents, "."); both {
		return where{s, t}, nil
	}
	return where{rights.Schema, d.cfg.Documents}, nil
}

// withoutGrants takes people out of a record. count is how many rows that were.
func (d *Dest) withoutGrants(tb *table, rec Record, people []string) (c *change, count int64, err error) {
	gs, err := readGrants(rec)
	if err != nil {
		return nil, 0, err
	}
	gs = slices.DeleteFunc(gs, func(g grant) bool {
		if g.Who != "" && slices.Contains(people, tb.grants.name(g.Who)) {
			count++
			return true
		}
		return false
	})
	return d.grantsChange(tb, rec.ID, gs), count, nil
}
