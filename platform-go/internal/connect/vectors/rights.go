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

// Access says who may see a document: a person who matches an entry of Readers and also an entry
// of Limited. Both lists are sorted and never nil. When one is empty, both are: a search that
// looks at only one of them must not find what nobody may see.
type Access struct{ Readers, Limited []string }

func access(readers, limited []string) Access {
	if len(readers) == 0 || len(limited) == 0 {
		return nobody()
	}
	tidy := func(list []string) []string {
		list = slices.Clone(list)
		slices.Sort(list)
		return slices.Compact(list)
	}
	return Access{Readers: tidy(readers), Limited: tidy(limited)}
}

func nobody() Access { return Access{Readers: []string{}, Limited: []string{}} }

// only is for rights without a second condition.
func only(readers []string) Access { return access(readers, []string{Anyone}) }

// allowed works out who may see the document of a row. What is not known is nobody.
func (d *Dest) allowed(tb *table, r connect.Row, rec Record) (Access, error) {
	switch d.cfg.Rights {
	case RightsEveryone:
		return only([]string{Anyone}), nil
	case RightsColumn:
		return only(listed(r.Values[tb.rights])), nil
	case RightsAccess:
		e, err := readEntry(rec)
		return e.who(), err
	}
	gs, err := readGrants(rec)
	return only(who(gs)), err
}

// rightsID is the record with the rights of a document.
func (d *Dest) rightsID(tb *table, doc string, r connect.Row) string {
	if d.cfg.Rights == RightsAccess {
		return entryID(tb.t.Name, text(r.Key[0]))
	}
	return doc
}

