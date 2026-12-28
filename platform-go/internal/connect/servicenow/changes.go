package servicenow

import (
	"context"
	"slices"
	"time"

	"dcraft/platform/internal/connect/appkit"
)

// look brings what changed since the last time, and then what was deleted.
func (r *reader) look(ctx context.Context) error {
	if err := r.tick(ctx); err != nil {
		return err
	}
	from := time.Now()
	r.looked = from
	for _, t := range r.tables {
		if err := r.changes(ctx, t); err != nil {
			return err
		}
	}
	for _, t := range r.tables {
		if err := r.deletes(ctx, t); err != nil {
			return err
		}
	}
	if err := r.tick(ctx); err != nil { // an article can have brought conditions that are new
		return err
	}
	if err := r.out.Flush(ctx); err != nil {
		return err
	}
	if r.st.Rights.Items == nil {
		r.st.Rights.Items = &appkit.Pulse{}
	}
	r.st.Rights.Items.Done(from)
	return nil
}

// changed hands over the rows of a table that changed and were not handed over before.
func (r *reader) changed(ctx context.Context, name string, a ask, take func([]record) error) error {
	start, fresh := r.g.c.Time(), map[string]string{}
	since := r.st.Changed[name]
	if since.IsZero() {
		since = start.Add(-overlap)
	}
	a.query = where(a.query, r.g.since("sys_updated_on", since))
	err := r.g.rows(ctx, a, "", func(page []record) error {
		later := r.busy() && !r.st.Large[name]
		page = slices.DeleteFunc(page, func(one record) bool {
			if later && !r.known(name).Has(one.id()) {
				return true // and not noted as seen
			}
			now := one.get("sys_updated_on") + "/" + one.get("sys_mod_count")
			fresh[one.id()] = now
			return r.seen[name][one.id()] == now
		})
		if len(page) == 0 {
			return nil
		}
		return take(page)
	})
	if err != nil {
		return err
	}
	r.seen[name] = fresh
	if next := start.Add(-overlap); next.After(r.st.Changed[name]) {
		r.st.Changed[name] = next
	}
	return nil
}

func (r *reader) changes(ctx context.Context, t *table) error {
	err := r.changed(ctx, t.name, r.content(t), func(page []record) error { return r.send(ctx, t, page, true) })
	if err != nil || t.name != articlesTable || !r.out.Copied(filesTable) {
		return err
	}
	// A new attachment does not always touch its article.
	return r.changed(ctx, filesTable, r.filesOf(t), func(page []record) error {
		return r.refile(ctx, t, slices.DeleteFunc(page, func(f record) bool { return r.known(filesTable).Get(f.id()) == fileNote(f) }))
	})
}

func (r *reader) filesOf(t *table) ask {
	a := attachments
	a.query, a.fields = in("table_name", t.family), []string{"table_sys_id", "sys_updated_on", "sys_mod_count"}
	a.need = []string{"table_sys_id", "sys_updated_on"}
	return a
}

// refile reads the articles of attachments again. Attachments without an article are only counted.
func (r *reader) refile(ctx context.Context, t *table, files []record) error {
	var ids []string
	for _, f := range files {
		ids = append(ids, f.get("table_sys_id"))
	}
	slices.Sort(ids)
	for _, f := range files {
		if !r.known(filesTable).Has(f.id()) {
			if err := r.attach(f); err != nil {
				return err
			}
		}
	}
	if err := r.store(ctx); err != nil {
		return err
	}
	there, a := map[string]bool{}, t.ask()
	a.fields = t.fields(false)
	err := r.g.byID(ctx, a, slices.Compact(ids), func(page []record) error {
		for _, one := range page {
			there[one.id()] = true
		}
		return r.send(ctx, t, page, false)
	})
	if err != nil {
		return err
	}
	for _, f := range files {
		if !there[f.get("table_sys_id")] {
			if err := r.known(filesTable).Set(f.id(), " "+f.get("sys_updated_on")); err != nil {
				return err
			}
		}
	}
	return nil
}

// deletes notices that rows are gone because there are fewer than were sent. ServiceNow has a list
// of deletes, but only for tables that are audited, and not for every way to delete.
// https://www.servicenow.com/docs/r/platform-security/t_ConSysTablDelAud.html
func (r *reader) deletes(ctx context.Context, t *table) error {
	if r.st.Large[t.name] {
		return r.noted(ctx, t)
	}
	if n := r.known(t.name).Len(); n > 0 {
		total, err := r.g.count(ctx, t.ask(), "")
		if err != nil {
			return err
		}
		if n > total {
			if err := r.compareAll(ctx, t, false); err != nil {
				return err
			}
		}
	}
	if n := r.known(filesTable).Len(); n > 0 && t.name == articlesTable && r.out.Copied(filesTable) {
		total, err := r.g.count(ctx, r.filesOf(t), "")
		if err != nil {
			return err
		}
		if n > total {
			return r.compareFiles(ctx, t)
		}
	}
	return nil
}

