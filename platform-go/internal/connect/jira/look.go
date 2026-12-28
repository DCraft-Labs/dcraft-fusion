package jira

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect/appkit"
)

// look brings what happened. What takes rights away is sent before anything that takes long:
// first the rights of changed issues, then issues that are gone, then the issues of projects
// whose rules changed, and content for as long as there is time.
//
// Changes are found by search. Jira has two other ways, which this source cannot use: webhooks can
// only be registered by apps (Connect and OAuth 2.0 for one user) or by hand, and get lost while
// nobody listens; the audit records are deprecated, and what replaces them belongs to the
// organisation, with another login.
// https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-webhooks/
// https://developer.atlassian.com/cloud/admin/audit-log/rest/intro/
func (r *reader) look(ctx context.Context, end time.Time) error {
	if err := r.tick(ctx); err != nil {
		return err
	}
	from := time.Now()
	r.looked = from
	part := end.Sub(from) / 3
	if err := r.changes(ctx); err != nil {
		return err
	}
	if err := r.compareAll(ctx); err != nil {
		return err
	}
	if err := r.renew(ctx, from.Add(part)); err != nil {
		return err
	}
	if err := r.doubts(ctx, from.Add(part)); err != nil {
		return err
	}
	if err := r.walks(ctx, from.Add(2*part)); err != nil {
		return err
	}
	if err := r.out.Flush(ctx); err != nil {
		return err
	}
	r.pulse(from)
	if err := r.save(ctx, false); err != nil {
		return err
	}
	return r.contents(ctx, end)
}

// pulse notes how fresh the rights of issues are.
func (r *reader) pulse(from time.Time) {
	r.st.Rights.Waiting = 0
	for id, p := range r.projects {
		if st := r.st.Projects[id]; st != nil && !st.New && st.Mark != p.mark() {
			r.st.Rights.Waiting++
		}
		// Whether Jira tells of a new limit of an issue as a change is not documented. So for
		// projects that their team manages only the comparison counts.
		if p.managed() && r.compared.Before(from) {
			from = r.compared
		}
	}
	if r.st.Rights.Waiting > 0 || from.IsZero() || !r.out.Copied(appkit.AccessTable) {
		return
	}
	if r.st.Rights.Items == nil {
		r.st.Rights.Items = &appkit.Pulse{}
	}
	if from.After(r.st.Rights.Items.From) {
		r.st.Rights.Items.Done(from)
	}
}

// each hands over the pages of a search. While Jira answers, people and rules go on.
func (r *reader) each(ctx context.Context, jql string, fields []string, size int, take func([]issue) error) error {
	for token := ""; ; {
		var list []issue
		var next string
		err := whilst(ctx, r.tick, func(ctx context.Context) (err error) {
			list, next, err = r.find(ctx, jql, fields, size, token)
			return err
		})
		if err != nil {
			return err
		}
		if err := take(list); err != nil {
			return err
		}
		if token = next; token == "" {
			return nil
		}
	}
}

