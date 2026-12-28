package jira

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect/appkit"
)

// census is a comparison of everything that was sent with what exists. Jira has no list of
// deletes, and does not document whether a deleted comment or another limit of an issue counts as
// a change of the issue. It reads beside the main work and only collects; the main work acts.
type census struct {
	began  time.Time
	done   chan error
	stop   context.CancelFunc
	there  appkit.IDSet      // issues
	asked  appkit.IDSet      // issues of projects that their team manages
	limits map[uint64]string // those of them that are limited, see limitOf
	gone   []uint64          // comments
	lost   map[uint64]uint64 // comments on issues that are not there, to the issue
}

// compareAll takes over a finished comparison and starts the next one when it is due.
func (r *reader) compareAll(ctx context.Context) error {
	if r.count == nil {
		if time.Now().Before(r.next) {
			return nil
		}
		r.count = r.begin(ctx)
		return nil
	}
	c := r.count
	select {
	case err := <-c.done:
		if err != nil {
			return err
		}
	default:
		return nil
	}
	r.count = nil
	// The more there is to compare, the less often: other requests must not suffer.
	wait := max(r.least, r.census.rest(r.points))
	if wait > r.compare {
		if r.points { // more often would use up the points of the hour, and then nothing works
			slog.Warn("Jira is compared less often than chosen, because this login has a limited number of points per hour", "hours", int(wait.Hours()))
		} else {
			wait = r.compare
		}
	}
	r.next = c.began.Add(wait)
	for _, id := range r.st.Issues.Without(&c.there) {
		r.st.Doubt.Add(id)
	}
	if r.st.Load == nil {
		for _, id := range c.there.Without(&r.st.Issues) { // missed until now
			r.st.Later.Add(id)
		}
	}
	r.counted = c.began
	for id, limit := range c.limits {
		if r.st.Issues.Has(id) && r.limits[id] != limit {
			r.urgent = append(r.urgent, id)
		}
	}
	for _, id := range r.st.Limited.All() {
		if c.asked.Has(id) && c.limits[id] == "" {
			r.urgent = append(r.urgent, id)
		}
	}
	for _, id := range c.gone {
		if err := r.dropComment(ctx, id); err != nil {
			return err
		}
	}
	r.orphans = c.lost
	return nil
}

// renew sends the rights of issues again whose limit is not the one that was sent.
func (r *reader) renew(ctx context.Context, end time.Time) error {
	for len(r.urgent) > 0 {
		part := r.urgent[:min(100, len(r.urgent))]
		found, silent, err := r.bulk(ctx, part, r.rightFields()...)
		if err != nil {
			return err
		}
		for _, i := range found {
			if err := r.send(ctx, i, false); err != nil {
				return err
			}
		}
		for _, id := range silent {
			r.st.Doubt.Add(id)
		}
		if r.urgent = r.urgent[len(part):]; time.Now().After(end) {
			break
		}
	}
	if len(r.urgent) == 0 && !r.counted.IsZero() {
		r.compared = r.counted
	}
	return nil
}

func (r *reader) begin(ctx context.Context) *census {
	ctx, stop := context.WithCancel(ctx)
	c := &census{began: time.Now(), done: make(chan error, 1), stop: stop, limits: map[uint64]string{}, lost: map[uint64]uint64{}}
	var open, managed []string
	for _, id := range r.ids() {
		if r.projects[id].managed() {
			managed = append(managed, id)
		} else {
			open = append(open, id)
		}
	}
	g, comments := r.source, r.st.Comments.Clone()
	go func() {
		defer stop()
		c.done <- appkit.Calm(func() error { return c.read(g.census.in(ctx), g, open, managed, &comments) })()
	}()
	return c
}

func (c *census) read(ctx context.Context, g *source, open, managed []string, comments *appkit.IDSet) error {
	list := func(projects []string, field string, take func(uint64, issue)) error {
		for part := range slices.Chunk(projects, 200) {
			// 5000 are only given for the ID alone; otherwise Jira makes the pages smaller by itself.
			err := g.search(ctx, "project in ("+strings.Join(part, ",")+") ORDER BY key ASC", []string{field}, 5000, func(page []issue) error {
				for _, i := range page {
					id, err := number(i.ID)
					if err != nil {
						return err
					}
					c.there.Add(id)
					take(id, i)
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		return nil
	}
	err := list(managed, "issuerestriction", func(id uint64, i issue) {
		c.asked.Add(id)
		if limit := limitOf(i); limit != "" {
			c.limits[id] = limit
		}
	})
	if err != nil {
		return err
	}
	if err := list(open, "id", func(uint64, issue) {}); err != nil {
		return err
	}
	for part := range slices.Chunk(comments.All(), 1000) {
		left, err := g.commented(ctx, part)
		if err != nil {
			return err
		}
		for _, id := range part {
			if of, ok := left[id]; !ok {
				c.gone = append(c.gone, id)
			} else if of != 0 && !c.there.Has(of) {
				c.lost[id] = of
			}
		}
	}
	return nil
}

// commented says which comments still exist, and on which issue. At most 1000 are answered at once:
// https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-issue-comments/
func (g *source) commented(ctx context.Context, ids []uint64) (map[uint64]uint64, error) {
	var out struct {
		Values []struct{ ID, Self string }
		Total  *int
	}
	if err := g.post(ctx, "comment/list", map[string]any{"ids": ids}, &out); err != nil {
		return nil, err
	}
	cost(ctx, len(out.Values))
	left := map[uint64]uint64{}
	if out.Total == nil || *out.Total > len(out.Values) { // only a part was answered
		if len(ids) == 1 {
			return nil, errors.New("Jira did not say whether a comment still exists")
		}
		for part := range slices.Chunk(ids, (len(ids)+1)/2) {
			half, err := g.commented(ctx, part)
			if err != nil {
				return nil, err
			}
			maps.Copy(left, half)
		}
		return left, nil
	}
	for _, c := range out.Values {
		id, err := number(c.ID)
		if err != nil {
			return nil, err
		}
		// The address of a comment names its issue, which may have moved to another project.
		_, rest, _ := strings.Cut(c.Self, "/issue/")
		of, _, _ := strings.Cut(rest, "/")
		left[id], _ = strconv.ParseUint(of, 10, 64) // 0: not known
	}
	return left, nil
}
