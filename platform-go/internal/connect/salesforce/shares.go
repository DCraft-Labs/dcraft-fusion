package salesforce

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/connect/appkit"
)

// shares is a table of shares and what is known about it. Objects that are controlled by a parent
// use the table of the parent, so several objects can hang on one table.
type shares struct {
	plan     // share, of, level and bosses are the same for all its objects
	objects  []*object
	shared   time.Time            // changed shares were read up to here
	seen     map[string]time.Time // share to its last change, within the overlap
	keys     map[string]bool      // records whose shares changed: what hangs on them needs new rights
	book     *ledger              // nil: not known, so removed shares are only found by reading everything
	pieces   int                  // the table is counted in so many parts, because a large count takes too long
	misses   int                  // comparisons in a row that found nothing although the numbers differ
	tried    bool                 // and everything was read again because of that
	off      int                  // a difference that also a complete reading left
	compared time.Time            // no removal before this is missing
	over     bool                 // there are more shares than can be held
	asked    *question
}

const (
	leaf      = 300 // records in a range that is read instead of cut further
	wide      = 60  // ranges with differences; with more, reading everything is cheaper
	mostParts = 64
	mostKeys  = 100_000
)

func (t *shares) count(p *pass, id string, n int) {
	if !isID(id) {
		return
	}
	if t.book != nil {
		t.book.set(id, n)
	}
	if p != nil && p.share == t.share {
		p.keys[id] = n
	}
}

// arrange sorts the objects by their tables of shares, after the rules or layouts changed.
func (r *reader) arrange() {
	old := r.tables
	r.tables = map[string]*shares{}
	if !r.out.Copied(appkit.AccessTable) {
		return
	}
	for _, o := range r.objects {
		p := r.plans[o.name]
		if p.share == "" || p.why != "" || p.public {
			continue
		}
		t := r.tables[p.share]
		if t == nil {
			if t = old[p.share]; t == nil {
				t = &shares{plan: p, pieces: 1, keys: map[string]bool{}, seen: map[string]time.Time{}}
			}
			t.objects = nil
			r.tables[p.share] = t
		}
		t.objects = append(t.objects, o)
		if st := r.st.Objects[o.name]; st != nil && (t.shared.IsZero() || old[p.share] == nil && st.Shared.Before(t.shared)) {
			t.shared = st.Shared
		}
	}
}

func (r *reader) sorted() []*shares {
	out := slices.Collect(maps.Values(r.tables))
	slices.SortFunc(out, func(a, b *shares) int { return strings.Compare(a.share, b.share) })
	return out
}

// planFor is the plan of an object, or "nobody" when its shares cannot be held.
func (r *reader) planFor(o *object) plan {
	p := r.plans[o.name]
	if t := r.tables[p.share]; t != nil && t.over {
		return plan{why: tooManyShares}
	}
	return p
}

// rightsUntil brings the rights of what changed. Removed shares are looked for in every poll,
// also when there is more to do than time.
func (r *reader) rightsUntil(ctx context.Context, now, end time.Time) error {
	for _, t := range r.sorted() {
		if err := r.changedShares(ctx, t, now); err != nil {
			return err
		}
	}
	if err := r.moved(ctx); err != nil {
		return err
	}
	for _, t := range r.sorted() {
		for len(t.keys) > 0 {
			if err := r.renew(ctx, t, some(t.keys, 200)); err != nil {
				return err
			}
			if time.Now().After(end) {
				break
			}
		}
	}
	for _, o := range slices.Clone(r.objects) {
		for q := r.queues[o.name]; q != nil && len(q.rights) > 0; {
			if err := r.grant(ctx, o, q); err != nil {
				return err
			}
			if time.Now().After(end) {
				break
			}
		}
	}
	for _, t := range r.sorted() { // records that were new may have others hanging on them
		for len(t.keys) > 0 && time.Now().Before(end) {
			if err := r.renew(ctx, t, some(t.keys, 200)); err != nil {
				return err
			}
		}
	}
	if err := r.out.Flush(ctx); err != nil {
		return err
	}
	return r.compare(ctx)
}