// rightFields lists the fields that rights depend on in any project.
func (r *reader) rightFields() []string {
	out := []string{"updated"}
	for _, p := range r.projects {
		out = append(out, p.fields()...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// changes sends the rights of all issues that changed. Their content follows later.
func (r *reader) changes(ctx context.Context) error {
	now := r.c.Time()
	// Counted back from now: a clock time would be read in the time zone of the login.
	since := fmt.Sprintf(`updated >= "-%dm"`, int(now.Sub(r.st.Changed)/time.Minute)+2)
	fresh, ids := map[string]string{}, r.ids()
	for part := range slices.Chunk(ids, 200) {
		err := r.each(ctx, "project in ("+strings.Join(part, ",")+") AND "+since+" ORDER BY updated ASC", r.rightFields(), 100, func(list []issue) error {
			for _, i := range list {
				updated := into[string](i, "updated")
				if fresh[i.ID] = updated; updated != "" && r.seen[i.ID] == updated {
					continue
				}
				if err := r.send(ctx, i, false); err != nil {
					return err
				}
				id, err := number(i.ID)
				if err != nil {
					return err
				}
				r.st.Later.Add(id)
			}
			return r.out.Flush(ctx)
		})
		if err != nil {
			return err
		}
	}
	if len(r.keys) > 0 { // an issue that moved to a project that is not copied
		var others []string
		for part := range slices.Chunk(ids, 200) {
			others = append(others, "project not in ("+strings.Join(part, ",")+")")
		}
		err := r.each(ctx, strings.Join(others, " AND ")+" AND "+since, []string{"id"}, 5000, func(list []issue) error {
			for _, i := range list {
				if id, err := number(i.ID); err == nil && r.st.Issues.Has(id) {
					r.st.Doubt.Add(id)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	r.seen = fresh
	if next := now.Add(-overlap); next.After(r.st.Changed) {
		r.st.Changed = next
	}
	return nil
}

// walks sends the rights of all issues of projects that are new or whose rules changed. It goes
// on at the next look where it stopped.
func (r *reader) walks(ctx context.Context, end time.Time) error {
	for _, fresh := range []bool{false, true} { // new projects last: they take nothing away
		if fresh && r.st.Load != nil {
			return nil
		}
		for _, id := range r.ids() {
			st := r.st.Projects[id]
			for st != nil && st.New == fresh && r.projects[id] != nil {
				mark := r.projects[id].mark()
				if !st.New && (st.Mark == mark || !r.out.Copied(appkit.AccessTable)) {
					st.Mark, st.Walk, st.Page = mark, "", ""
					break
				}
				if st.Walk != mark {
					st.Walk, st.Page = mark, ""
				}
				list, next, err := r.page(ctx, id, r.projects[id].fields(), st.Page)
				if err != nil {
					return err
				}
				for _, i := range list {
					if err := r.send(ctx, i, false); err != nil {
						return err
					}
					if n, err := number(i.ID); err == nil && st.New {
						r.st.Later.Add(n)
					}
				}
				// Rules that changed meanwhile have another mark, so it begins again.
				if st.Page = next; next == "" && r.projects[id] != nil && r.projects[id].mark() == mark {
					*st = projectState{Mark: mark}
				}
				if err := r.save(ctx, false); err != nil {
					return err
				}
				if time.Now().After(end) {
					return nil
				}
			}
		}
	}
	return nil
}

func text(ids []uint64) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = strconv.FormatUint(id, 10)
	}
	return out
}

// bulk asks for issues by their ID, and returns those that Jira did not answer about. This does
// not go through the search index. Up to 100 issues, or 1000 with one simple field:
// https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-issues/
func (r *reader) bulk(ctx context.Context, ids []uint64, fields ...string) (found []issue, silent []uint64, err error) {
	var out struct{ Issues []issue }
	err = whilst(ctx, r.tick, func(ctx context.Context) error {
		return r.post(ctx, "issue/bulkfetch", map[string]any{"issueIdsOrKeys": text(ids), "fields": fields}, &out)
	})
	if err != nil {
		return nil, nil, err
	}
	answered := map[string]bool{}
	for _, i := range out.Issues {
		answered[i.ID] = true
	}
	for i, key := range text(ids) {
		if !answered[key] {
			silent = append(silent, ids[i])
		}
	}
	return out.Issues, silent, nil
}

// singly asks for issues one by one. Only this tells for sure that an issue is gone.
func (r *reader) singly(ctx context.Context, ids []uint64, fields string) (found []issue, gone []uint64, err error) {
	list, missing := make([]issue, len(ids)), make([]bool, len(ids))
	err = whilst(ctx, r.tick, func(ctx context.Context) error {
		var eg errgroup.Group
		eg.SetLimit(8)
		for i, key := range text(ids) {
			eg.Go(appkit.Calm(func() error {
				err := r.get(ctx, "issue/"+key+"?fields="+fields, &list[i])
				if missing[i] = appkit.Status(err) == http.StatusNotFound || err == nil && list[i].ID != key; missing[i] {
					return nil
				}
				return err
			}))
		}
		return eg.Wait()
	})
	for i, id := range ids {
		if missing[i] {
			gone = append(gone, id)
		} else {
			found = append(found, list[i])
		}
	}
	return found, gone, err
}

// doubts removes the issues that are really gone or are now in a project that is not copied.
func (r *reader) doubts(ctx context.Context, end time.Time) error {
	still := func(list []issue) error {
		for _, i := range list {
			id, err := number(i.ID)
			if err != nil {
				return err
			}
			if r.projectOf(i) == nil {
				comments, _, err := r.notes(ctx, issue{ID: i.ID})
				if err != nil {
					return err
				}
				for _, c := range comments {
					if n, err := number(c.ID); err == nil && r.st.Comments.Has(n) {
						if err := r.dropComment(ctx, n); err != nil {
							return err
						}
					}
				}
				if err := r.dropIssue(ctx, id); err != nil {
					return err
				}
			}
			r.st.Doubt.Remove(id)
		}
		return nil
	}
	for part := range slices.Chunk(r.st.Doubt.All(), 1000) { // as many as are allowed for one simple field
		found, silent, err := r.bulk(ctx, part, "project")
		if err != nil {
			return err
		}
		if err := still(found); err != nil {
			return err
		}
		for few := range slices.Chunk(silent, 40) {
			found, gone, err := r.singly(ctx, few, "project")
			if err != nil {
				return err
			}
			for _, id := range gone {
				if err := r.dropIssue(ctx, id); err != nil {
					return err
				}
				r.st.Doubt.Remove(id)
			}
			if err := still(found); err != nil {
				return err
			}
			if time.Now().After(end) {
				return nil
			}
		}
		if time.Now().After(end) {
			return nil
		}
	}
	// Comments of issues that turned out to be gone.
	for c, of := range r.orphans {
		if !r.st.Issues.Has(of) && r.st.Comments.Has(c) {
			if err := r.dropComment(ctx, c); err != nil {
				return err
			}
		}
	}
	r.orphans = nil
	return nil
}

// contents sends the rows of changed issues, at least one of them.
func (r *reader) contents(ctx context.Context, end time.Time) error {
	for part := range slices.Chunk(r.st.Later.All(), 100) {
		found, silent, err := r.bulk(ctx, part, "*all")
		if err != nil {
			return err
		}
		if len(silent) > 0 {
			more, gone, err := r.singly(ctx, silent, "*all")
			if err != nil {
				return err
			}
			found = append(found, more...)
			for _, id := range gone {
				if err := r.dropIssue(ctx, id); err != nil {
					return err
				}
			}
		}
		for _, i := range found {
			if err := r.send(ctx, i, true); err != nil {
				return err
			}
			if id, err := number(i.ID); err == nil {
				r.st.Later.Remove(id)
			}
			if time.Now().After(end) { // many comments take long: the rest waits for the next look
				return r.save(ctx, false)
			}
		}
		if err := r.save(ctx, false); err != nil {
			return err
		}
		if time.Now().After(end) {
			return nil
		}
	}
	return nil
}
