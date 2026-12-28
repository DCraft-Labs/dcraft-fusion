package okta

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/directory"
)

// How changes are noticed. Two ways are used together, because neither is promised to be whole:
//   - the System Log says who was concerned, also after a delete. Read without an end ("polling")
//     it is in the order in which Okta stored the events, so one that comes late is not missed;
//   - the lists of people and groups can be asked for what changed since a moment. This costs one
//     request each and also finds imports that write no event for a single person.
//
// What an event says is never believed: the person or group is read again. And as Okta does not
// promise that a reading shows a change at once, each is read a second time a minute later.

// events are the kinds that concern people, groups or memberships.
// https://developer.okta.com/docs/reference/api/event-types/
const eventFilter = `eventType eq "group.user_membership.add" or eventType eq "group.user_membership.remove" or ` +
	`eventType sw "group.lifecycle." or eventType eq "group.profile.update" or eventType sw "user.lifecycle." or ` +
	`eventType sw "user.account." or eventType sw "system.import.user." or eventType sw "system.import.group."`

const (
	perLog   = 1000            // events in one answer, the most that Okta gives
	overlap  = 5 * time.Minute // asked for twice, because clocks differ and answers come late
	newcomer = 200             // new people whose groups are read in one round
)

type event struct {
	EventType string
	Target    []struct{ ID, Type string }
}

// errPlace means that Okta does not know our place in the log any more.
var errPlace = errors.New("the place in the System Log of Okta is lost")

