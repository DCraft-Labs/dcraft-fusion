// Package directory copies people, groups and who is in them from an identity system, such as
// Okta or Microsoft Entra. The same reading serves two readers: tables for the destinations, and
// the control plane, whose access rules ask which groups a caller is in (see push.go).
package directory

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
)

// Person is one account.
type Person struct {
	ID     string
	Name   string
	Email  string   // the main address
	Login  string   // the name for signing in
	Mails  []string // further addresses
	Active bool     // may sign in now
}

// Group is one group.
type Group struct {
	ID, Name, About string
	// Hidden says why its members could not be read. Then nobody gets anything through it.
	Hidden string
}

// Roster is everything a directory holds at one moment.
type Roster struct {
	People []Person
	Groups []Group
	// Members are the direct members of each group: IDs of people, or of groups.
	Members map[string][]string
}

// System is one identity system.
type System interface {
	Check(ctx context.Context) error
	// Roster returns everything, never a part: what is missing counts as gone. A System may keep
	// what it knows and ask only for changes; the caller must not change the answer.
	Roster(ctx context.Context) (*Roster, error)
	Close() error
}

// Kind describes a type of directory.
type Kind struct {
	Name string // the connector_type, also the schema of its tables
	Open func(s connect.Settings) (System, error)
	// NamesAreSafe says that only administrators make groups and that no two have the same name.
	// Otherwise somebody could make a group with the name of another one, so rules use only IDs.
	NamesAreSafe bool
}

var (
	kinds      = map[string]Kind{}
	errUnknown = errors.New("this version cannot read this kind of directory")
)

// Register makes a kind known as a source and to the control plane.
func Register(k Kind) {
	kinds[k.Name] = k
	connect.RegisterSource(k.Name, func(_ context.Context, s connect.Settings) (connect.Source, error) {
		sys, err := k.Open(s)
		if err != nil {
			return nil, err
		}
		return &source{kind: k, sys: sys, every: Every(s)}, nil
	})
}

// Every is how often a directory is read.
func Every(s connect.Settings) time.Duration {
	return time.Duration(appkit.Between(s.Int("poll_seconds", 30), 10, 3600)) * time.Second
}

// belongs lists the groups of each person, through nested groups. direct tells which of them
// hold the person itself. People who may not sign in are in no group.
func (r *Roster) belongs() (all map[string][]string, direct map[string]map[string]bool) {
	people, hidden := map[string]bool{}, map[string]bool{}
	for _, p := range r.People {
		if p.Active {
			people[p.ID] = true
		}
	}
	for _, g := range r.Groups {
		hidden[g.ID] = g.Hidden != ""
	}
	var in appkit.Groups
	direct = map[string]map[string]bool{}
	for _, g := range r.Groups {
		if hidden[g.ID] {
			continue
		}
		for _, m := range r.Members[g.ID] {
			if _, group := hidden[m]; group {
				in.Nested(m, g.ID)
			} else if people[m] {
				in.Person(m, g.ID)
				if direct[m] == nil {
					direct[m] = map[string]bool{}
				}
				direct[m][g.ID] = true
			}
		}
	}
	all = map[string][]string{}
	for id := range people {
		if g := in.Of(id); len(g) > 0 {
			all[id] = g
		}
	}
	return all, direct
}

func layouts(schema string) []connect.Table {
	text := func(name string) connect.Column {
		return connect.Column{Name: name, Type: connect.String, Nullable: true}
	}
	id := func(name string) connect.Column { return connect.Column{Name: name, Type: connect.String} }
	yes := func(name string) connect.Column { return connect.Column{Name: name, Type: connect.Boolean} }
	return []connect.Table{
		{Schema: schema, Name: "groups", Keys: []string{"group_id"}, Columns: []connect.Column{id("group_id"), text("name"), text("about"), yes("members_known"), text("note")}},
		{Schema: schema, Name: "members", Keys: []string{"group_id", "person_id"}, Columns: []connect.Column{id("group_id"), id("person_id"), yes("direct")}},
		{Schema: schema, Name: "people", Keys: []string{"person_id"}, Columns: []connect.Column{id("person_id"), text("name"), text("email"), text("login"), yes("active"), {Name: "other_mails", Type: connect.List}}},
	}
}

// rows writes people and groups. Memberships are handled apart, because there can be millions.
func (r *Roster) rows() map[string][]map[string]any {
	out := map[string][]map[string]any{"groups": {}, "people": {}}
	for _, g := range r.Groups {
		out["groups"] = append(out["groups"], map[string]any{"group_id": g.ID, "name": appkit.Text(g.Name), "about": appkit.Text(g.About),
			"members_known": g.Hidden == "", "note": appkit.Text(g.Hidden)})
	}
	for _, p := range r.People {
		mails := slices.Clone(p.Mails)
		if mails == nil {
			mails = []string{}
		}
		out["people"] = append(out["people"], map[string]any{"person_id": p.ID, "name": appkit.Text(p.Name), "email": appkit.Text(strings.ToLower(p.Email)),
			"login": appkit.Text(p.Login), "active": p.Active, "other_mails": mails})
	}
	return out
}