// listed reads a column with rights: a list, a list written as JSON, or names with commas.
func listed(v any) []string {
	out := []string{}
	var names []any
	switch raw := strings.TrimSpace(text(v)); {
	case raw == "":
	case raw[0] == '[':
		if json.Unmarshal([]byte(raw), &names) != nil {
			return out // not readable: nobody
		}
	case raw[0] == '{':
	default:
		for _, n := range strings.Split(raw, ",") {
			names = append(names, n)
		}
	}
	for _, n := range names {
		if s, ok := n.(string); ok && normal(s) != "" {
			out = append(out, normal(s))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// change is a new version of one record with rights.
type change struct {
	rec  Record
	drop bool // nothing is left to keep
	who  Access
	// The document, when the record's id is not the document's.
	table, item string
}

// changeRights stores rights and then copies them onto the pieces; their text is not embedded
// again. The record of a document says which rights its pieces have, so a change that was
// interrupted in between is finished when the batch comes again. refused names rights that the
// store cannot hold; until a person has looked, nobody sees those documents.
func (d *Dest) changeRights(ctx context.Context, rights *Place, list []*change) (refused, err error) {
	if refused, err = d.storeRights(ctx, rights, list); err != nil {
		return refused, err
	}
	no, err := d.showRights(ctx, rights, list)
	return errors.Join(refused, no), err
}

func (d *Dest) storeRights(ctx context.Context, rights *Place, list []*change) (refused, err error) {
	var recs []Record
	var gone []string
	for _, c := range list {
		if c.drop {
			gone = append(gone, c.rec.ID)
		} else {
			recs = append(recs, c.rec)
		}
	}
	if len(recs) > 0 {
		err = d.store.PutRecords(ctx, rights, recs)
	}
	if errors.Is(err, ErrContent) {
		for _, c := range list {
			if c.drop {
				continue
			}
			err = d.store.PutRecords(ctx, rights, []Record{c.rec})
			if errors.Is(err, ErrContent) {
				refused, c.who = err, nobody()
				err = d.store.PutRecords(ctx, rights, []Record{{ID: c.rec.ID, Body: "null"}})
			}
			if err != nil {
				return refused, err
			}
		}
	}
	if err == nil && len(gone) > 0 {
		err = d.store.DropRecords(ctx, rights, gone)
	}
	return refused, err
}

// showRights copies rights onto the pieces of their documents.
func (d *Dest) showRights(ctx context.Context, rights *Place, list []*change) (refused, err error) {
	places, err := d.places(ctx, rights)
	if err != nil {
		return nil, err
	}
	for _, w := range places { // none yet: the first row of a document will take its rights along
		docs := map[string]Access{}
		for _, c := range list {
			if d.cfg.Rights != RightsAccess {
				docs[c.rec.ID] = c.who
			} else if strings.EqualFold(c.table, w.Table) {
				docs[docID(w.Schema, w.Table, []string{c.item})] = c.who
			}
		}
		no, err := d.giveRights(ctx, d.docs(w), docs)
		if refused = errors.Join(refused, no); err != nil {
			return refused, err
		}
	}
	return refused, nil
}

// giveRights brings the lists on the pieces up to date where they differ.
func (d *Dest) giveRights(ctx context.Context, docs *Place, to map[string]Access) (refused, err error) {
	ids := make([]string, 0, len(to))
	for doc := range to {
		ids = append(ids, doc)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	slices.Sort(ids)
	recs, err := d.store.Records(ctx, docs, ids)
	if err != nil {
		return nil, err
	}
	var patches []Patch
	var after []Record
	var states []state
	for _, rec := range recs {
		var s state
		if err := json.Unmarshal([]byte(rec.Body), &s); err != nil {
			return nil, fmt.Errorf("the record of a document in %s cannot be read: %w", docs.Name(), err)
		}
		if s.Gone || s.Pieces == 0 || s.Whole && s.Allowed == hash(to[rec.ID]) {
			continue
		}
		patches = append(patches, Patch{Doc: rec.ID, Pieces: s.Pieces, Access: to[rec.ID]})
		after, states = append(after, rec), append(states, s)
	}
	if len(patches) == 0 {
		return nil, nil
	}
	if err = d.store.Patch(ctx, docs, patches); errors.Is(err, ErrContent) {
		// The old rights must not stay, they may be wider than the new ones.
		for i := range patches {
			err = d.store.Patch(ctx, docs, patches[i:i+1])
			if errors.Is(err, ErrContent) {
				refused, patches[i].Access = err, nobody()
				err = d.store.Patch(ctx, docs, patches[i:i+1])
			}
			if err != nil {
				return refused, err
			}
		}
	}
	if err != nil {
		return refused, err
	}
	for i := range after {
		states[i].Allowed = hash(patches[i].Access)
		raw, _ := json.Marshal(states[i])
		after[i].Body = string(raw)
	}
	return refused, d.store.PutRecords(ctx, docs, after)
}

// where is a table with documents, as it is written in the place with the rights. The rights
// must find it after a restart, before its first row arrives.
type where struct {
	Schema string `json:"schema"`
	Table  string `json:"table"`
}

func (d *Dest) docs(w where) *Place {
	return &Place{Schema: w.Schema, Table: d.named(w.Table), Dims: d.cfg.Dims, Metric: d.cfg.Metric}
}

var placesID = id("note", "documents")

func (d *Dest) places(ctx context.Context, rights *Place) (out []where, err error) {
	recs, err := d.store.Records(ctx, rights, []string{placesID})
	if err != nil || len(recs) == 0 {
		return nil, err
	}
	return out, json.Unmarshal([]byte(recs[0].Body), &out)
}

func (d *Dest) putPlaces(ctx context.Context, rights *Place, list []where) error {
	raw, _ := json.Marshal(list)
	return d.store.PutRecords(ctx, rights, []Record{{ID: placesID, Body: string(raw)}})
}

func (d *Dest) addPlace(ctx context.Context, w where) error {
	list, err := d.places(ctx, d.rights)
	if err != nil || slices.Contains(list, w) {
		return err
	}
	return d.putPlaces(ctx, d.rights, append(list, w))
}

// forgetRights is for a table with rights that was emptied: nobody may see anything.
func (d *Dest) forgetRights(ctx context.Context, rights *Place) error {
	places, err := d.places(ctx, rights)
	if err != nil {
		return err
	}
	for _, w := range places { // the pieces first: if this stops half way, nobody sees more than before
		docs := d.docs(w)
		for from := ""; ; {
			recs, next, err := d.store.Search(ctx, docs, nil, from)
			if err != nil {
				return err
			}
			to := map[string]Access{}
			for _, r := range recs {
				if !isNote(r.ID) {
					to[r.ID] = nobody()
				}
			}
			if refused, err := d.giveRights(ctx, docs, to); err != nil || refused != nil {
				return errors.Join(refused, err)
			}
			if from = next; from == "" {
				break
			}
		}
	}
	if err := d.store.Empty(ctx, rights); err != nil || len(places) == 0 {
		return err
	}
	return d.putPlaces(ctx, rights, places)
}
