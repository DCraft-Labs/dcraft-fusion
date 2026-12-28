package dropbox

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/docstore"
)

// vault keeps the members of shared folders for a short while, because folders inside a folder
// have its members too.
type vault struct {
	mu sync.Mutex
	at map[string]*shelf
	by map[string]string // the ID of the folder to the ID of its space
}

type shelf struct {
	mu   sync.Mutex
	in   *grants
	seen int64 // see hub
	read time.Time
}

func (v *vault) shelf(id string) *shelf {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.at == nil {
		v.at, v.by = map[string]*shelf{}, map[string]string{}
	}
	if v.at[id] == nil {
		v.at[id] = &shelf{}
	}
	return v.at[id]
}

func (v *vault) space(folder string) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.by[folder]
}

// about is what Dropbox says about a shared folder, SharedFolderMetadata in sharing.stone.
type about struct {
	Name    string
	Parent  string `json:"parent_shared_folder_id"`
	Inherit *tag   `json:"access_inheritance"`
	Folder  string `json:"folder_id"`
}

func (s *source) meta(ctx context.Context, id string) (about, error) {
	var out about
	err := s.ask(ctx, &space{id: id}, "sharing/get_folder_metadata", map[string]any{"shared_folder_id": id}, &out)
	if err == nil && out.Folder != "" {
		s.vault.shelf(id)
		s.vault.mu.Lock()
		s.vault.by[out.Folder] = id
		s.vault.mu.Unlock()
	}
	return out, err
}

// grants is who was let into one folder or file.
type grants struct {
	who    []string
	odd    bool // an entry could not be understood
	parent string
	closed bool // the folders above do not count
}

type membership struct {
	Access tag `json:"access_type"`
	User   *struct {
		Account string `json:"account_id"`
	}
	Group *struct {
		ID   string `json:"group_id"`
		Same bool   `json:"same_team"`
	}
}

// invited reads the members of a folder or file. Who was invited but has not joined yet is in a
// list of its own and may not open it. SharedFolderMembers and SharedFileMembers in sharing.stone.
func (s *source) invited(ctx context.Context, sp *space, route string, question map[string]any, out *grants) error {
	in := any(question)
	for {
		var page struct {
			Users, Groups []membership
			Cursor        string
		}
		if err := s.ask(ctx, sp, route, in, &page); err != nil {
			return err
		}
		for _, m := range append(page.Users, page.Groups...) {
			out.add(m)
		}
		if page.Cursor == "" {
			return nil
		}
		if in = map[string]any{"cursor": page.Cursor}; len(question) > 0 {
			route, question = route+"/continue", nil
		}
	}
}

func (g *grants) add(m membership) {
	switch m.Access.Tag {
	case "owner", "editor", "viewer", "viewer_no_comment":
	case "traverse", "no_access": // may see names on the way to another folder, or nothing
		return
	default:
		g.odd = true
		return
	}
	switch {
	case m.User != nil && m.User.Account != "":
		g.who = append(g.who, personID(m.User.Account))
	case m.Group != nil && m.Group.ID != "" && m.Group.Same:
		g.who = append(g.who, groupID(m.Group.ID))
	default: // also a group of another team, whose members we cannot know
		g.odd = true
	}
}

// folder reads who is a member of a shared folder itself.
func (s *source) folder(ctx context.Context, id string) (*grants, error) {
	at := s.vault.shelf(id)
	at.mu.Lock()
	defer at.mu.Unlock()
	if at.in != nil && at.seen >= s.log.last([]string{id}) && time.Since(at.read) < s.pause()/2 {
		return at.in, nil
	}
	at.in = nil
	seen, began := s.log.now(), time.Now()
	m, err := s.meta(ctx, id)
	if err != nil {
		return nil, err
	}
	got := &grants{parent: m.Parent}
	if m.Inherit != nil && m.Inherit.Tag != "inherit" {
		got.closed, got.odd = true, m.Inherit.Tag != "no_inherit"
	}
	if err := s.invited(ctx, &space{id: id}, "sharing/list_folder_members", map[string]any{"shared_folder_id": id, "limit": 1000}, got); err != nil {
		return nil, err
	}
	at.in, at.seen, at.read = got, seen, began
	return got, nil
}

