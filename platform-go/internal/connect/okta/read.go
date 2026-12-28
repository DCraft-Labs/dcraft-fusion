package okta

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/directory"
)

// page is the size that Okta recommends for groups and members, and its default for people.
// https://developer.okta.com/docs/api/openapi/okta-management/management/group/listgroupusers
const page = 200

const perPage = "limit=200"

type user struct {
	ID, Status            string
	TransitioningToStatus string
	Profile               struct{ FirstName, LastName, DisplayName, Email, Login string }
}

type wireGroup struct {
	ID, Type, LastMembershipUpdated string
	Profile                         struct{ Name, Description string }
}

var (
	errNoID = errors.New("an answer of Okta holds an entry without an ID")
	errPart = connect.Fatal(errors.New("this login does not see the group Everyone, so it may see only some of the groups. Give it the role Read-only Administrator"))
)

// gone says whether the account was deactivated. Okta leaves those out of its list of people, so
// they are left out everywhere.
func (u user) gone() bool { return u.Status == "DEPROVISIONED" }

// person decides who may sign in: only ACTIVE. The others cannot open any app at this moment:
// STAGED and PROVISIONED never finished their first sign-in, RECOVERY and PASSWORD_EXPIRED must
// set a password first, LOCKED_OUT must be unlocked, SUSPENDED was stopped by an administrator.
// When this ends, an event says so. An unknown status counts as not active.
// https://help.okta.com/en-us/content/topics/users-groups-profiles/usgp-end-user-states.htm
//
// The second address is left out: it is a private one, for recovery.
func (u user) person() directory.Person {
	name := u.Profile.DisplayName
	if name == "" {
		name = strings.TrimSpace(u.Profile.FirstName + " " + u.Profile.LastName)
	}
	return directory.Person{ID: u.ID, Name: name, Email: u.Profile.Email, Login: u.Profile.Login,
		Active: u.Status == "ACTIVE" && u.TransitioningToStatus != "DEPROVISIONED"}
}

func (g *group) describe(w wireGroup) {
	g.name, g.about, g.kind, g.newest = w.Profile.Name, w.Profile.Description, w.Type, w.LastMembershipUpdated
}

// whole refuses a login that sees only some of the groups: the rest would look deleted. The
// group Everyone exists in each organisation, but is kept from administrators of single groups.
// https://developer.okta.com/docs/api/openapi/okta-management/management/group/listgroups
func (a *api) whole(ctx context.Context) error {
	found := false
	err := each(ctx, a, "/api/v1/groups?"+perPage+"&filter="+url.QueryEscape(`type eq "BUILT_IN"`), urgent, func(w wireGroup) error {
		one := &group{}
		one.describe(w)
		found = found || one.everyone()
		return nil
	})
	if err != nil {
		return fmt.Errorf("groups cannot be read: %w", err)
	}
	if !found {
		return errPart
	}
	return nil
}

// everything reads all people, groups and members.
func (a *api) everything(ctx context.Context, sh share) (*state, error) {
	st := &state{groups: map[string]*group{}}
	var err error
	if st.people, err = a.people(ctx, sh); err != nil {
		return nil, err
	}
	var order []string
	err = each(ctx, a, "/api/v1/groups?"+perPage, sh, func(w wireGroup) error {
		if w.ID == "" {
			return errNoID
		}
		one := &group{}
		one.describe(w)
		if st.groups[w.ID] == nil {
			order = append(order, w.ID)
		}
		st.groups[w.ID] = one
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("groups cannot be read: %w", err)
	}
	// Without the group Everyone this login sees only a part, see whole.
	if !slices.ContainsFunc(order, func(id string) bool { return st.groups[id].everyone() }) {
		return nil, errPart
	}
	hidden, read := 0, 0
	for _, id := range order {
		one := st.groups[id]
		if one.everyone() {
			continue
		}
		there, err := a.fill(ctx, id, one, sh)
		if err != nil {
			return nil, err
		}
		if !there {
			delete(st.groups, id)
			continue
		}
		read++
		if one.hidden != "" {
			hidden++
		}
	}
	if hidden > 0 && hidden == read {
		return nil, connect.Fatal(errors.New("Okta does not let this login read the members of any group. Give it the role Read-only Administrator"))
	}
	return st, nil
}

func (a *api) people(ctx context.Context, sh share) (map[string]directory.Person, error) {
	out, ids := map[string]directory.Person{}, map[string]bool{}
	err := each(ctx, a, "/api/v1/users?"+perPage, sh, func(u user) error {
		if u.ID == "" {
			return errNoID
		}
		ids[u.ID] = true
		if !u.gone() {
			out[u.ID] = u.person()
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("people cannot be read: %w", err)
	}
	if len(ids) == 0 {
		// Whoever made this login is a person too, so an empty list cannot be right.
		return nil, errors.New("Okta gave an empty list of people")
	}
	return out, nil
}

// fill reads the members of a group. It returns false when the group does not exist any more.
func (a *api) fill(ctx context.Context, id string, one *group, sh share) (bool, error) {
	members, began := map[string]bool{}, one.newest
	err := each(ctx, a, "/api/v1/groups/"+url.PathEscape(id)+"/users?"+perPage, sh, func(u user) error {
		if u.ID == "" {
			return errNoID
		}
		members[u.ID] = true
		return nil
	})
	switch appkit.Status(err) {
	case http.StatusNotFound:
		return a.describe(ctx, id, one, sh, err)
	case http.StatusForbidden:
		one.hidden, one.members, err = "Okta does not let this login read the members of this group", nil, nil
	default:
		if err != nil {
			return false, fmt.Errorf("the members of a group cannot be read: %w", err)
		}
		one.hidden, one.members = "", members
	}
	one.stamp, one.read = began, time.Now()
	return true, nil
}

// describe asks for the group itself. Only when Okta does not know it either, it is deleted.
func (a *api) describe(ctx context.Context, id string, one *group, sh share, before error) (bool, error) {
	var w wireGroup
	_, err := a.get(ctx, "/api/v1/groups/"+url.PathEscape(id), sh, &w)
	switch {
	case appkit.Status(err) == http.StatusNotFound:
		return false, nil
	case err != nil:
		return false, fmt.Errorf("a group cannot be read: %w", err)
	case w.ID != id:
		return false, errNoID
	case before != nil:
		return false, before // the group is there, but its members were not found
	}
	one.describe(w)
	return true, nil
}