func moment(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func logStart(now time.Time) string {
	return "/api/v1/logs?" + url.Values{"since": {moment(now.Add(-overlap))}, "sortOrder": {"ASCENDING"},
		"limit": {fmt.Sprint(perLog)}, "filter": {eventFilter}}.Encode()
}

// events reads one page of the log and returns where it goes on. Okta always says that, also
// when nothing happened. https://developer.okta.com/docs/reference/system-log-query/
func (a *api) events(ctx context.Context, path string) ([]event, string, error) {
	var list []event
	next, err := a.get(ctx, path, urgent, &list)
	switch status := appkit.Status(err); {
	case (status == http.StatusBadRequest || status == http.StatusNotFound || status == http.StatusGone) && strings.Contains(path, "after="):
		return nil, "", errPlace
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return nil, "", fmt.Errorf("the System Log cannot be read, and without it a removed right would be noticed too late. "+
			"It needs the scope okta.logs.read and the role Read-only Administrator: %w", err)
	case err != nil:
		return nil, "", fmt.Errorf("the System Log cannot be read: %w", err)
	case list == nil || next == "":
		return nil, "", errors.New("Okta did not say where its System Log goes on")
	}
	return list, next, nil
}

// look is something to be read again.
type look struct{ kind, id string }

const (
	onePerson = "person"  // the account
	everybody = "people"  // the list of all people
	belongsTo = "belongs" // the groups of a person
	joins     = "joins"   // the same for somebody new, which may wait: it only adds
	oneGroup  = "group"   // the group itself
	membersOf = "members" // the members of a group
)

type due struct {
	at   time.Time
	last bool // no second look afterwards
}

func (g *system) ask(l look) { g.queue[l] = due{at: time.Now()} }

func (g *system) askAt(l look, at time.Time) {
	if old, ok := g.queue[l]; !ok || old.at.After(at) {
		g.queue[l] = due{at: at, last: true}
	}
}

func (g *group) pages() int { return len(g.members)/page + 1 }

// follow brings what is known up to date.
func (g *system) follow(ctx context.Context) error {
	for n := 1; ; n++ {
		list, next, err := g.api.events(ctx, g.place)
		if err != nil {
			return err
		}
		g.sort(list)
		g.place = next
		// "Until no events are returned", says Okta. In a busy organisation that may never come.
		if len(list) == 0 || len(list) < perLog && n >= 3 {
			break
		}
	}
	if err := g.changed(ctx); err != nil {
		return err
	}
	return g.catchUp(ctx)
}

// sort turns events into looks. When many people join or leave one group, reading its members
// once is cheaper than reading the groups of each person.
func (g *system) sort(list []event) {
	moved := map[string]map[string]bool{}
	for _, e := range list {
		var people, groups []string
		for _, t := range e.Target {
			switch {
			case t.ID == "":
			case t.Type == "User":
				people = append(people, t.ID)
			case t.Type == "UserGroup":
				groups = append(groups, t.ID)
			}
		}
		switch {
		case e.EventType == "user.lifecycle.password_mass_expiry": // names nobody
			g.ask(look{everybody, ""})
		case strings.HasPrefix(e.EventType, "group.user_membership."):
			for _, id := range groups {
				if moved[id] == nil {
					moved[id] = map[string]bool{}
				}
				for _, p := range people {
					moved[id][p] = true
				}
			}
			if len(groups) == 0 {
				for _, p := range people {
					g.ask(look{belongsTo, p})
				}
			}
		default:
			for _, id := range people {
				g.ask(look{onePerson, id})
			}
			for _, id := range groups {
				g.ask(look{oneGroup, id})
			}
		}
	}
	for id, people := range moved {
		if one := g.st.groups[id]; one == nil || len(people) == 0 || len(people) > one.pages() {
			g.ask(look{membersOf, id})
			continue
		}
		for p := range people {
			g.ask(look{belongsTo, p})
		}
	}
}

// changed asks the two lists for what is new. Unlike "search", "filter" is not said to answer
// from a delayed copy. https://developer.okta.com/docs/api/openapi/okta-management/management/user/listusers
func (g *system) changed(ctx context.Context) error {
	now, since := g.api.c.Time(), `"`+moment(g.seen.Add(-overlap))+`"`
	err := each(ctx, g.api, "/api/v1/users?"+perPage+"&filter="+url.QueryEscape("lastUpdated gt "+since), urgent, func(u user) error {
		if u.ID == "" {
			return errNoID
		}
		if g.beside != nil {
			g.replay[look{onePerson, u.ID}] = true
		}
		g.know(u)
		return nil
	})
	if err != nil {
		return fmt.Errorf("changed people cannot be read: %w", err)
	}
	err = each(ctx, g.api, "/api/v1/groups?"+perPage+"&filter="+url.QueryEscape("lastMembershipUpdated gt "+since+" or lastUpdated gt "+since), urgent, func(w wireGroup) error {
		if w.ID == "" {
			return errNoID
		}
		if g.beside != nil {
			g.replay[look{oneGroup, w.ID}] = true
		}
		g.learn(w)
		return nil
	})
	if err != nil {
		return fmt.Errorf("changed groups cannot be read: %w", err)
	}
	g.seen = now
	return nil
}

// know takes over what Okta says about a person.
func (g *system) know(u user) {
	if u.gone() {
		g.forget(u.ID)
		return
	}
	old, there := g.st.people[u.ID]
	now := u.person()
	if !there {
		// Also somebody who was deactivated before and comes back into the same groups.
		g.ask(look{joins, u.ID})
	}
	if !there || old.Name != now.Name || old.Email != now.Email || old.Login != now.Login || old.Active != now.Active {
		g.st.people[u.ID], g.out = now, nil
	}
}

func (g *system) forget(person string) {
	if _, there := g.st.people[person]; there {
		delete(g.st.people, person)
		g.out = nil
	}
	for _, one := range g.st.groups {
		if one.members[person] {
			delete(one.members, person)
			g.out = nil
		}
	}
}

// learn takes over what Okta says about a group, and has its members read when they changed.
// Events tell the same faster, so a larger group waits: half a minute for each 200 members. The
// largest are left to the complete reading, because all other changes would wait for them.
func (g *system) learn(w wireGroup) {
	one := g.st.groups[w.ID]
	if one == nil {
		one = &group{members: map[string]bool{}}
		g.st.groups[w.ID], g.out = one, nil
		one.describe(w)
		if !one.everyone() {
			g.ask(look{membersOf, w.ID})
		}
		return
	}
	if one.name != w.Profile.Name || one.about != w.Profile.Description || one.kind != w.Type {
		g.out = nil
	}
	one.describe(w)
	if n := one.pages(); one.newest != one.stamp && !one.everyone() && n <= 10 {
		g.askAt(look{membersOf, w.ID}, one.read.Add(time.Duration(n-1)*30*time.Second))
	}
}

// catchUp does what is due. A look may bring new ones, so it goes on until nothing is left.
func (g *system) catchUp(ctx context.Context) error {
	for joined := false; ; {
		now, work, left := time.Now(), map[string][]string{}, false
		for l, d := range g.queue {
			if !d.at.After(now) {
				work[l.kind] = append(work[l.kind], l.id)
				left = left || l.kind != joins
			}
		}
		if len(work[onePerson]) > len(g.st.people)/page+1 { // the whole list costs less
			work[everybody] = []string{""}
		}
		if len(work[everybody]) > 0 {
			if err := g.readAll(ctx); err != nil {
				return err
			}
			g.did(look{everybody, ""})
			for _, id := range work[onePerson] {
				g.did(look{onePerson, id})
			}
			work[onePerson] = nil
		}
		switch {
		case left:
			work[joins] = nil // everything else first, because it may take rights away
		case joined:
			return nil
		default:
			joined = true
			work[joins] = work[joins][:min(len(work[joins]), newcomer)]
		}
		for _, kind := range []struct {
			name string
			do   func(context.Context, string) error
		}{{onePerson, g.readPerson}, {belongsTo, g.readBelongs}, {joins, g.readBelongs}, {oneGroup, g.readGroup}, {membersOf, g.readMembers}} {
			for _, id := range work[kind.name] {
				if err := kind.do(ctx, id); err != nil {
					return err
				}
				g.did(look{kind.name, id})
			}
		}
	}
}

// did plans the second look, and remembers the first for a complete reading that runs beside.
func (g *system) did(l look) {
	if g.beside != nil {
		g.replay[l] = true
	}
	if d, asked := g.queue[l]; !asked || d.last {
		delete(g.queue, l)
	} else {
		g.queue[l] = due{at: time.Now().Add(g.later), last: true}
	}
}

func (g *system) readAll(ctx context.Context) error {
	now, err := g.api.people(ctx, urgent)
	if err != nil {
		return err
	}
	for id := range g.st.people {
		if _, there := now[id]; !there {
			g.forget(id)
		}
	}
	for id := range now {
		if _, there := g.st.people[id]; !there {
			g.ask(look{joins, id})
		}
	}
	g.st.people, g.out = now, nil
	return nil
}

func (g *system) readPerson(ctx context.Context, id string) error {
	var u user
	_, err := g.api.get(ctx, "/api/v1/users/"+url.PathEscape(id), urgent, &u)
	switch {
	case appkit.Status(err) == http.StatusNotFound: // deleted for good
		g.forget(id)
		return nil
	case err != nil:
		return fmt.Errorf("a person cannot be read: %w", err)
	case u.ID != id:
		return errNoID
	}
	g.know(u)
	return nil
}

func (g *system) readBelongs(ctx context.Context, person string) error {
	in := map[string]bool{}
	err := each(ctx, g.api, "/api/v1/users/"+url.PathEscape(person)+"/groups", urgent, func(w wireGroup) error {
		if w.ID == "" {
			return errNoID
		}
		in[w.ID] = true
		if g.st.groups[w.ID] == nil {
			g.ask(look{oneGroup, w.ID})
		}
		return nil
	})
	if appkit.Status(err) == http.StatusNotFound {
		return g.readPerson(ctx, person)
	}
	if err != nil {
		return fmt.Errorf("the groups of a person cannot be read: %w", err)
	}
	for id, one := range g.st.groups {
		if one.everyone() || one.hidden != "" || one.members[person] == in[id] {
			continue
		}
		g.out = nil
		if in[id] {
			one.members[person] = true
		} else {
			delete(one.members, person)
		}
	}
	return nil
}

func (g *system) readGroup(ctx context.Context, id string) error {
	one := &group{}
	there, err := g.api.describe(ctx, id, one, urgent, nil)
	if err != nil {
		return err
	}
	if !there {
		delete(g.st.groups, id)
		g.out = nil
		return nil
	}
	g.learn(wireGroup{ID: id, Type: one.kind, LastMembershipUpdated: one.newest, Profile: struct{ Name, Description string }{one.name, one.about}})
	return nil
}

func (g *system) readMembers(ctx context.Context, id string) error {
	one := g.st.groups[id]
	if one == nil {
		if err := g.readGroup(ctx, id); err != nil {
			return err
		}
		one = g.st.groups[id]
	}
	if one == nil || one.everyone() {
		return nil
	}
	there, err := g.api.fill(ctx, id, one, urgent)
	if err != nil {
		return err
	}
	if !there {
		delete(g.st.groups, id)
	}
	g.out = nil
	return nil
}

var _ directory.System = (*system)(nil)
