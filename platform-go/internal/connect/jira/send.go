package jira

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"dcraft/platform/internal/connect/appkit"
)

// projectOf finds the project of an issue with its newest rules, or nil if it is not copied.
func (r *reader) projectOf(i issue) *project { return r.projects[into[named](i, "project").ID] }

// notes returns the comments of an issue, and false if the issue is gone.
func (r *reader) notes(ctx context.Context, i issue) (list []comment, there bool, err error) {
	err = whilst(ctx, r.tick, func(ctx context.Context) (err error) { list, err = r.source.comments(ctx, i); return err })
	if appkit.Status(err) == http.StatusNotFound {
		return nil, false, nil
	}
	return list, err == nil, err
}

// send sends who may see an issue and its comments, and with content also their rows. Rights are
// always part of it: they come from the same answer, so they fit the content.
func (r *reader) send(ctx context.Context, i issue, content bool) error {
	id, err := number(i.ID)
	if err != nil {
		return err
	}
	comments, there, err := r.notes(ctx, i)
	if err != nil {
		return err
	}
	p := r.projectOf(i) // after the comments: the rules may have changed while they were read
	if !there || p == nil {
		r.st.Doubt.Add(id)
		return nil
	}
	may := r.access(p, i)
	may.Table, may.ID = issuesTable, i.ID
	if err := r.out.PutAccess(ctx, may); err != nil {
		return err
	}
	if r.loading && !r.st.Load.First && !r.st.Issues.Has(id) { // others missed it, and do not get this row
		r.st.Later.Add(id)
	}
	// Noted before the row itself was sent, so that a delete is never missed.
	r.st.Issues.Add(id)
	r.limited(p, id, i)
	if content {
		if err := r.out.Put(ctx, issuesTable, r.row(i)); err != nil {
			return err
		}
	}
	for _, c := range comments {
		n, err := number(c.ID)
		if err != nil {
			return err
		}
		its := r.commentAccess(p, may, c)
		its.Table, its.ID = commentsTable, c.ID
		if err := r.out.PutAccess(ctx, its); err != nil {
			return err
		}
		r.st.Comments.Add(n)
		if content {
			if err := r.out.Put(ctx, commentsTable, c.row(i)); err != nil {
				return err
			}
		}
	}
	return nil
}

// limited remembers which issues were sent as limited to some roles, to compare.
func (r *reader) limited(p *project, id uint64, i issue) {
	text := ""
	if p.managed() {
		text = limitOf(i)
	}
	if r.loading && !r.st.Load.First {
		if text != r.limits[id] || (text != "") != r.st.Limited.Has(id) {
			r.urgent = append(r.urgent, id) // connections that were loaded before need it, too
		}
		return
	}
	if text == "" {
		r.st.Limited.Remove(id)
		delete(r.limits, id)
		return
	}
	r.st.Limited.Add(id)
	r.limits[id] = text
}

func number(id string) (uint64, error) {
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return 0, errors.New("Jira gave an issue or a comment without a proper ID")
	}
	return n, nil
}

func (r *reader) dropIssue(ctx context.Context, id uint64) error {
	r.st.Issues.Remove(id)
	r.st.Later.Remove(id)
	r.st.Limited.Remove(id)
	delete(r.limits, id)
	return r.drop(ctx, issuesTable, id)
}

func (r *reader) dropComment(ctx context.Context, id uint64) error {
	r.st.Comments.Remove(id)
	return r.drop(ctx, commentsTable, id)
}

func (r *reader) drop(ctx context.Context, table string, id uint64) error {
	key := strconv.FormatUint(id, 10)
	if err := r.out.DeleteAccess(ctx, table, key); err != nil {
		return err
	}
	return r.out.Delete(ctx, table, map[string]any{"id": key})
}
