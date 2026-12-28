package salesforce

import (
	"context"
	"fmt"
	"slices"
	"time"

	"dcraft/platform/internal/connect/appkit"
)

// pass reads all shares of a table and all records that hang on it, in the background. The main
// goroutine sends the rows between its polls. What it reads itself meanwhile is newer, so it
// notes those records, and the pass does not touch them.
type pass struct {
	share   string // the table of shares, or "" for objects without one
	plan    plan
	objects []*object
	plans   map[string]plan
	from    time.Time
	parts   chan part
	stop    context.CancelFunc
	ended   chan struct{}

	who  map[string][]string // record to who has shares of it. Complete before the first part
	over bool
	keys map[string]int  // records whose shares were read again meanwhile
	done map[string]bool // records whose rights were sent meanwhile
}

type part struct {
	o    *object
	rows []record
	err  error
	end  bool
}

func (r *reader) start(ctx context.Context, objects []*object) {
	ctx, stop := context.WithCancel(ctx)
	p := &pass{objects: objects, plans: map[string]plan{}, from: time.Now(), parts: make(chan part, 4), stop: stop, ended: make(chan struct{}),
		who: map[string][]string{}, keys: map[string]int{}, done: map[string]bool{}}
	for _, o := range objects {
		p.plans[o.name] = r.plans[o.name]
	}
	p.plan = r.plans[objects[0].name]
	p.share = p.plan.share
	r.pass = p
	go func() {
		defer close(p.ended)
		err := appkit.Calm(func() error { return p.read(ctx, r.source) })()
		select {
		case p.parts <- part{err: err, end: true}:
		case <-ctx.Done():
		}
	}()
}

// drop gives up a pass, for example because the rules changed under it.
func (r *reader) drop() {
	if r.pass != nil {
		r.pass.stop()
		<-r.pass.ended
		r.pass = nil
	}
}

func (p *pass) read(ctx context.Context, g *source) error {
	if p.share != "" {
		count, same := 0, map[string]string{} // each ID is held once
		err := g.scan(ctx, p.share, []string{"Id", p.plan.of, "UserOrGroupId", p.plan.level}, nil, nil, nil, func(s record) error {
			if count++; count > tooMany || !isID(s[p.plan.of]) {
				return nil
			}
			who := p.plan.giver(s)
			if known, ok := same[who]; ok {
				who = known
			} else {
				same[who] = who
			}
			p.who[s[p.plan.of]] = append(p.who[s[p.plan.of]], who)
			return nil
		})
		if err != nil {
			return fmt.Errorf("the shares in %s: %w", p.share, err)
		}
		if p.over = count > tooMany; p.over {
			p.who = nil
		}
	}
	for _, o := range p.objects {
		var rows []record
		send := func() error {
			select {
			case p.parts <- part{o: o, rows: rows}:
				rows = nil
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		err := g.scan(ctx, o.name, p.plans[o.name].fields(), nil, nil, nil, func(rec record) error {
			if rows = append(rows, rec); len(rows) < 500 {
				return nil
			}
			return send()
		})
		if err != nil {
			return err
		}
		if err := send(); err != nil {
			return err
		}
	}
	return nil
}

// due lists objects whose rights must all be read: after a start, after a change of the sharing
// model, and from time to time to be safe.
func (r *reader) due() []*object {
	if !r.out.Copied(appkit.AccessTable) {
		return nil
	}
	need := func(o *object) bool {
		st, t := r.st.Objects[o.name], r.tables[r.plans[o.name].share]
		return st != nil && !st.Again && (st.Plan != r.plans[o.name].mark() || time.Since(st.Rights) > r.rights || t != nil && t.compared.IsZero())
	}
	for _, o := range r.objects {
		if need(o) {
			if t := r.tables[r.plans[o.name].share]; t != nil {
				return slices.DeleteFunc(slices.Clone(t.objects), func(o *object) bool { return r.st.Objects[o.name] == nil })
			}
			return []*object{o}
		}
	}
	return nil
}

// compareAll works on a complete reading for some time.
func (r *reader) compareAll(ctx context.Context, d time.Duration) error {
	if r.pass == nil && r.budget.wait() == 0 {
		if objects := r.due(); len(objects) > 0 {
			r.start(ctx, objects)
		}
	}
	if r.pass == nil {
		return r.watch.crowd.Sleep(ctx, d)
	}
	return r.receive(ctx, d)
}

// rightsOf reads and sends the rights of all records of one object.
func (r *reader) rightsOf(ctx context.Context, o *object) error {
	r.drop()
	for {
		r.start(ctx, []*object{o})
		for r.pass != nil {
			if err := r.receive(ctx, time.Second); err != nil {
				return err
			}
			if err := r.between(ctx); err != nil {
				return err
			}
		}
		st := r.st.Objects[o.name]
		if st == nil || st.Plan == r.plans[o.name].mark() {
			return nil
		}
	}
}

// receive sends what the pass has read, until the time is over or the pass is complete.
func (r *reader) receive(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	p := r.pass
	for r.pass == p {
		for _, o := range p.objects {
			if r.plans[o.name] != p.plans[o.name] { // another sharing model: begin again
				r.drop()
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		case one := <-p.parts:
			if one.err != nil {
				return one.err
			}
			if one.end {
				r.finish(p)
				return nil
			}
			use := p.plans[one.o.name]
			if p.over {
				use = plan{why: tooManyShares}
			}
			for _, rec := range one.rows {
				if p.done[rec["Id"]] {
					continue
				}
				if err := r.sendAccess(ctx, r.access(one.o, use, rec["Id"], rec[use.by], p.who[rec[use.by]])); err != nil {
					return err
				}
			}
			if err := r.tick(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}

// finish takes over what the pass has learned.
func (r *reader) finish(p *pass) {
	r.pass = nil
	p.stop()
	for _, o := range p.objects {
		if st := r.st.Objects[o.name]; st != nil {
			st.Plan, st.Rights = p.plans[o.name].mark(), p.from
		}
	}
	t := r.tables[p.share]
	if t == nil {
		return
	}
	if t.over, t.off, t.misses, t.book = p.over, 0, 0, nil; p.from.After(t.compared) {
		t.compared = p.from
	}
	if p.over {
		return
	}
	t.book = &ledger{}
	for id, who := range p.who {
		t.book.rows = append(t.book.rows, entry{short(id), uint32(len(who))})
	}
	slices.SortFunc(t.book.rows, func(a, b entry) int { return compareID(a.id, b.id) })
	for id, n := range p.keys {
		t.book.set(id, n)
	}
}
