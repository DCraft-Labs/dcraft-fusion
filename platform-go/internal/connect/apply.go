package connect

import (
	"context"
	"slices"
	"unsafe"

	"dcraft/platform/internal/connect/spread"
	"dcraft/platform/internal/contract"
)

// askedAtOnce is how many rows the guard is asked about at once.
const askedAtOnce = 20_000

// collected are the newest rows of a batch for one table.
type collected struct {
	last    map[string]kept
	order   []string
	broken  map[string]kept // by the data contract
	misfits int
}

func (d *delivery) apply(ctx context.Context, es []entry) error {
	t, err := d.target(ctx, es[0])
	if err != nil {
		return err
	}
	c := &collected{last: map[string]kept{}}
	d.last = c.last
	for from := 0; from < len(es); {
		to, n := from+1, len(es[from].msg.Events)
		for to < len(es) && n < askedAtOnce && alike(&es[from], &es[to]) {
			n += len(es[to].msg.Events)
			to++
		}
		if err := d.collect(ctx, t, es[from:to], c); err != nil {
			return err
		}
		from = to
	}
	rows := make([]Row, 0, len(c.order))
	for _, k := range c.order {
		rows = append(rows, c.last[k].row)
	}
	if !es[0].again {
		if err := d.arrived(ctx, t.ref(), withBroken(rows, c.broken)); err != nil {
			return err
		}
	}
	if rows, err = d.people.keepOut(ctx, t.Target, rows); err != nil {
		return err
	}
	if rows, err = d.transform(ctx, t, rows); err != nil {
		return err
	}
	if c.misfits > 0 {
		d.alert(ctx, "sink_misfit", "warning", "Values did not fit their column",
			"The rows were written with these fields empty. The original text is in "+Misfits+" of "+t.ref()+".", c.misfits)
	}
	if err := d.put(ctx, t.out, rows); err != nil {
		return err
	}
	return d.brokenAside(ctx, t, c.broken)
}

// alike tells whether the guard treats the rows of two messages in the same way.
func alike(a, b *entry) bool {
	return a.again == b.again && a.msg.Snapshot == b.msg.Snapshot && a.msg.SourceSchema == b.msg.SourceSchema && a.msg.SourceTable == b.msg.SourceTable
}

// collect adds the rows of neighbouring messages that are alike.
func (d *delivery) collect(ctx context.Context, t *table, es []entry, c *collected) error {
	var replaced []bool // by a change that came before the loaded row
	if !es[0].again {   // for a letter this was done when it came the first time
		var err error
		if replaced, err = d.guardedBy(ctx, es); err != nil {
			return err
		}
	}
	var all []kept
	for i := range es {
		for n := range es[i].msg.Events {
			all = append(all, kept{from: &es[i], event: &es[i].msg.Events[n]})
		}
	}
	type result struct {
		key  string
		miss int
		err  error
	}
	made, at := make([]result, len(all)), t.places()
	spread.Each(len(all), perWorker, func(i int) {
		if replaced != nil && replaced[i] {
			return
		}
		k, m := &all[i], &made[i]
		if k.row, m.miss, m.err = rowAt(t.Target, at, k.from.msg.Epoch, k.event); m.err == nil {
			m.key = keyText(k.row.Key)
		}
	})
	var why error
	var bad []contractEvent
	for i, k := range all {
		if replaced == nil || !replaced[i] {
			if m := made[i]; m.err != nil {
				why, bad = m.err, append(bad, *k.event)
			} else {
				c.misfits += m.miss
				d.keepRow(m.key, k, c)
			}
		}
		if len(bad) > 0 && (i+1 == len(all) || all[i+1].from != k.from) { // which rows they are is not known
			if err := d.changesAside(ctx, *k.from, bad, nil, why); err != nil {
				return err
			}
			bad = nil
		}
	}
	return nil
}

func (d *delivery) keepRow(key string, k kept, c *collected) {
	if len(d.found.aside) > 0 && !k.from.again && d.found.aside[unsafe.SliceData(k.event.After)] != "" {
		c.broken = addKept(c.broken, key, k)
		return
	}
	delete(c.broken, key)
	if _, seen := c.last[key]; !seen {
		c.order = append(c.order, key)
	}
	c.last[key] = k
}

// guardedBy takes out the changes from before the table was emptied and notes the live ones. For loaded rows it
// tells which of them a live change has replaced already.
func (d *delivery) guardedBy(ctx context.Context, es []entry) ([]bool, error) {
	name, loaded := guardName(es[0].msg), es[0].msg.Snapshot
	open, err := d.guard.isOpen(ctx)
	if err != nil || !open && !loaded {
		return nil, err
	}
	at, err := d.guard.emptiedAt(ctx, name)
	if err != nil {
		return nil, err
	}
	var keys []string
	for i := range es {
		m := &es[i].msg
		m.Events = at.since(m.Epoch, m.Events)
		for _, ev := range m.Events {
			keys = append(keys, string(ev.PK))
		}
	}
	if !loaded {
		return nil, d.guard.changed(ctx, name, keys)
	}
	return d.guard.replaced(ctx, name, keys)
}

// since leaves out the events from before the table was emptied.
func (at place) since(epoch uint64, events []contract.Event) []contract.Event {
	if at == (place{}) {
		return events
	}
	return slices.DeleteFunc(events, func(e contract.Event) bool {
		return e.Pos != (contract.Pos{}) && place{epoch, e.Pos}.before(at)
	})
}
