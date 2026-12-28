package main

// Data contracts on the way into the lake (contracts_list.go): rows that break one are counted, set aside, or hold
// the connection until a person decided. A message that a person sends again is not checked.

import (
	"context"
	"log"
	"slices"
	"strings"
	"time"
)

// openContracts returns nil when the sink runs without a control plane.
func openContracts(ctx context.Context, cp *controlPlane, conn string, onError func(error)) *contractList {
	if cp == nil {
		return nil
	}
	c := newContractList(conn, func(ctx context.Context, method, path string, in, out any) error {
		_, err := cp.do(ctx, method, path, in, out)
		return err
	})
	for wait := time.Second; ; wait = min(2*wait, 30*time.Second) {
		err := c.first(ctx)
		if err == nil {
			break
		}
		onError(err)
		log.Printf("conn %s: %v -- retrying in %v", conn, err, wait)
		time.Sleep(wait)
	}
	go c.follow(ctx)
	return c
}

// filter returns when the batch may be written, without the rows that were set aside.
func (c *contractList) filter(ctx context.Context, b *Batch, onError func(error)) {
	if c == nil || b.replay != nil || len(b.Tables) == 0 {
		return
	}
	for ctx.Err() == nil {
		all, held, err := c.check(ctx, b)
		if err != nil {
			onError(err)
			log.Printf("conn %s: %v -- trying again", c.conn, err)
			time.Sleep(c.wait)
			continue
		}
		if len(held) > 0 {
			c.hold(ctx, held)
			continue
		}
		c.goOn(ctx)
		found := make([]judged, 0, len(all))
		for name, j := range all {
			found = append(found, j)
			b.setRowsAside(name, j)
		}
		c.count(found)
		return
	}
}

func (c *contractList) check(ctx context.Context, b *Batch) (map[string]judged, []heldRule, error) {
	var all map[string]judged
	var held []heldRule
	for name, tb := range b.Tables {
		if c.table(name) == nil {
			continue
		}
		ok, err := c.agreed(ctx, name, tb.SchemaID)
		if err != nil {
			return nil, nil, err
		}
		t := c.table(name)
		if t == nil {
			continue
		}
		if !ok {
			held = append(held, heldRule{t.ID, schemaRule, int64(len(tb.Events))})
		}
		j := t.judge(len(tb.Events), func(i int) string {
			if e := &tb.Events[i]; e.Op != 'D' {
				return tb.after(*e)
			}
			return ""
		})
		held = append(held, j.held()...)
		if all == nil {
			all = map[string]judged{}
		}
		all[name] = j
	}
	slices.SortFunc(held, func(a, b heldRule) int { return strings.Compare(a.Contract+a.Rule, b.Contract+b.Rule) })
	return all, held, nil
}

// setRowsAside turns rows into dead letters. A row that changed again in the same batch needs none.
func (b *Batch) setRowsAside(name string, j judged) {
	if len(j.aside) == 0 {
		return
	}
	tb := b.Tables[name]
	bad := make(map[int]int32, len(j.aside))
	for _, r := range j.aside {
		bad[r.at] = r.rule
	}
	newest := make(map[string]int, len(bad)) // of the keys concerned
	for i := range bad {
		newest[tb.Events[i].PK] = -1
	}
	for i := range tb.Events {
		e := &tb.Events[i]
		at, ours := newest[e.PK]
		if ours && (at < 0 || !(e.Snap && !tb.Events[at].Snap)) { // a loaded row is never newer than a change
			newest[e.PK] = i
		}
	}
	type group struct {
		task int32
		rule int32
	}
	letters := map[group][]Event{}
	kept := make([]Event, 0, len(tb.Events)-len(bad))
	for i, e := range tb.Events {
		rule, hit := bad[i]
		if !hit {
			kept = append(kept, e)
		} else if newest[e.PK] == i {
			letters[group{e.Task, rule}] = append(letters[group{e.Task, rule}], e)
		}
	}
	tb.Events = kept
	for g, rows := range letters {
		l := deadLetter{entry: tb.Entries[g.task], table: name, reason: j.table.why(g.rule), message: excerpt(tb.Raws[g.task], rows)}
		for i := range rows {
			if m := rows[i].mark(); m.Compare(l.mark) > 0 {
				l.mark = m
			}
		}
		b.aside = append(b.aside, l)
	}
}
