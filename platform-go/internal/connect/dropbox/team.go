package dropbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/docstore"
)

// space is what Dropbox calls a namespace: a team folder, a shared folder or the private folder of
// a member. Every file is in exactly one. A shared folder inside another one is a space of its own.
type space struct {
	id, name string
	owner    string // the team member ID, of a private folder only

	tree tree

	mu     sync.Mutex
	access *appkit.Access // who may read what is in it
	chain  []string       // the folders that access was put together from
	seen   int64          // how much of the log was known then
	read   time.Time
	sure   bool            // Changes has looked at the rights in this process
	at     string          // the end of the change feed
	looked time.Time       // when it was the end
	owed   map[string]bool // files that a listing says are gone
}

const prefix = "ns:"

func (s *source) space(drive string) *space {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.spaces[strings.TrimPrefix(drive, prefix)]
}

type member struct {
	ID      string `json:"team_member_id"`
	Account string `json:"account_id"`
	Email   string
	Sure    bool `json:"email_verified"`
	Status  tag
	Name    struct {
		Display string `json:"display_name"`
	}
	Groups []string
	Home   string `json:"member_folder_id"`
	Root   string `json:"root_folder_id"`
}

func (m member) active() bool { return m.Status.Tag == "active" }

// whoami finds the administrator who allowed the app. Folders of the team are read in this name.
func (s *source) whoami(ctx context.Context) error {
	var out struct {
		Admin member `json:"admin_profile"`
	}
	err := s.ask(ctx, nil, "team/token/get_authenticated_admin", nil, &out)
	if appkit.Lasting(err) {
		return connect.Fatal(fmt.Errorf("this is not the login of an administrator of a Dropbox team with the permission team_info.read. "+
			"Personal accounts cannot be read, because they do not tell who may see what: %w", err))
	}
	if err != nil {
		return err
	}
	if out.Admin.ID == "" {
		return errors.New("Dropbox did not say which administrator allowed the app")
	}
	s.mu.Lock()
	s.admin = out.Admin.ID
	s.mu.Unlock()
	return nil
}

type more struct {
	Cursor string
	More   bool `json:"has_more"`
}

// members lists the people of the team, each with their groups.
func (s *source) members(ctx context.Context) ([]member, error) {
	var out []member
	in, route := any(map[string]any{"limit": 1000}), "team/members/list_v2"
	for {
		var page struct {
			more
			Members []struct{ Profile member }
		}
		if err := s.ask(ctx, nil, route, in, &page); err != nil {
			return nil, err
		}
		for _, m := range page.Members {
			out = append(out, m.Profile)
		}
		if !page.More {
			break
		}
		in, route = map[string]any{"cursor": page.Cursor}, "team/members/list/continue_v2"
	}
	roots := map[string]bool{}
	for _, m := range out {
		if m.Root != "" && m.Root != m.Home {
			roots[m.Root] = true
		}
	}
	s.mu.Lock()
	s.roots = roots
	s.mu.Unlock()
	return out, nil
}

type group struct {
	ID   string `json:"group_id"`
	Name string `json:"group_name"`
}

func (s *source) groups(ctx context.Context) ([]group, error) {
	var out []group
	in, route := any(map[string]any{"limit": 1000}), "team/groups/list"
	for {
		var page struct {
			more
			Groups []group
		}
		if err := s.ask(ctx, nil, route, in, &page); err != nil {
			return nil, err
		}
		if out = append(out, page.Groups...); !page.More {
			return out, nil
		}
		in, route = map[string]any{"cursor": page.Cursor}, "team/groups/list/continue"
	}
}

// archives notes which team folders were archived. Nobody can open these, but Dropbox still tells
// who their members were.
func (s *source) archives(ctx context.Context) error {
	closed := map[string]bool{}
	in, route := any(map[string]any{"limit": 1000}), "team/team_folder/list"
	for {
		var page struct {
			more
			Folders []struct {
				ID     string `json:"team_folder_id"`
				Status tag
			} `json:"team_folders"`
		}
		if err := s.ask(ctx, nil, route, in, &page); err != nil {
			return err
		}
		for _, f := range page.Folders {
			if f.Status.Tag != "active" {
				closed[f.ID] = true
			}
		}
		if !page.More {
			break
		}
		in, route = map[string]any{"cursor": page.Cursor}, "team/team_folder/list/continue"
	}
	s.mu.Lock()
	s.closed = closed
	s.mu.Unlock()
	return nil
}

