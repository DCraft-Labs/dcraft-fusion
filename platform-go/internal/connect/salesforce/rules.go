package salesforce

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect/appkit"
)

// round is one complete reading of people, permissions and sharing models.
type round struct {
	objects []*object // only when their layouts were read again
	all     []*object
	plans   map[string]plan
	who     *people
}

// watcher reads the rounds. Only its own goroutine uses it.
type watcher struct {
	*source
	objects   []*object
	described time.Time
	lists     map[string]*list
}

// list is a table that was read before, with the sign that says whether it changed.
type list struct {
	rows   []record
	count  string
	newest string
	at     time.Time // when it was read completely
}

const (
	onePage  = 2000             // a table that fits into one answer is always read
	complete = 10 * time.Minute // larger tables are read at least this often, whatever the sign says
	settling = 2 * time.Minute  // a change can become visible later than its time says
)

func (w *watcher) read(ctx context.Context) (*round, time.Duration, error) {
	from, out := time.Now(), &round{}
	if time.Since(w.described) > time.Hour {
		all, err := w.source.objects(ctx)
		if err != nil {
			return nil, 0, err
		}
		w.objects, w.described, out.objects = all, from, all
	}
	var err error
	if out.plans, err = w.sharing(ctx, w.objects); err != nil {
		return nil, 0, err
	}
	if out.who, err = w.people(ctx); err != nil {
		return nil, 0, fmt.Errorf("people and permissions: %w", err)
	}
	out.all = w.objects
	return out, time.Since(from) + w.budget.wait(), nil
}

func (w *watcher) people(ctx context.Context) (*people, error) {
	names := make([]string, len(w.objects))
	for i, o := range w.objects {
		names[i] = "'" + o.name + "'"
	}
	p := &people{}
	var roles []record
	type table struct {
		to           *[]record
		fields, from string
		whole, sign  *question
	}
	tables := []*table{
		{to: &p.users, fields: "Id, Name, Email, UserRoleId, ManagerId, UserType, IsActive", from: "User"},
		{to: &roles, fields: "Id, ParentRoleId", from: "UserRole"},
		{to: &p.groups, fields: "Id, Name, DeveloperName, Type, RelatedId, DoesIncludeBosses", from: "Group"},
		{to: &p.members, fields: "GroupId, UserOrGroupId", from: "GroupMember"},
		{to: &p.sets, fields: "Id, PermissionSetGroupId, PermissionsViewAllData, HasActivationRequired", from: "PermissionSet"},
		{to: &p.assigned, fields: "AssigneeId, PermissionSetId, PermissionSetGroupId, ExpirationDate", from: "PermissionSetAssignment WHERE IsActive = true"},
		{to: &p.object, fields: "ParentId, SobjectType, PermissionsRead, PermissionsViewAllRecords",
			from: "ObjectPermissions WHERE PermissionsRead = true AND SobjectType IN (" + strings.Join(names, ",") + ")"},
	}
	var asks []*question
	for _, t := range tables {
		if old := w.lists[t.from]; old == nil || len(old.rows) <= onePage {
			t.whole = ask("query", "SELECT "+t.fields+" FROM "+t.from)
			asks = append(asks, t.whole)
		}
		if old := w.lists[t.from]; old != nil && len(old.rows) > onePage {
			t.sign = ask("query", "SELECT COUNT(Id), MAX(SystemModstamp) FROM "+t.from)
			asks = append(asks, t.sign)
		}
	}
	if err := w.together(ctx, asks); err != nil {
		return nil, err
	}
	var eg errgroup.Group
	eg.SetLimit(4)
	fresh := make([]*list, len(tables))
	for i, t := range tables {
		eg.Go(appkit.Calm(func() (err error) {
			fresh[i], err = w.list(ctx, w.lists[t.from], t.whole, t.sign, "SELECT "+t.fields+" FROM "+t.from)
			return err
		}))
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	for i, t := range tables {
		w.lists[t.from], *t.to = fresh[i], fresh[i].rows
	}
	p.index(roles)
	return p, nil
}

// list reads a table, or uses the rows of the last time when the number of rows and the newest
// change are the same. A row that is removed changes the number, one that is changed or added
// changes the newest time. Only two changes at the same moment could hide behind that, or one that
// was saved late, so the newest change must be some minutes old, and all is read regularly.
func (g *source) list(ctx context.Context, old *list, whole, sign *question, soql string) (*list, error) {
	next := &list{at: time.Now()}
	if sign != nil {
		err := g.pages(ctx, sign, func(page []record) error {
			next.count, next.newest = page[0]["expr0"], page[0]["expr1"]
			return nil
		})
		if err != nil && !appkit.Lasting(err) { // a refusal only means that there is no sign for this table
			return nil, err
		}
		at, ok := stamp(next.newest)
		if err == nil && ok && next.count == strconv.Itoa(len(old.rows)) && next.count == old.count && next.newest == old.newest &&
			at.Before(g.c.Time().Add(-settling)) && time.Since(old.at) < complete && old.at.Sub(at) > settling {
			return old, nil
		}
	}
	if whole == nil {
		whole = ask("query", soql)
	}
	err := g.pages(ctx, whole, func(page []record) error { next.rows = append(next.rows, page...); return nil })
	return next, err
}

// first waits for the first round, without which no row can be sent, and sends all people to the
// connections that have none yet.
func (r *reader) first(ctx context.Context) error {
	for {
		got, from, ok, err := r.watch.take()
		if err != nil {
			return err
		}
		if ok && got != nil {
			r.apply(got)
			if r.st.Load != nil {
				return r.tell(ctx, got)
			}
			return r.deliver(ctx, got, from)
		}
		if err := r.watch.crowd.Sleep(ctx, time.Second); err != nil {
			return err
		}
	}
}

// tick sends people and applies new rules as soon as they were read. It is called in the middle
// of all long work, so nothing keeps somebody in a group or a permission they have lost.
func (r *reader) tick(ctx context.Context) error {
	got, from, ok, err := r.watch.take()
	if err != nil || !ok {
		return err
	}
	if got != nil {
		r.apply(got)
	}
	return r.out.Aside(ctx, func() error { return r.deliver(ctx, got, from) })
}

func (r *reader) deliver(ctx context.Context, got *round, from time.Time) error {
	if got != nil {
		if err := r.tell(ctx, got); err != nil {
			return err
		}
	}
	if err := r.out.Flush(ctx); err != nil {
		return err
	}
	if r.out.Copied(appkit.PrincipalsTable) {
		if r.st.Rights.People == nil {
			r.st.Rights.People = &appkit.Pulse{}
		}
		r.st.Rights.People.Done(from)
	}
	return nil
}

func (r *reader) tell(ctx context.Context, got *round) error {
	return r.st.People.Sync(ctx, r.out, r.source.principals(got.who, got.all, got.plans, time.Now()))
}

// apply takes over new rules. Who has another role now is noted: other people are above their
// records, so the rights of the records that are shared with them are read again.
func (r *reader) apply(got *round) {
	if r.who != nil {
		for _, u := range r.who.users {
			if id := u["Id"]; r.who.roles[id] != got.who.roles[id] {
				r.movers[id] = true
			}
		}
	}
	if got.objects != nil {
		r.next = got.objects
	}
	r.who, r.plans = got.who, got.plans
	r.arrange()
}