func some(set map[string]bool, n int) []string {
	out := make([]string, 0, min(n, len(set)))
	for k := range set {
		if len(out) == n {
			break
		}
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// changedShares notes for which records shares were added or changed. With queryAll Salesforce
// also tells of removed shares for as long as it keeps them, which it does not promise.
func (r *reader) changedShares(ctx context.Context, t *shares, now time.Time) error {
	if t.asked == nil { // its table is new
		return nil
	}
	many := false
	err := r.pages(ctx, t.asked, func(page []record) error {
		if many = many || len(t.keys) > mostKeys; many {
			return errMany
		}
		for _, s := range page {
			at, ok := stamp(s["LastModifiedDate"])
			if !isID(s[t.of]) || ok && t.seen[s["Id"]].Equal(at) {
				continue
			}
			t.keys[s[t.of]] = true
			if ok {
				t.seen[s["Id"]] = at
			}
		}
		return r.tick(ctx)
	})
	t.asked = nil
	if many { // reading everything is cheaper
		clear(t.keys)
		r.force(t)
	} else if err != nil {
		return fmt.Errorf("the shares in %s: %w", t.share, err)
	}
	if next := now.Add(-overlap); next.After(t.shared) {
		t.shared = next
	}
	maps.DeleteFunc(t.seen, func(_ string, at time.Time) bool { return at.Before(t.shared) })
	return nil
}

var errMany = fmt.Errorf("too many changed shares")

// moved reads the rights again of what users own or were given who got another role, because
// other people are above them now.
func (r *reader) moved(ctx context.Context) error {
	if len(r.movers) == 0 {
		return nil
	}
	who := some(r.movers, len(r.movers))
	for _, id := range who {
		delete(r.movers, id)
	}
	for _, t := range r.sorted() {
		if !t.bosses {
			continue
		}
		for part := range slices.Chunk(who, 200) {
			if len(who) > 2000 || len(t.keys) > mostKeys {
				clear(t.keys)
				r.force(t)
				break
			}
			err := r.query(ctx, "query", "SELECT "+t.of+" FROM "+t.share+" WHERE UserOrGroupId"+in(part), func(page []record) error {
				for _, s := range page {
					if isID(s[t.of]) {
						t.keys[s[t.of]] = true
					}
				}
				return r.tick(ctx)
			})
			if err != nil {
				return fmt.Errorf("the shares in %s: %w", t.share, err)
			}
		}
	}
	return nil
}

// force makes a complete reading of the rights due.
func (r *reader) force(t *shares) {
	for _, o := range t.objects {
		if st := r.st.Objects[o.name]; st != nil {
			st.Rights = time.Time{}
		}
	}
}

// sharesOf reads who has shares of the given records. "" stands for a share that gives nothing.
func (r *reader) sharesOf(ctx context.Context, p plan, keys []string) (map[string][]string, error) {
	out := map[string][]string{}
	for part := range slices.Chunk(keys, 200) {
		err := r.query(ctx, "query", "SELECT "+p.of+", UserOrGroupId, "+p.level+" FROM "+p.share+" WHERE "+p.of+in(part), func(page []record) error {
			for _, s := range page {
				out[s[p.of]] = append(out[s[p.of]], p.giver(s))
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("the shares in %s: %w", p.share, err)
		}
	}
	return out, nil
}

// renew sends new rights for everything that hangs on some records.
func (r *reader) renew(ctx context.Context, t *shares, keys []string) error {
	type found struct {
		o    *object
		rows []record
	}
	var who map[string][]string
	var all []found
	fields := map[string][]string{}
	for _, o := range t.objects {
		p := r.plans[o.name]
		fields[o.name] = append(p.fields(), p.by)
	}
	objects := slices.Clone(t.objects)
	err := whilst(ctx, r.tick, func(ctx context.Context) (err error) {
		if who, err = r.sharesOf(ctx, t.plan, keys); err != nil {
			return err
		}
		for _, o := range objects {
			f := fields[o.name]
			by := f[len(f)-1]
			one := found{o: o}
			err := r.query(ctx, "query", "SELECT "+strings.Join(f[:len(f)-1], ",")+" FROM "+o.name+" WHERE "+by+in(keys),
				func(page []record) error { one.rows = append(one.rows, page...); return nil })
			if err != nil {
				return err
			}
			all = append(all, one)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, one := range all {
		for n, rec := range one.rows {
			if err := r.sendRights(ctx, one.o, rec, who); err != nil {
				return err
			}
			if n%500 == 499 {
				if err := r.tick(ctx); err != nil {
					return err
				}
			}
		}
	}
	for _, k := range keys {
		t.count(r.pass, k, len(who[k]))
		delete(t.keys, k)
	}
	return nil
}

func (r *reader) sendRights(ctx context.Context, o *object, rec record, who map[string][]string) error {
	p := r.planFor(o)
	if r.pass != nil {
		r.pass.done[rec["Id"]] = true
	}
	return r.sendAccess(ctx, r.access(o, p, rec["Id"], rec[p.by], who[rec[p.by]]))
}

// grant sends the rights of some records that changed.
func (r *reader) grant(ctx context.Context, o *object, q *queue) error {
	p := r.plans[o.name]
	var rows []record
	var keys []string
	for _, rec := range q.rights {
		rows = append(rows, rec)
		if isID(rec[p.by]) {
			keys = append(keys, rec[p.by])
		}
		if len(rows) == 200 {
			break
		}
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	var who map[string][]string
	if p.share != "" {
		err := whilst(ctx, r.tick, func(ctx context.Context) (err error) { who, err = r.sharesOf(ctx, p, keys); return err })
		if err != nil {
			return err
		}
	}
	if r.plans[o.name] != p { // the rules changed while we asked
		return nil
	}
	for _, rec := range rows {
		if err := r.sendRights(ctx, o, rec, who); err != nil {
			return err
		}
		delete(q.rights, rec["Id"])
	}
	t := r.tables[p.share]
	if t == nil {
		return nil
	}
	alone := len(t.objects) == 1 && p.by == "Id"
	for _, k := range keys {
		if alone {
			t.count(r.pass, k, len(who[k]))
		} else if t.book == nil || t.book.get(k) != len(who[k]) {
			t.keys[k] = true // others hang on it, too
		}
	}
	return nil
}

// pulse says up to when all rights were delivered. A removed share counts from the last time that
// its table was compared, so a table that cannot be counted makes the delay honestly long.
func (r *reader) pulse(from time.Time) {
	for _, o := range r.objects {
		q, st := r.queues[o.name], r.st.Objects[o.name]
		if q == nil || st == nil || len(q.rights) > 0 || st.Again || st.Plan != r.plans[o.name].mark() {
			return
		}
	}
	for _, t := range r.sorted() {
		if len(t.keys) > 0 {
			return
		}
		if t.over { // its records are hidden from everybody, so nothing can be taken away
			continue
		}
		from = earlier(from, t.compared)
	}
	if len(r.movers) > 0 || from.IsZero() {
		return
	}
	if r.st.Rights.Items == nil {
		r.st.Rights.Items = &appkit.Pulse{}
	}
	if from.After(r.st.Rights.Items.From) {
		r.st.Rights.Items.Done(from)
	}
}

func (t *shares) blind(why string) {
	slog.Warn("removed shares are only found when all of them are read again", "table", t.share, "reason", why)
	t.book = nil
}
