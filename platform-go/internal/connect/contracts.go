package connect

// Data contracts in this writer (contracts_list.go): rows that break one are counted, set aside, or hold the
// connection until a person decided. The rows are judged as they came, before the transform steps. A letter that a
// person sends again is not checked.

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"unsafe"

	"dcraft/platform/internal/contract"
)

func newContracts(d *delivery) *contractList {
	return newContractList(d.conn, func(ctx context.Context, method, path string, in, out any) error {
		_, err := d.w.CP.Do(ctx, method, path, nil, in, out)
		return err
	})
}

// checked is what the contracts say about one batch.
type checked struct {
	all   []judged
	aside map[*byte]string // why a change is set aside, by the start of its row
}

// check returns the batch when it has to wait. Then it waits a little before it returns.
func (d *delivery) check(ctx context.Context, batch []entry) ([]entry, error) {
	d.found = checked{}
	var held []heldRule
	for i := range batch {
		e := &batch[i]
		if e.lost || e.err != nil || e.msg.Type != contract.TypeRows {
			continue
		}
		name := e.msg.DestSchema + "." + e.msg.DestTable
		if d.contracts.table(name) == nil {
			continue
		}
		ok, err := d.contracts.agreed(ctx, name, e.msg.SchemaID)
		if err != nil {
			return nil, err
		}
		t := d.contracts.table(name)
		if t == nil {
			continue
		}
		if !ok {
			held = append(held, heldRule{t.ID, schemaRule, int64(len(e.msg.Events))})
		}
		j := t.judge(len(e.msg.Events), func(i int) string { return rowText(&e.msg.Events[i]) })
		held, d.found.all = append(held, j.held()...), append(d.found.all, j)
		for _, r := range j.aside {
			if d.found.aside == nil {
				d.found.aside = map[*byte]string{}
			}
			d.found.aside[unsafe.SliceData(e.msg.Events[r.at].After)] = t.why(r.rule)
		}
	}
	if len(held) == 0 {
		d.contracts.goOn(ctx)
		return nil, nil
	}
	d.contracts.hold(ctx, sumHeld(held))
	return batch, nil
}

func rowText(ev *contractEvent) string {
	if ev.Op == "DELETE" || len(ev.After) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(ev.After), len(ev.After))
}

// sumHeld has every rule once, always in the same order.
func sumHeld(held []heldRule) (out []heldRule) {
	slices.SortStableFunc(held, func(a, b heldRule) int { return strings.Compare(a.Contract+a.Rule, b.Contract+b.Rule) })
	for _, h := range held {
		if n := len(out); n > 0 && out[n-1].Contract == h.Contract && out[n-1].Rule == h.Rule {
			out[n-1].Rows += h.Rows
		} else {
			out = append(out, h)
		}
	}
	return out
}

// brokenAside sets changes aside that broke the contract, after everything older was written. rows are the newest
// changes of their keys.
func (d *delivery) brokenAside(ctx context.Context, t *table, broken map[string]kept) error {
	if len(broken) == 0 {
		return nil
	}
	rows := make([]Row, 0, len(broken))
	for _, k := range slices.Sorted(maps.Keys(broken)) {
		rows = append(rows, broken[k].row)
	}
	rows, err := d.people.keepOut(ctx, t.Target, rows)
	if err != nil {
		return err
	}
	type group struct {
		from *entry
		why  string
	}
	type letter struct {
		events []contractEvent
		keys   []string
	}
	letters := map[group]*letter{}
	var order []group
	var gone []Row // they belong to an erased person now: they must go, not wait
	for _, r := range rows {
		k := broken[keyText(r.Key)]
		if r.Delete {
			gone = append(gone, r)
			continue
		}
		g := group{k.from, d.found.aside[unsafe.SliceData(k.event.After)]}
		if letters[g] == nil {
			letters[g], order = &letter{}, append(order, g)
		}
		letters[g].events, letters[g].keys = append(letters[g].events, *k.event), append(letters[g].keys, keyHash(r.Key))
	}
	if len(gone) > 0 {
		if gone, err = d.transform(ctx, t, gone); err != nil {
			return err
		}
		if err = d.put(ctx, t.out, gone); err != nil {
			return err
		}
	}
	for _, g := range order {
		if err := d.changesAside(ctx, *g.from, letters[g].events, letters[g].keys, errors.New(g.why)); err != nil {
			return err
		}
	}
	return nil
}

func addKept(m map[string]kept, key string, k kept) map[string]kept {
	if m == nil {
		m = map[string]kept{}
	}
	m[key] = k
	return m
}

func withBroken(rows []Row, broken map[string]kept) []Row {
	if len(broken) == 0 {
		return rows
	}
	all := slices.Clone(rows)
	for _, b := range broken {
		all = append(all, b.row)
	}
	return all
}
