// Package entra reads people, groups and memberships from Microsoft Entra ID with the change
// feeds of Microsoft Graph. SharePoint uses the same reading for its rights.
// https://learn.microsoft.com/en-us/graph/delta-query-groups
package entra

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"dcraft/platform/internal/connect/appkit"
)

// User is one account.
type User struct {
	ID, DisplayName, Mail, UserPrincipalName, UserType string
	AccountEnabled                                     *bool
}

// Enabled says whether the account may sign in. When Graph does not say it, it may not.
func (u User) Enabled() bool { return u.AccountEnabled != nil && *u.AccountEnabled }

// Group is one group with its direct members.
type Group struct {
	ID, DisplayName, Description, Visibility string
	Members                                  map[string]bool // people and groups, by ID
	Owners                                   map[string]bool
}

// Hidden says whether Graph keeps the members of the group to itself. They are then missing from
// the feed, so nobody gets anything through the group.
func (g *Group) Hidden() bool { return g.Visibility == "HiddenMembership" }

// Everything is read again after this time, in case the feed missed something.
const again = 6 * time.Hour

// Tracker keeps people and groups up to date. The first Update reads everything, the next ones
// only what changed.
type Tracker struct {
	Base string // the address of Graph
	// Get follows an address of Graph. It must refuse every other one, because it sends the token.
	Get func(ctx context.Context, address string, out any) error

	Users  map[string]User
	Groups map[string]*Group

	users, groups string // where the feeds go on
	whole         time.Time
}

type change struct {
	User
	Description, Visibility string
	Removed                 *struct{}  `json:"@removed"`
	Members                 []relation `json:"members@delta"`
	Owners                  []relation `json:"owners@delta"`
}

type relation struct {
	ID      string
	Removed *struct{} `json:"@removed"`
}

type page struct {
	Value []change `json:"value"`
	Next  string   `json:"@odata.nextLink"`
	Delta string   `json:"@odata.deltaLink"`
}

// Update asks for what changed. After an error nothing may be used until the next Update works.
func (t *Tracker) Update(ctx context.Context) error {
	if t.whole.IsZero() || time.Since(t.whole) > again {
		return t.start(ctx)
	}
	err := t.follow(ctx)
	if appkit.Status(err) == http.StatusGone || appkit.Status(err) == http.StatusBadRequest {
		return t.start(ctx) // the place in the feed is too old, or was thrown away
	}
	if err != nil {
		t.whole = time.Time{} // part of a page may be applied already
	}
	return err
}

func (t *Tracker) start(ctx context.Context) error {
	next := Tracker{Base: t.Base, Get: t.Get, Users: map[string]User{}, Groups: map[string]*Group{}, whole: time.Now(),
		users: t.Base + "/users/delta?" + url.Values{"$select": {"id,displayName,mail,userPrincipalName,accountEnabled,userType"}}.Encode(),
		// Without "members" in this list the feed says nothing about memberships.
		groups: t.Base + "/groups/delta?" + url.Values{"$select": {"id,displayName,description,visibility,members,owners"}}.Encode()}
	if err := next.follow(ctx); err != nil {
		return err
	}
	// Base and Get stay as they are: others read them at the same time.
	t.Users, t.Groups, t.users, t.groups, t.whole = next.Users, next.Groups, next.users, next.groups, next.whole
	return nil
}

func (t *Tracker) follow(ctx context.Context) error {
	var err error
	if t.users, err = t.feed(ctx, t.users, t.user); err != nil {
		return err
	}
	t.groups, err = t.feed(ctx, t.groups, t.group)
	return err
}

func (t *Tracker) feed(ctx context.Context, at string, take func(change)) (string, error) {
	for {
		var p page
		if err := t.Get(ctx, at, &p); err != nil {
			return at, err
		}
		for _, c := range p.Value {
			take(c)
		}
		switch {
		case p.Next != "":
			at = p.Next
		case p.Delta != "":
			return p.Delta, nil
		default:
			return at, errors.New("Microsoft Graph did not say where its change feed goes on")
		}
	}
}

func (t *Tracker) user(c change) {
	if c.Removed != nil {
		// The feed of groups does not tell that a deleted account left them. It is not needed: who
		// is not in Users is in no group.
		delete(t.Users, c.ID)
		return
	}
	t.Users[c.ID] = c.User
}

func (t *Tracker) group(c change) {
	if c.Removed != nil {
		delete(t.Groups, c.ID)
		return
	}
	g := t.Groups[c.ID]
	if g == nil {
		g = &Group{ID: c.ID, Members: map[string]bool{}, Owners: map[string]bool{}}
		t.Groups[c.ID] = g
	}
	g.DisplayName, g.Description, g.Visibility = c.DisplayName, c.Description, c.Visibility
	// One group can come in several pages, each with other members, so they are added up.
	apply(g.Members, c.Members)
	apply(g.Owners, c.Owners)
}

func apply(to map[string]bool, list []relation) {
	for _, r := range list {
		if r.Removed != nil {
			delete(to, r.ID)
		} else {
			to[r.ID] = true
		}
	}
}
