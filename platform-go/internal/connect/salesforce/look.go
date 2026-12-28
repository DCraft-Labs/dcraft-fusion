package salesforce

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"time"

	"dcraft/platform/internal/connect/appkit"
)

// queue is what is known to have changed in an object and is still to be sent.
type queue struct {
	changed, deleted time.Time         // read up to here. The state follows once all of it was sent
	seen             map[string]mark   // record to its last change, within the overlap
	rights           map[string]record // records whose rights have to be read
	content          map[string]bool   // records whose fields have to be read
	sent             map[string]bool   // records sent as a change while all records are being sent
	asked, gone      *question         // of this poll
}

type mark struct{ at, deleted string }

func newQueue(st *objectState) *queue {
	return &queue{changed: st.Changed, deleted: st.Deleted, seen: map[string]mark{}, rights: map[string]record{},
		content: map[string]bool{}, sent: map[string]bool{}}
}

// settle moves the stored places forward to where everything before was sent.
func (r *reader) settle() {
	for name, q := range r.queues {
		st := r.st.Objects[name]
		if st == nil {
			continue
		}
		if !st.Again { // until then the changes must be read again after a restart, to win over older rows
			if st.Deleted = q.deleted; len(q.rights)+len(q.content) == 0 {
				st.Changed = q.changed
			}
		}
		if !st.Again && r.st.Load == nil {
			clear(q.sent)
		}
	}
	for _, t := range r.tables {
		if len(t.keys) > 0 {
			continue
		}
		for _, o := range t.objects {
			if st := r.st.Objects[o.name]; st != nil && t.shared.After(st.Shared) {
				st.Shared = t.shared
			}
		}
	}
}

func soqlTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

// look reads what changed. What takes rights away comes first: people and rules, deletes,
// shares, new owners, removed shares. The fields of records follow for as long as there is time.
func (r *reader) look(ctx context.Context, end time.Time) error {
	if err := r.tick(ctx); err != nil {
		return err
	}
	from, now, objects := time.Now(), r.c.Time(), slices.Clone(r.objects)
	r.looked = from
	var asks []*question
	for _, o := range objects {
		q := r.queues[o.name]
		if q == nil {
			continue
		}
		fields := "Id, SystemModstamp"
		if p := r.plans[o.name]; p.by != "" && p.by != "Id" {
			fields += ", " + p.by
		}
		if o.types["IsDeleted"].Name != "" { // tells of a delete at once; the list of deletes is a minute late
			fields += ", IsDeleted"
		}
		q.asked = ask("queryAll", "SELECT "+fields+" FROM "+o.name+" WHERE SystemModstamp >= "+soqlTime(q.changed))
		asks = append(asks, q.asked)
		if q.gone = nil; now.Truncate(time.Minute).Sub(q.deleted) >= 2*time.Minute && now.Sub(q.deleted) <= keeps {
			q.gone = r.deletedSince(o, q.deleted, now.Truncate(time.Minute))
			asks = append(asks, q.gone)
		}
	}
	for _, t := range r.sorted() {
		if t.shared.IsZero() { // none of its objects is followed yet
			continue
		}
		t.asked = ask("queryAll", "SELECT Id, "+t.of+", LastModifiedDate FROM "+t.share+" WHERE LastModifiedDate >= "+soqlTime(t.shared))
		asks = append(asks, t.asked)
	}
	if err := whilst(ctx, r.tick, func(ctx context.Context) error { return r.together(ctx, asks) }); err != nil {
		return err
	}
	for _, o := range objects {
		if err := r.deletes(ctx, o, now.Truncate(time.Minute)); err != nil {
			return err
		}
	}
	for _, o := range objects {
		if err := r.changes(ctx, o, now); err != nil {
			return err
		}
	}
	if r.out.Copied(appkit.AccessTable) {
		if err := r.rightsUntil(ctx, now, end); err != nil {
			return err
		}
		r.pulse(from)
	}
	if err := r.save(ctx, false); err != nil {
		return err
	}
	return r.contents(ctx, objects, end)
}

// changes notes the records that changed, and removes those that were deleted.
func (r *reader) changes(ctx context.Context, o *object, now time.Time) error {
	q := r.queues[o.name]
	if q == nil || q.asked == nil {
		return nil
	}
	err := r.pages(ctx, q.asked, func(page []record) error {
		for _, rec := range page {
			id, last := rec["Id"], mark{rec["SystemModstamp"], rec["IsDeleted"]}
			if !isID(id) || q.seen[id] == last {
				continue
			}
			if rec["IsDeleted"] == "true" {
				if err := r.gone(ctx, o, id); err != nil {
					return err
				}
				q.seen[id] = last
				continue
			}
			q.seen[id] = last
			if r.out.Copied(appkit.AccessTable) {
				q.rights[id] = rec
			}
			if r.out.Copied(o.name) {
				q.content[id] = true
			}
		}
		return r.tick(ctx)
	})
	if q.asked = nil; err != nil {
		return err
	}
	if next := now.Add(-overlap); next.After(q.changed) {
		q.changed = next
	}
	for id, last := range q.seen {
		if at, ok := stamp(last.at); ok && at.Before(q.changed) {
			delete(q.seen, id)
		}
	}
	return nil
}