// noted takes deletes from the list that ServiceNow keeps for audited tables.
func (r *reader) noted(ctx context.Context, t *table) error {
	name := "deletes of " + t.name
	start, since := r.g.c.Time(), r.st.Changed[name]
	if since.IsZero() { // load sets it, so this is only caution
		since = r.st.Changed[t.name].Add(-time.Hour)
	}
	a := ask{table: "sys_audit_delete", fields: []string{"documentkey"}, need: []string{"documentkey"}, query: r.g.since("sys_created_on", since)}
	if len(t.family) <= 100 { // an address must not get too long. Others are sorted out below
		a.query = where(in("tablename", t.family), a.query)
	}
	err := r.g.rows(ctx, a, "", func(page []record) error {
		var ids []string
		for _, one := range page {
			if id := one.get("documentkey"); id != "" && r.seen[name][id] == "" {
				ids = append(ids, id)
			}
		}
		lost, err := r.gone(ctx, t.from, ids) // some were restored meanwhile
		if err != nil {
			return err
		}
		if r.seen[name] == nil {
			r.seen[name] = map[string]string{}
		}
		for _, id := range lost {
			r.seen[name][id] = "gone"
			if err := r.drop(ctx, t.name, id); err != nil {
				return err
			}
		}
		return nil
	})
	if next := start.Add(-overlap); err == nil && next.After(r.st.Changed[name]) {
		r.st.Changed[name] = next
	}
	return err
}

// compareAll compares what was sent with what exists. With rights it also works out again who may
// read each row: some ways to change a row in ServiceNow leave its time as it was, and articles
// become invalid by themselves.
func (r *reader) compareAll(ctx context.Context, t *table, rights bool) error {
	large := r.st.Large[t.name]
	// All rows of a table without a rule are hidden, and that never changes. Those of a large table
	// are only worked out again for a new rule: it would take too long to do it every time.
	fresh := r.st.Who[t.name] != t.who()
	rights = rights && r.out.Copied(appkit.AccessTable) && (fresh || !large && (t.name == articlesTable || t.rule != nil))
	if large && !rights {
		return nil
	}
	there, a := map[string]bool{}, t.ask()
	if a.fields, a.size = []string{"sys_id"}, 10_000; rights {
		a.fields, a.size = t.fields(false), 2000
	}
	pause := r.tick // look is what called us
	if rights {
		pause = r.between
	}
	err := r.g.rows(ctx, a, "", func(page []record) error {
		for _, one := range page {
			if !large {
				there[one.id()] = true
			}
			if !rights || !large && !r.known(t.name).Has(one.id()) {
				continue
			}
			if err := r.again(ctx, t, one); err != nil {
				return err
			}
		}
		if err := r.out.Flush(ctx); err != nil {
			return err
		}
		return pause(ctx)
	})
	if err != nil {
		return err
	}
	if !large {
		var missing, extra []string
		for _, id := range r.known(t.name).All() {
			if !there[id] {
				missing = append(missing, id)
			}
		}
		for id := range there {
			if k := r.known(t.name); r.st.Load == nil && (!k.Has(id) || k.Get(id) == coming) {
				extra = append(extra, id)
			}
		}
		if missing, err = r.gone(ctx, t.from, missing); err != nil {
			return err
		}
		for _, id := range missing {
			if err := r.drop(ctx, t.name, id); err != nil {
				return err
			}
		}
		slices.Sort(extra)
		for _, id := range extra {
			if err := r.note(t, id, coming); err != nil {
				return err
			}
		}
		if err := r.store(ctx); err != nil {
			return err
		}
		if err := r.g.byID(ctx, r.content(t), extra, func(page []record) error {
			if err := r.send(ctx, t, page, true); err != nil {
				return err
			}
			return r.tick(ctx)
		}); err != nil {
			return err
		}
	}
	if t.name == articlesTable && r.out.Copied(filesTable) {
		if err := r.compareFiles(ctx, t); err != nil {
			return err
		}
	}
	if rights {
		if err := r.out.Flush(ctx); err != nil {
			return err
		}
		r.st.Who[t.name] = t.who()
	}
	return nil
}

// again sends the rights of a row that was sent before, when they changed.
func (r *reader) again(ctx context.Context, t *table, one record) error {
	if t.name != articlesTable {
		return r.grant(ctx, t.name, one.id(), t.access(r.g, one))
	}
	may := r.articleAccess(one)
	if err := r.grant(ctx, articlesTable, one.id(), may); err != nil {
		return err
	}
	for id := range r.under(one.id()) {
		if err := r.grant(ctx, filesTable, id, fileAccess(one, may)); err != nil {
			return err
		}
	}
	return nil
}

func (r *reader) compareFiles(ctx context.Context, t *table) error {
	there := map[string]bool{}
	var due []record
	a := r.filesOf(t)
	a.size = 5000
	err := r.g.rows(ctx, a, "", func(page []record) error {
		for _, f := range page {
			there[f.id()] = true
			if note := r.known(filesTable).Get(f.id()); r.st.Load == nil && note != fileNote(f) && note != " "+f.get("sys_updated_on") {
				due = append(due, f)
			}
		}
		return r.tick(ctx)
	})
	if err != nil {
		return err
	}
	var missing []string
	for _, id := range r.known(filesTable).All() {
		if !there[id] {
			missing = append(missing, id)
		}
	}
	if missing, err = r.gone(ctx, attached, missing); err != nil {
		return err
	}
	for _, id := range missing {
		if err := r.drop(ctx, filesTable, id); err != nil {
			return err
		}
	}
	return r.refile(ctx, t, due)
}