// pause is the time between two readings of the members of a folder that the log did not name.
// Many folders take turns, so that the calls stay within what Dropbox bears.
func (s *source) pause() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return max(s.rights, time.Duration(float64(8*len(s.spaces))/perSecond*float64(time.Second)))
}

// readers puts together who may read what is in a space: its members, and those of the folders
// that it is in. Dropbox tells for each folder only the members of the folder itself.
func (s *source) readers(ctx context.Context, sp *space) (appkit.Access, []string, error) {
	if sp.owner != "" {
		return appkit.Access{State: appkit.Known, Readers: []string{memberID(sp.owner)}}, nil, nil
	}
	s.mu.Lock()
	roots, archived := s.roots, s.closed
	s.mu.Unlock()
	out, chain, inherits := appkit.Access{State: appkit.Known}, []string(nil), true
	partly := func(note string) { out.State, out.Note = appkit.Partly, note }
	for id := sp.id; id != ""; {
		if slices.Contains(chain, id) || len(chain) > 50 {
			return appkit.Hidden("Dropbox did not say in which folders this one is"), chain, nil
		}
		if chain = append(chain, id); archived[id] {
			return appkit.Hidden("the team folder is archived, so nobody can open it"), chain, nil
		}
		if id != sp.id && roots[id] {
			// Everybody is a member of the main folder of a team, only to see the names in it.
			if inherits {
				partly("members of the main folder of the team were left out")
			}
			break
		}
		g, err := s.folder(ctx, id)
		if appkit.Lasting(err) && appkit.Status(err) != http.StatusUnauthorized {
			if id == sp.id {
				return appkit.Hidden("Dropbox did not let us read who the members of this folder are"), chain, nil
			}
			if inherits {
				partly("the members of a folder above could not be read and were left out")
			}
			break
		}
		if err != nil {
			return out, nil, err
		}
		if inherits {
			if out.Readers = append(out.Readers, g.who...); g.odd {
				partly("one entry could not be read and was left out")
			}
		}
		inherits, id = inherits && !g.closed, g.parent // goes on in any case: a folder above may be archived
	}
	return out, chain, nil
}

// may returns who may read what is in a space. Only Changes reads it anew, and then hands the
// space itself on as an item, so that no file keeps what was true before.
func (s *source) may(ctx context.Context, sp *space, fresh bool) (appkit.Access, error) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if sp.access != nil && (!fresh || sp.sure && sp.seen >= s.log.last(sp.chain) && time.Since(sp.read) < s.pause()) {
		return *sp.access, nil
	}
	seen, began := s.log.now(), time.Now()
	got, chain, err := s.readers(ctx, sp)
	if err != nil {
		sp.access = nil
		return got, err
	}
	if chain == nil {
		chain = []string{sp.id}
	}
	sp.access, sp.chain, sp.seen, sp.read, sp.sure = &got, chain, seen, began, sp.sure || fresh
	return got, nil
}

// Rights are those of the space, and for a file also of the people it was shared with.
func (s *source) Rights(ctx context.Context, it docstore.Item) (appkit.Access, error) {
	sp := s.space(it.Drive)
	if sp == nil {
		return appkit.Hidden("the folder of this file is no longer there"), nil
	}
	out, err := s.may(ctx, sp, false)
	if err != nil || it.Folder || out.State != appkit.Known && out.State != appkit.Partly {
		return out, err
	}
	out.Readers = slices.Clone(out.Readers)
	e, _ := it.Extra.(entry)
	if e.Explicit != nil && !*e.Explicit {
		return out, nil
	}
	got := &grants{}
	err = s.invited(ctx, sp, "sharing/list_file_members", map[string]any{"file": e.ID, "include_inherited": false, "limit": 300}, got)
	if appkit.Status(err) == http.StatusUnauthorized {
		if shut, err := s.shut(ctx, sp, err); !shut {
			return appkit.Access{}, err
		}
		return appkit.Hidden("the owner of this file is no longer active"), nil
	}
	switch {
	case appkit.Lasting(err) && !errors.Is(err, appkit.ErrInternal):
		out.State, out.Note = appkit.Partly, "the people this file was shared with could not be read and were left out"
	case err != nil:
		return appkit.Access{}, err
	case got.odd:
		out.State, out.Note = appkit.Partly, "one entry could not be read and was left out"
	}
	out.Readers = append(out.Readers, got.who...)
	return out, nil
}
