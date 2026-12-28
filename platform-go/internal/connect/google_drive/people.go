package google_drive

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
)

type person struct {
	ID                          string
	PrimaryEmail                string
	Aliases, NonEditableAliases []string
	Name                        struct{ FullName string }
	Suspended, Archived         bool
}

type group struct {
	ID, Email, Name             string
	DirectMembersCount          string
	Aliases, NonEditableAliases []string
}

// known is what was read about the members of a group.
type known struct {
	members []member
	count   string // what the list of groups said about it then
	at      time.Time
	hidden  bool
}

type member struct{ ID, Email, Type, Status string }

// Google allows 2,400 questions a minute. The list of groups says how many people are directly in
// each one: a group whose number changed is read at once. The number stays the same when one
// person takes the place of another, so all the others are read too, the oldest first, as many as
// fit into this many questions. With fewer groups than that, every reading is complete.
// https://developers.google.com/workspace/admin/directory/v1/limits
const groupsPerRound = 1500

// People reads the directory: people, groups and who is in them.
func (g *source) People(ctx context.Context) ([]appkit.Principal, error) {
	if g.admin == "" {
		return nil, connect.Fatal(errors.New("the table principals needs an administrator of Google Workspace for reading people and groups. Enter one, or leave the table out"))
	}
	c := g.client(g.admin, true)
	var people []person
	if err := pages(ctx, c, g.directory+"/users", url.Values{"customer": {"my_customer"}, "maxResults": {"500"},
		"fields": {"nextPageToken,users(id,primaryEmail,aliases,nonEditableAliases,name/fullName,suspended,archived)"}},
		func(in struct{ Users []person }) { people = append(people, in.Users...) }); err != nil {
		return nil, err
	}
	var groups []group
	if err := pages(ctx, c, g.directory+"/groups", url.Values{"customer": {"my_customer"}, "maxResults": {"200"},
		"fields": {"nextPageToken,groups(id,email,name,directMembersCount,aliases,nonEditableAliases)"}},
		func(in struct{ Groups []group }) { groups = append(groups, in.Groups...) }); err != nil {
		return nil, err
	}
	old, next := g.crowd, make(map[string]*known, len(groups))
	var due []group
	for _, one := range groups {
		k := old[one.ID]
		if k == nil || k.count != one.DirectMembersCount {
			due = append(due, one)
			continue
		}
		next[one.ID] = k
	}
	rest := slices.DeleteFunc(slices.Clone(groups), func(one group) bool { return next[one.ID] == nil })
	slices.SortFunc(rest, func(a, b group) int { return next[a.ID].at.Compare(next[b.ID].at) })
	due = append(due, rest[:min(len(rest), max(0, g.perRound-len(due)))]...)
	read := make([]*known, len(due))
	eg, ectx := errgroup.WithContext(ctx)
	eg.SetLimit(8)
	for i, one := range due {
		eg.Go(appkit.Calm(func() error {
			k := &known{count: one.DirectMembersCount, at: time.Now()}
			err := pages(ectx, c, g.directory+"/groups/"+url.PathEscape(one.ID)+"/members", url.Values{"maxResults": {"200"},
				"fields": {"nextPageToken,members(id,email,type,status)"}},
				func(in struct{ Members []member }) { k.members = append(k.members, in.Members...) })
			if s := appkit.Status(err); s == 403 && !appkit.Setup(err) && appkit.Lasting(err) || s == 404 {
				k.members, k.hidden, err = nil, true, nil
			}
			read[i] = k
			return err
		}))
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	for i, one := range due {
		next[one.ID] = read[i]
	}
	oldest := time.Now()
	for _, k := range next {
		if k.at.Before(oldest) {
			oldest = k.at
		}
	}
	g.mu.Lock()
	g.crowd, g.since = next, oldest
	g.mu.Unlock()
	return principals(people, groups, next), nil
}

// PeopleSince is when the oldest part of the last answer of People was read.
func (g *source) PeopleSince() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.since
}

func principals(people []person, groups []group, crowd map[string]*known) []appkit.Principal {
	var in appkit.Groups
	var out []appkit.Principal
	ours, outside := map[string]bool{}, map[string]member{}
	for _, p := range people {
		ours[p.ID] = true
	}
	const everybody = "everybody"
	for _, one := range groups {
		for _, m := range crowd[one.ID].members {
			switch m.Type {
			case "GROUP":
				in.Nested(m.ID, one.ID)
			case "CUSTOMER":
				in.Nested(everybody, one.ID)
			case "USER":
				if m.Status == "SUSPENDED" {
					continue
				}
				in.Person(m.ID, one.ID)
				if !ours[m.ID] && m.Email != "" {
					outside[m.ID] = m
				}
			}
		}
	}
	mails := map[string][]string{}
	for _, one := range groups {
		for _, mail := range append([]string{one.Email}, append(one.Aliases, one.NonEditableAliases...)...) {
			mails[one.ID] = append(mails[one.ID], groupID(mail))
		}
		p := appkit.Principal{ID: "google/id/" + one.ID, Kind: "group", Name: one.Name}
		if crowd[one.ID].hidden {
			p.State, p.Note = appkit.Unknown, "Google did not let us read its members, so nobody sees anything through it"
		}
		out = append(out, p)
	}
	matches := func(id string, inside bool) (list []string) {
		around := in.Of(id)
		if inside {
			around = append(around, in.Around(everybody)...)
		}
		for _, gid := range around {
			list = append(list, mails[gid]...)
		}
		return list
	}
	for _, p := range people {
		if p.Suspended || p.Archived {
			continue // cannot sign in, so sees nothing
		}
		one := appkit.Principal{ID: "google/id/" + p.ID, Kind: "person", Name: p.Name.FullName, Email: strings.ToLower(p.PrimaryEmail), Matches: matches(p.ID, true)}
		for _, mail := range append([]string{p.PrimaryEmail}, append(p.Aliases, p.NonEditableAliases...)...) {
			one.Matches = append(one.Matches, userID(mail))
		}
		if _, domain, ok := strings.Cut(strings.ToLower(p.PrimaryEmail), "@"); ok {
			one.Matches = append(one.Matches, "google/domain/"+domain)
		}
		out = append(out, one)
	}
	for id, m := range outside {
		out = append(out, appkit.Principal{ID: "google/id/" + id, Kind: "person", Email: strings.ToLower(m.Email),
			Matches: append(matches(id, false), userID(m.Email)), Note: "from outside the organisation"})
	}
	return out
}

// pages reads a list of the directory to its end.
func pages[T any](ctx context.Context, c *appkit.Client, address string, q url.Values, take func(T)) error {
	for {
		var next struct {
			Token string `json:"nextPageToken"`
		}
		var in T
		_, body, err := c.Do(ctx, appkit.Req{Method: "GET", URL: address + "?" + q.Encode()})
		if err != nil {
			return err
		}
		if err := errors.Join(c.Decode(body, &next), c.Decode(body, &in)); err != nil {
			return err
		}
		take(in)
		if next.Token == "" {
			return nil
		}
		q.Set("pageToken", next.Token)
	}
}
