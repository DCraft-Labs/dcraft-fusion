package salesforce

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"dcraft/platform/internal/connect/appkit"
)

func (t *shares) countOf(s span) *question {
	return ask("query", "SELECT COUNT() FROM "+t.share+s.where(t.of))
}

// counted answers how many shares are in each range. ok is false when a count was refused, which
// Salesforce does when it takes longer than two minutes.
func (g *source) counted(ctx context.Context, t *shares, spans []span) (n []int, ok bool, err error) {
	asks := make([]*question, len(spans))
	for i, s := range spans {
		asks[i] = t.countOf(s)
	}
	if err := g.together(ctx, asks); err != nil {
		return nil, false, err
	}
	for _, q := range asks {
		one, err := g.number(ctx, q)
		if err != nil {
			if !appkit.Lasting(err) || appkit.Status(err) == 401 {
				return nil, false, fmt.Errorf("counting the shares in %s: %w", t.share, err)
			}
			return nil, false, nil
		}
		n = append(n, one)
	}
	return n, true, nil
}

// compare counts all shares and looks for the records that have fewer or more than expected.
// Salesforce has no feed of removed shares: Change Data Capture has events for custom objects and
// a list of standard ones, in which no table of shares, GroupMember or UserRole stands.
// https://developer.salesforce.com/docs/atlas.en-us.object_reference.meta/object_reference/sforce_api_associated_objects_change_event.htm
func (r *reader) compare(ctx context.Context) error {
	from := time.Now()
	var tables []*shares
	var spans [][]span
	for _, t := range r.sorted() {
		if t.book != nil {
			t.book.settle()
			tables, spans = append(tables, t), append(spans, t.book.split(t.book.whole(), t.pieces))
		}
	}
	if len(tables) == 0 {
		return nil
	}
	have, fine := make([]int, len(tables)), make([]bool, len(tables))
	err := whilst(ctx, r.tick, func(ctx context.Context) error {
		var asks []*question
		at := make([]int, len(tables))
		for i, t := range tables {
			at[i] = len(asks)
			for _, s := range spans[i] {
				asks = append(asks, t.countOf(s))
			}
		}
		if err := r.together(ctx, asks); err != nil {
			return err
		}
		for i, t := range tables {
			fine[i] = true
			for k := range spans[i] {
				n, err := r.number(ctx, asks[at[i]+k])
				if err != nil && (!appkit.Lasting(err) || appkit.Status(err) == 401) {
					return fmt.Errorf("counting the shares in %s: %w", t.share, err)
				}
				if err != nil {
					fine[i] = false
					break
				}
				have[i] += n
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i, t := range tables {
		if !fine[i] {
			if t.pieces *= 4; t.pieces > mostParts {
				t.blind("Salesforce refuses to count them")
			}
			continue
		}
		want := t.off
		for _, s := range spans[i] {
			want += s.want
		}
		if err := r.differs(ctx, t, have[i]-want, from); err != nil {
			return err
		}
	}
	return nil
}

// waiting says whether rights are known to have changed that were not read yet.
func (r *reader) waiting(t *shares) bool {
	return len(t.keys) > 0 || slices.ContainsFunc(t.objects, func(o *object) bool { q := r.queues[o.name]; return q != nil && len(q.rights) > 0 })
}

func (r *reader) differs(ctx context.Context, t *shares, by int, from time.Time) error {
	if by == 0 {
		t.compared, t.misses, t.tried = from, 0, false
		return nil
	}
	for _, o := range t.objects {
		if st := r.st.Objects[o.name]; st != nil && st.Rights.IsZero() { // everything will be read again anyway
			return nil
		}
	}
	waiting := r.waiting(t)
	if waiting && by > 0 { // new records bring new shares, which will be counted when it is their turn
		return nil
	}
	var keys []string
	var many bool
	err := whilst(ctx, r.tick, func(ctx context.Context) (err error) { keys, many, err = r.narrow(ctx, t, waiting); return err })
	if err != nil {
		return err
	}
	if many {
		r.force(t)
		return nil
	}
	if len(keys) == 0 {
		if t.misses++; waiting || t.misses < 3 { // often it is only a share that was made between two questions
			return nil
		}
		t.misses = 0
		if !t.tried {
			t.tried = true
			r.force(t)
			return nil
		}
		slog.Warn("the number of shares differs from what can be read, also after all were read again", "table", t.share, "by", by)
		t.off += by
		return nil
	}
	t.misses = 0
	for part := range slices.Chunk(keys, 200) {
		if err := r.renew(ctx, t, part); err != nil {
			return err
		}
	}
	// Once more, to be sure that this was all.
	t.book.settle()
	all := t.book.split(t.book.whole(), t.pieces)
	return whilst(ctx, r.tick, func(ctx context.Context) error {
		n, ok, err := r.counted(ctx, t, all)
		if err != nil || !ok {
			return err
		}
		left := t.off
		for i, s := range all {
			left += s.want - n[i]
		}
		if left == 0 {
			t.compared = from
		}
		return nil
	})
}

// narrow finds the records whose number of shares is not the expected one. It cuts the table into
// ranges of records, counts each, and goes on with those that differ. A few questions are enough
// for a table with millions of rows. less looks only for records that lost shares.
func (g *source) narrow(ctx context.Context, t *shares, less bool) (keys []string, many bool, err error) {
	var leaves []span
	open := []span{t.book.whole()}
	for {
		var cut []span
		for _, s := range open {
			if s.to-s.from <= leaf {
				leaves = append(leaves, s)
			} else {
				cut = append(cut, t.book.split(s, 5*t.pieces)...)
			}
		}
		if len(cut) == 0 {
			break
		}
		n, ok, err := g.counted(ctx, t, cut)
		if err != nil {
			return nil, false, err
		}
		if !ok {
			return nil, true, nil
		}
		open = nil
		for i, s := range cut {
			if n[i] < s.want || n[i] > s.want && !less {
				open = append(open, s)
			}
		}
		if len(open)+len(leaves) > wide {
			return nil, true, nil
		}
	}
	for _, s := range leaves {
		found := map[string]int{}
		err := g.query(ctx, "query", "SELECT "+t.of+" FROM "+t.share+s.where(t.of), func(page []record) error {
			for _, one := range page {
				if isID(one[t.of]) {
					found[one[t.of]]++
				}
			}
			return nil
		})
		if err != nil {
			return nil, false, fmt.Errorf("the shares in %s: %w", t.share, err)
		}
		known := map[recordID]bool{}
		for id, n := range found {
			known[short(id)] = true
			if was := t.book.get(id); n < was || n > was && !less {
				keys = append(keys, id)
			}
		}
		for _, e := range t.book.rows[s.from:s.to] {
			if !known[e.id] {
				keys = append(keys, string(e.id[:])) // the short form of an ID is accepted everywhere
			}
		}
	}
	slices.Sort(keys)
	return keys, false, nil
}