// Drives lists the spaces that were chosen.
func (s *source) Drives(ctx context.Context) ([]docstore.Drive, error) {
	if err := s.whoami(ctx); err != nil {
		return nil, err
	}
	list, err := s.members(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.archives(ctx); err != nil {
		return nil, err
	}
	people := map[string]member{}
	for _, m := range list {
		if m.active() {
			people[m.ID] = m
		}
	}
	found := map[string]*space{} // Dropbox may name one twice
	var out []docstore.Drive
	in, route := any(map[string]any{"limit": 1000}), "team/namespaces/list"
	for {
		var page struct {
			more
			Spaces []struct {
				ID    string `json:"namespace_id"`
				Name  string
				Type  tag    `json:"namespace_type"`
				Owner string `json:"team_member_id"`
			} `json:"namespaces"`
		}
		if err := s.ask(ctx, nil, route, in, &page); err != nil {
			return nil, err
		}
		for _, n := range page.Spaces {
			sp := &space{id: n.ID, name: n.Name, owed: map[string]bool{}}
			switch n.Type.Tag {
			case "team_folder", "shared_folder":
				if !s.shared {
					continue
				}
			case "team_member_folder", "app_folder":
				who, ok := people[n.Owner]
				if !s.private || !ok || len(s.users) > 0 && !slices.Contains(s.users, strings.ToLower(who.Email)) {
					continue
				}
				sp.owner, sp.name = n.Owner, n.Name+" ("+who.Email+")"
			default: // team_member_root only shows the other ones in one place
				continue
			}
			if n.ID == "" || found[n.ID] != nil {
				continue
			}
			ok, err := s.chosen(ctx, sp)
			if err != nil {
				return nil, err
			}
			if ok {
				found[n.ID] = sp
				out = append(out, docstore.Drive{ID: prefix + n.ID, Name: sp.name})
			}
		}
		if !page.More {
			break
		}
		in, route = map[string]any{"cursor": page.Cursor}, "team/namespaces/list/continue"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range found {
		if old := s.spaces[id]; old != nil { // it knows its files
			found[id] = old
		}
	}
	s.spaces = found
	return out, nil
}

// chosen says whether a shared folder, or one that it is in, is among the chosen ones.
func (s *source) chosen(ctx context.Context, sp *space) (bool, error) {
	s.mu.Lock()
	closed := s.closed[sp.id]
	s.mu.Unlock()
	if sp.owner != "" || len(s.folders) == 0 {
		return !closed, nil
	}
	if closed {
		return false, nil
	}
	id, name := sp.id, sp.name
	for n := 0; id != "" && n < 50; n++ {
		if slices.Contains(s.folders, id) || slices.Contains(s.folders, strings.ToLower(name)) {
			return true, nil
		}
		m, err := s.meta(ctx, id)
		if appkit.Status(err) == http.StatusConflict {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if id = m.Parent; id != "" {
			up, err := s.meta(ctx, id)
			if appkit.Status(err) == http.StatusConflict {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			name = up.Name
		}
	}
	return false, nil
}

func personID(account string) string { return "dropbox/user/" + account }
func memberID(id string) string      { return "dropbox/member/" + id }
func groupID(id string) string       { return "dropbox/group/" + id }

// People lists the active members of the team and its groups. All of them take a few calls, so
// they are read anew each time.
func (s *source) People(ctx context.Context) ([]appkit.Principal, error) {
	groups, err := s.groups(ctx)
	if err != nil {
		return nil, err
	}
	list, err := s.members(ctx)
	if err != nil {
		return nil, err
	}
	var out []appkit.Principal
	for _, g := range groups {
		out = append(out, appkit.Principal{ID: groupID(g.ID), Kind: "group", Name: g.Name})
	}
	for _, m := range list {
		if !m.active() {
			continue
		}
		p := appkit.Principal{ID: memberID(m.ID), Kind: "person", Name: m.Name.Display, Email: strings.ToLower(m.Email), Matches: []string{memberID(m.ID)}}
		if !m.Sure { // it may be somebody else's
			p.Email, p.State, p.Note = "", appkit.Partly, "Dropbox did not verify the mail address of this person, so it opens nothing"
		}
		if m.Account != "" {
			p.Matches = append(p.Matches, personID(m.Account))
		}
		for _, g := range m.Groups {
			p.Matches = append(p.Matches, groupID(g))
		}
		out = append(out, p)
	}
	return out, nil
}
