package jira

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect/appkit"
)

type directory struct {
	users  []user
	groups []group
	in     map[string][]string // group to its people
	apps   map[string][]string // application to the groups that may use it
	from   time.Time           // nothing that happened before is missing
}

type group struct{ GroupID, Name string }

// crowd reads people and groups. Only its own goroutine uses it.
type crowd struct {
	*source
	known map[string]*roster
	pages int       // of all groups in the last round
	since time.Time // when the oldest part was read
}

// roster is who was in a group.
type roster struct {
	people []string
	total  int
	at     time.Time
}

const (
	many     = 300              // pages of groups in a round. With more, large groups are only counted
	large    = 100              // people in such a group
	complete = 10 * time.Minute // a large group is read at least this often
)

func (c *crowd) read(ctx context.Context) (*directory, error) {
	c.since = time.Now()
	d := &directory{in: map[string][]string{}, apps: map[string][]string{}}
	for {
		var page []user
		if err := c.get(ctx, fmt.Sprintf("users/search?maxResults=1000&startAt=%d", len(d.users)), &page); err != nil {
			return nil, err
		}
		if len(page) == 0 {
			break
		}
		cost(ctx, 2*len(page))
		d.users = append(d.users, page...)
	}
	if err := pages(ctx, c.source, "group/bulk?maxResults=50", func(page []group) error { d.groups = append(d.groups, page...); return nil }); err != nil {
		return nil, err
	}
	sparing := c.points || c.pages > many
	found := make([]*roster, len(d.groups))
	var eg errgroup.Group
	eg.SetLimit(8)
	for i, one := range d.groups {
		eg.Go(appkit.Calm(func() (err error) {
			found[i], err = c.members(ctx, one.GroupID, c.known[one.GroupID], sparing)
			return err
		}))
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	c.known, c.pages = map[string]*roster{}, 0
	for i, one := range d.groups {
		c.known[one.GroupID], d.in[one.GroupID] = found[i], found[i].people
		c.pages += len(found[i].people)/50 + 1
		if found[i].at.Before(c.since) {
			c.since = found[i].at
		}
	}
	var apps []struct {
		Key          string
		GroupDetails []group
	}
	if err := c.get(ctx, "applicationrole", &apps); err != nil {
		return nil, err
	}
	for _, a := range apps {
		for _, one := range a.GroupDetails {
			d.apps[a.Key] = append(d.apps[a.Key], one.GroupID)
		}
	}
	return d, nil
}

// members reads who is in a group, at most 50 on a page:
// https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-groups/
// When there is much to read, a large group is first only counted: a removal changes the number.
// Somebody who joins in the same minute can hide that, so the group is read again after some
// minutes in any case.
func (c *crowd) members(ctx context.Context, id string, old *roster, sparing bool) (*roster, error) {
	const at = "group/member?maxResults=%d&groupId=%s"
	next := &roster{at: time.Now()}
	if sparing && old != nil && old.total > large && old.total == len(old.people) && time.Since(old.at) < complete {
		var page struct {
			Values []user
			Total  *int
		}
		err := c.get(ctx, fmt.Sprintf(at, 1, url.QueryEscape(id)), &page)
		if err != nil && appkit.Status(err) != http.StatusNotFound {
			return nil, err
		}
		if cost(ctx, 2); err == nil && page.Total != nil && *page.Total == old.total {
			return old, nil
		}
	}
	err := pages(ctx, c.source, fmt.Sprintf(at, 50, url.QueryEscape(id)), func(page []user) error {
		for _, u := range page {
			next.people = append(next.people, u.AccountID)
		}
		return nil
	})
	if err != nil && appkit.Status(err) != http.StatusNotFound { // deleted meanwhile
		return nil, err
	}
	next.total = len(next.people)
	return next, nil
}

func (g *source) principals(d *directory, projects map[string]*project) []appkit.Principal {
	matches, member := map[string][]string{}, map[string]bool{}
	for _, u := range d.users {
		if u.Active && u.AccountType == "atlassian" { // customers of the portal and apps are left out
			matches[u.AccountID] = []string{g.name("user", u.AccountID)}
		}
	}
	for _, groups := range d.apps {
		for _, id := range groups {
			for _, u := range d.in[id] {
				member[u] = true
			}
		}
	}
	give := func(name string, users ...string) {
		for _, u := range users {
			if _, ok := matches[u]; ok {
				matches[u] = append(matches[u], name)
			}
		}
	}
	var out []appkit.Principal
	for _, one := range d.groups {
		id := g.name("group", one.GroupID)
		give(id, d.in[one.GroupID]...)
		out = append(out, appkit.Principal{ID: id, Kind: "group", Name: one.Name})
	}
	for _, p := range projects {
		for id, who := range p.actors {
			give(g.role(p, id), who.users...)
			for _, one := range who.groups {
				give(g.role(p, id), d.in[one]...)
			}
		}
		for _, h := range p.browse {
			for _, u := range d.people(p, h) {
				if member[u] || h.Type == "anyone" { // without a product nobody gets in
					give(g.name("browse", p.ID), u)
				}
			}
		}
		for level, holders := range p.levels {
			for _, h := range holders {
				give(g.level(p, level), d.people(p, h)...)
			}
		}
	}
	g.own(d, projects, member, give)
	for _, u := range d.users {
		if m := matches[u.AccountID]; m != nil {
			one := appkit.Principal{ID: g.name("user", u.AccountID), Kind: "person", Name: u.DisplayName, Email: strings.ToLower(u.EmailAddress), Matches: m}
			if u.EmailAddress == "" {
				one.State, one.Note = appkit.Partly, "this person hides the mail address in the Atlassian profile, so the person cannot be found by it"
			}
			out = append(out, one)
		}
	}
	return out
}

// own gives people what issues name them as: the reporter as the scheme's reporter, and so on.
// Only what the schemes have now counts, so nobody matches a holder that was taken out.
func (g *source) own(d *directory, projects map[string]*project, member map[string]bool, give func(string, ...string)) {
	places := map[string][]holder{}
	if slices.ContainsFunc(slices.Collect(maps.Values(projects)), func(p *project) bool { return p.plain }) {
		for u := range member {
			give(g.licensed("user", u), u)
		}
		for _, one := range d.groups {
			for _, u := range d.in[one.GroupID] {
				if member[u] {
					give(g.licensed("group", one.GroupID), u)
				}
			}
		}
	}
	add := func(place string, holders []holder) {
		own := slices.DeleteFunc(slices.Clone(holders), func(h holder) bool { return !perIssue[h.Type] })
		if old, twice := places[place]; twice { // read twice in one round: only what both answers say
			own = slices.DeleteFunc(own, func(h holder) bool {
				return !slices.ContainsFunc(old, func(o holder) bool { return o.Type == h.Type && o.Value == h.Value })
			})
		}
		places[place] = own
	}
	for _, p := range projects {
		if p.why != "" || p.plain {
			continue
		}
		add(g.schemeOf(p), p.browse)
		for level, holders := range p.levels {
			add(levelPlace(level), holders)
		}
	}
	for place, holders := range places {
		for _, h := range holders {
			if h.Type == "groupCustomField" {
				for _, one := range d.groups {
					for _, u := range d.in[one.GroupID] {
						if member[u] {
							give(g.as(h, place, "group", one.GroupID), u)
						}
					}
				}
				continue
			}
			for _, u := range d.users {
				if member[u.AccountID] { // without a product nobody gets in
					give(g.as(h, place, "user", u.AccountID), u.AccountID)
				}
			}
		}
	}
}

// people lists whom a fixed holder means.
func (d *directory) people(p *project, h holder) []string {
	switch h.Type {
	case "anyone":
		all := make([]string, len(d.users))
		for i, u := range d.users {
			all[i] = u.AccountID
		}
		return all
	case "applicationRole":
		var all []string
		for app, groups := range d.apps {
			if h.Value == "" || h.Value == app {
				for _, one := range groups {
					all = append(all, d.in[one]...)
				}
			}
		}
		return all
	case "group":
		return d.in[h.Value]
	case "projectLead":
		return []string{p.Lead.AccountID}
	case "projectRole":
		who := p.actors[h.Value]
		all := slices.Clone(who.users)
		for _, one := range who.groups {
			all = append(all, d.in[one]...)
		}
		return all
	case "user":
		if h.Value == "" {
			return []string{h.User.AccountID}
		}
		return []string{h.Value}
	}
	return nil
}