func (r *reader) gone(ctx context.Context, o *object, id string) error {
	if err := r.out.DeleteAccess(ctx, o.name, id); err != nil {
		return err
	}
	if err := r.out.Delete(ctx, o.name, map[string]any{"Id": id}); err != nil {
		return err
	}
	q := r.queues[o.name]
	delete(q.rights, id)
	delete(q.content, id)
	delete(q.seen, id)
	delete(r.sums, id)
	r.sentNow(o, id)
	if r.pass != nil {
		r.pass.done[id] = true
	}
	if t := r.tables[shareTable(o.name).share]; t != nil {
		t.count(r.pass, id, 0) // its shares went with it
	}
	return nil
}

// sentNow notes that a record was sent as a change while all records are being sent.
func (r *reader) sentNow(o *object, id string) {
	if r.st.Load != nil || r.st.Objects[o.name].Again {
		r.queues[o.name].sent[id] = true
	}
}

// contents sends the fields of changed records, at least some in each poll.
func (r *reader) contents(ctx context.Context, objects []*object, end time.Time) error {
	for _, o := range objects {
		q := r.queues[o.name]
		for q != nil && len(q.content) > 0 {
			some := make([]string, 0, 500)
			for id := range q.content {
				if some = append(some, id); len(some) == cap(some) {
					break
				}
			}
			var rows []record
			err := whilst(ctx, r.tick, func(ctx context.Context) (err error) {
				rows, err = r.fetch(ctx, o.name, some, o.names())
				return err
			})
			if err != nil {
				return err
			}
			for _, rec := range rows {
				if err := r.out.Put(ctx, o.name, o.row(rec)); err != nil {
					return err
				}
				r.sentNow(o, rec["Id"])
			}
			for _, id := range some { // what is missing was deleted meanwhile, which the next poll tells
				delete(q.content, id)
			}
			if err := r.tick(ctx); err != nil {
				return err
			}
			if time.Now().After(end) {
				break
			}
		}
	}
	return nil
}

func (g *source) deletedSince(o *object, from, to time.Time) *question {
	return &question{address: version + "/sobjects/" + url.PathEscape(o.name) + "/deleted/?start=" + url.QueryEscape(from.UTC().Format(time.RFC3339)) +
		"&end=" + url.QueryEscape(to.UTC().Format(time.RFC3339))}
}

// deletes asks which records were deleted. When Salesforce cannot tell for the whole time that
// passed, the object is emptied and sent again.
func (r *reader) deletes(ctx context.Context, o *object, now time.Time) error {
	for {
		q := r.queues[o.name]
		if q == nil {
			return nil
		}
		if now.Sub(q.deleted) > keeps {
			return r.gap(ctx, o, time.Time{}, "it was not read for more than 14 days")
		}
		end := now
		var out struct {
			DeletedRecords                           []struct{ ID string }
			EarliestDateAvailable, LatestDateCovered string
		}
		for {
			if end.Sub(q.deleted) < 2*time.Minute { // at least one minute must lie between both
				return nil
			}
			asked := q.gone
			if q.gone = nil; asked == nil {
				asked = r.deletedSince(o, q.deleted, end)
			}
			err := r.answer(ctx, asked, &out)
			if err == nil {
				break
			}
			switch code := appkit.Code(err); {
			case code == "EXCEEDED_ID_LIMIT" && end.Sub(q.deleted) >= 4*time.Minute:
				end = q.deleted.Add(end.Sub(q.deleted) / 2).Truncate(time.Minute)
				continue
			case code == "EXCEEDED_ID_LIMIT", code == "INVALID_REPLICATION_DATE" && appkit.Status(err) == http.StatusBadRequest:
				return r.gap(ctx, o, time.Time{}, "Salesforce no longer lists its deletes")
			}
			return err
		}
		if first, ok := stamp(out.EarliestDateAvailable); ok && first.After(q.deleted) {
			return r.gap(ctx, o, first, "Salesforce has cleared a part of its list of deletes")
		}
		var gone []string
		for _, d := range out.DeletedRecords {
			gone = append(gone, d.ID)
		}
		left, err := r.fetch(ctx, o.name, gone, []string{"Id"}) // some may have come back from the bin
		if err != nil {
			return err
		}
		back := ids(left)
		slices.Sort(back)
		for _, id := range gone {
			if _, is := slices.BinarySearch(back, id); is {
				continue
			}
			if err := r.gone(ctx, o, id); err != nil {
				return err
			}
		}
		covered, ok := stamp(out.LatestDateCovered)
		if !ok || !covered.After(q.deleted) { // nothing new is known yet
			return nil
		}
		q.deleted = earlier(covered, end).Truncate(time.Minute)
		if end.Equal(now) {
			return nil
		}
	}
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// gap begins again with an object. first is from when on Salesforce lists deletes: asking for an
// earlier time would only find the same gap again and again.
func (r *reader) gap(ctx context.Context, o *object, first time.Time, why string) error {
	slog.Warn("deletes were missed, so a Salesforce object is sent again", "object", o.name, "reason", why)
	st := r.begin(o)
	if first.After(st.Deleted) {
		st.Deleted = first.Truncate(time.Minute).Add(time.Minute)
		r.queues[o.name].deleted = st.Deleted
	}
	st.Again, st.Empty = true, true
	return r.save(ctx, true) // the next round does it
}
