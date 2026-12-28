package jira

import (
	"context"
	"fmt"
	"slices"
	"time"

	"dcraft/platform/internal/connect/appkit"
)

// ruleset is what one round read about all projects.
type ruleset struct{ projects map[string]*project }

// tooManyPlaces is how many holders of schemes and levels may stand in the row of a person.
const tooManyPlaces = 100

// watch begins to read people and rules beside the main work.
func (r *reader) watch(ctx context.Context) {
	every := r.people
	if !r.out.Copied(appkit.AccessTable) && !r.out.Copied(appkit.PrincipalsTable) {
		every = max(every, 10*time.Minute) // only new projects are of interest then
	}
	c := &crowd{source: r.source}
	r.newWho.start(ctx, every, func(ctx context.Context) (*directory, time.Duration, error) {
		d, err := c.read(r.whos.in(ctx))
		if err != nil {
			return nil, 0, fmt.Errorf("people and groups: %w", err)
		}
		d.from = c.since
		return d, r.whos.rest(r.points), nil
	})
	r.newRules.start(ctx, every, func(ctx context.Context) (*ruleset, time.Duration, error) {
		all, err := r.readProjects(r.rules.in(ctx))
		return &ruleset{all}, r.rules.rest(r.points), err
	})
}

// fetch takes over what was read since the last call.
func (r *reader) fetch() (fresh bool, err error) {
	d, _, _, err := r.newWho.take()
	if err != nil {
		return false, err
	}
	all, from, _, err := r.newRules.take()
	if err != nil {
		return false, err
	}
	if d != nil {
		r.who = d
	}
	if all != nil {
		r.settle(all.projects)
		r.projects, r.ruled = all.projects, from
	}
	return (d != nil || all != nil) && r.who != nil && r.projects != nil, nil
}

// settle decides how the issues of each project name people. Once there were too many schemes it
// stays that way, because each switch means new rows for all issues.
func (r *reader) settle(projects map[string]*project) {
	places := map[string]bool{}
	note := func(place string, holders []holder) {
		for _, h := range holders {
			if perIssue[h.Type] {
				places[place+" "+h.Type+" "+h.Value] = true
			}
		}
	}
	for _, p := range projects {
		if !p.managed() {
			note(r.schemeOf(p), p.browse)
			for level, holders := range p.levels {
				note(levelPlace(level), holders)
			}
		}
	}
	r.st.Plain = r.st.Plain || len(places) > tooManyPlaces
	for _, p := range projects {
		p.plain = r.st.Plain || p.managed()
	}
}

// first waits for people and rules, without which no row can be sent, and sends all people to
// the connections that have none yet.
func (r *reader) first(ctx context.Context) error {
	for {
		fresh, err := r.fetch()
		if err != nil {
			return err
		}
		if fresh {
			if r.st.Load != nil {
				return r.tell(ctx)
			}
			return r.deliver(ctx)
		}
		// One bell for each: the shorter wait makes up for the one that is not heard.
		if err := r.newRules.crowd.Sleep(ctx, 100*time.Millisecond); err != nil {
			return err
		}
	}
}

// tick sends people and takes over new rules as soon as they were read. It is called in the
// middle of all long work, so nothing keeps somebody in a group or a scheme.
func (r *reader) tick(ctx context.Context) error {
	fresh, err := r.fetch()
	if err != nil || !fresh {
		return err
	}
	return r.out.Aside(ctx, func() error { return r.deliver(ctx) })
}

func (r *reader) deliver(ctx context.Context) error {
	if err := r.tell(ctx); err != nil {
		return err
	}
	if err := r.out.Flush(ctx); err != nil {
		return err
	}
	if r.out.Copied(appkit.PrincipalsTable) {
		if r.st.Rights.People == nil {
			r.st.Rights.People = &appkit.Pulse{}
		}
		from := r.who.from // the older of the two decides
		if r.ruled.Before(from) {
			from = r.ruled
		}
		if from.After(r.st.Rights.People.From) {
			r.st.Rights.People.Done(from)
		}
	}
	return nil
}

func (r *reader) tell(ctx context.Context) error {
	if !r.out.Wants(appkit.PrincipalsTable) {
		return nil
	}
	return r.st.People.Sync(ctx, r.out, r.principals(r.who, r.projects))
}

// ids lists the projects in a fixed order.
func (r *reader) ids() []string {
	out := make([]string, 0, len(r.projects))
	for id := range r.projects {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}
