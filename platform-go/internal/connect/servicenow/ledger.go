package servicenow

import (
	"context"
	"fmt"
	"hash/fnv"
	"log/slog"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
)

func (r *reader) known(name string) *appkit.KeySet {
	if r.st.Known[name] == nil {
		r.st.Known[name] = &appkit.KeySet{}
	}
	return r.st.Known[name]
}

func (r *reader) loading() bool { return r.st.Load != nil && !r.aside }

// sent is what is remembered about a row that arrived. coming is for one that is on its way.
const sent, coming = "", "?"

func (r *reader) note(t *table, id, what string) error {
	k := r.known(t.name)
	if r.st.Large[t.name] || k.Has(id) && k.Get(id) == what {
		return nil
	}
	if k.Has(id) || k.Len() < r.g.most {
		r.unsaved = r.unsaved || !k.Has(id)
		return k.Set(id, what)
	}
	if !t.audited {
		return connect.Fatal(fmt.Errorf("the table %s has more than %d rows. Deletes in it can only be noticed when ServiceNow notes them: "+
			"switch on \"Audit\" in the dictionary entry of the table and of every table that extends it", t.from, r.g.most))
	}
	slog.Info("a table is too large to compare; its deletes are taken from sys_audit_delete", "table", t.name)
	r.st.Large[t.name] = true
	delete(r.st.Known, t.name)
	return nil
}

// announce stores which rows will be sent, before any of them is. A row that was sent and is
// deleted while the source is stopped could not be found otherwise.
func (r *reader) announce(ctx context.Context, t *table, list []record) error {
	for _, one := range list {
		if !r.known(t.name).Has(one.id()) {
			if err := r.note(t, one.id(), coming); err != nil {
				return err
			}
		}
	}
	return r.store(ctx)
}

func (r *reader) store(ctx context.Context) error {
	if !r.unsaved {
		return nil
	}
	return r.save(ctx, true)
}

// attach remembers an attachment of an article, with its text still to come.
func (r *reader) attach(f record) error {
	of := f.get("table_sys_id")
	r.under(of)[f.id()] = true
	r.unsaved = r.unsaved || !r.known(filesTable).Has(f.id())
	return r.known(filesTable).Set(f.id(), of+" ")
}

// list remembers all rows of a table before the first of them is loaded. So a delete is noticed
// also while the load runs, however long that takes.
func (r *reader) list(ctx context.Context, t *table) error {
	a := t.ask()
	a.fields, a.size = []string{"sys_id"}, 10_000
	err := r.g.rows(ctx, a, "", func(page []record) error {
		for _, one := range page {
			if !r.known(t.name).Has(one.id()) {
				if err := r.note(t, one.id(), coming); err != nil {
					return err
				}
			}
		}
		return r.between(ctx)
	})
	if err != nil || t.name != articlesTable || !r.out.Copied(filesTable) {
		return err
	}
	a = r.filesOf(t)
	a.size = 5000
	return r.g.rows(ctx, a, "", func(page []record) error {
		for _, f := range page {
			if !r.known(filesTable).Has(f.id()) {
				if err := r.attach(f); err != nil {
					return err
				}
			}
		}
		return r.between(ctx)
	})
}

// wait is how long the state is kept before it is stored again: with many IDs it is large.
func (r *reader) wait() time.Duration {
	n := 0
	for _, k := range r.st.Known {
		n += k.Len()
	}
	return min(time.Duration(n/r.g.often)*15*time.Second, 5*time.Minute)
}

// busy says that the state was stored a moment ago. Rows that are new then wait for the next time,
// see announce. That is less than the overlap, so they are read again.
func (r *reader) busy() bool { return time.Since(r.saved) < r.wait() }

func (r *reader) save(ctx context.Context, now bool) error {
	if !now && r.busy() { // what is read twice after a restart does no harm
		return r.out.Flush(ctx)
	}
	if err := r.out.Save(ctx, r.st); err != nil {
		return err
	}
	r.saved, r.unsaved = time.Now(), false
	return nil
}

// grant sends who may see an item, unless that was sent before.
func (r *reader) grant(ctx context.Context, table, id string, a appkit.Access) error {
	if !r.out.Copied(table) || !r.out.Copied(appkit.AccessTable) {
		return nil
	}
	a.Table, a.ID = table, id
	slices.Sort(a.Readers)
	h := fnv.New64a()
	fmt.Fprintln(h, a.Readers, a.LimitedTo, a.State, a.Note)
	if old, ok := r.sums[table+id]; ok && old == h.Sum64() && r.st.Load == nil {
		return nil
	}
	if err := r.out.PutAccess(ctx, a); err != nil {
		return err
	}
	if r.st.Load == nil && !r.st.Large[table] { // during a load, connections that were loaded before did not get this row
		r.sums[table+id] = h.Sum64()
	}
	return nil
}

func (r *reader) drop(ctx context.Context, table, id string) error {
	if r.loading() { // deletes are only sent as live changes, so it stays in the list until then
		return nil
	}
	if table == articlesTable {
		for f := range r.under(id) {
			if err := r.drop(ctx, filesTable, f); err != nil {
				return err
			}
		}
	}
	if table == filesTable {
		of, _, _ := strings.Cut(r.known(table).Get(id), " ")
		delete(r.files[of], id)
		r.st.Waits.Remove(id)
	}
	r.known(table).Remove(id)
	delete(r.sums, table+id)
	if err := r.out.DeleteAccess(ctx, table, id); err != nil {
		return err
	}
	return r.out.Delete(ctx, table, map[string]any{"sys_id": id})
}
