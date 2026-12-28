package box

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/docstore"
)

func userID(id string) string  { return "box/user/" + id }
func groupID(id string) string { return "box/group/" + id }

// shelves keeps who was invited to each folder for a while: every file asks for all folders above
// it. An event about a folder throws its shelf away at once.
type shelves struct {
	mu sync.Mutex
	at map[string]*shelf
}

type shelf struct {
	mu     sync.Mutex
	at     time.Time
	grants *grants
}

const shelfLife = 5 * time.Minute

func (x *shelves) get(id string) *shelf {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.at == nil {
		x.at = map[string]*shelf{}
	}
	if x.at[id] == nil {
		x.at[id] = &shelf{}
	}
	return x.at[id]
}

// drop throws away one shelf, or all when id is empty.
func (x *shelves) drop(id string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if delete(x.at, id); id == "" {
		x.at = nil
	}
}

// grants is who was invited to one item.
type grants struct {
	list []one
	odd  bool // an entry could not be understood
}

type one struct {
	who  string
	ends time.Time // when the invitation ends by itself, or zero
}

type collaboration struct {
	Role, Status string
	Expires      *time.Time `json:"expires_at"`
	For          *struct {
		Type, ID string
		Active   *bool `json:"is_active"`
	} `json:"accessible_by"`
}

// invited reads who was invited to an item itself, not to the folders above.
// https://developer.box.com/reference/get-folders-id-collaborations
func (s *source) invited(ctx context.Context, user, kind, id string) (*grants, error) {
	out := &grants{}
	for mark := ""; ; {
		var page struct {
			Entries []collaboration
			Next    string `json:"next_marker"`
		}
		q := url.Values{"limit": {"1000"}}
		if mark != "" {
			q.Set("marker", mark)
		}
		if err := s.get(ctx, user, "/"+kind+"s/"+url.PathEscape(id)+"/collaborations?"+q.Encode(), &page); err != nil {
			return nil, err
		}
		for _, c := range page.Entries {
			s.grant(out, c)
		}
		if mark = page.Next; mark == "" {
			return out, nil
		}
	}
}

// grant adds an entry. A pending invitation gives nothing yet. An uploader sees names only, and a
// previewer sees the content on the screen of Box but may not take it out.
// https://support.box.com/hc/en-us/articles/360044196413
func (s *source) grant(out *grants, c collaboration) {
	switch {
	case c.Status == "pending" || c.Status == "rejected":
		return
	case c.Role == "uploader" || !s.previewers && (c.Role == "previewer" || c.Role == "previewer uploader"):
		return
	}
	switch c.Role {
	case "editor", "viewer", "viewer uploader", "co-owner", "owner", "previewer", "previewer uploader":
	default:
		out.odd = true
		return
	}
	to := one{}
	switch {
	case c.Status != "accepted" || c.For == nil || c.For.ID == "":
		out.odd = true
		return
	case c.For.Type == "user":
		if c.For.Active != nil && !*c.For.Active {
			return
		}
		to.who = userID(c.For.ID)
	case c.For.Type == "group":
		to.who = groupID(c.For.ID)
	default:
		out.odd = true
		return
	}
	if c.Expires != nil {
		to.ends = *c.Expires
	}
	out.list = append(out.list, to)
}

// folder returns who was invited to a folder. With fresh it asks Box in any case; none says that
// Box already told us that nobody was.
func (s *source) folder(ctx context.Context, user, id string, fresh, none bool) (*grants, error) {
	at := s.folders.get(id)
	at.mu.Lock()
	defer at.mu.Unlock()
	if !fresh && at.grants != nil && time.Since(at.at) < shelfLife {
		return at.grants, nil
	}
	at.grants = nil // when this fails, nothing old may be used
	began, got := time.Now(), &grants{}
	if !none {
		var err error
		if got, err = s.invited(ctx, user, "folder", id); err != nil {
			return nil, err
		}
	}
	at.at, at.grants = began, got
	return got, nil
}

// Rights are those of the owner and of everybody who was invited to the item or to a folder above
// it: access goes down the folders and cannot be taken away below.
// https://developer.box.com/guides/collaborations
func (s *source) Rights(ctx context.Context, it docstore.Item) (appkit.Access, error) {
	e, _ := it.Extra.(entry)
	user := ownerOf(it.Drive)
	if len(e.Path.Entries) == 0 || e.Owner.ID != user {
		return appkit.Hidden("Box did not say in which folders this item is"), nil
	}
	out := appkit.Access{State: appkit.Known, Readers: []string{userID(user)}}
	add := func(g *grants, err error) error {
		if err != nil {
			if appkit.Status(err) == http.StatusUnauthorized { // of this person, not of the app
				if _, bad := s.refused(ctx, user, err); bad != nil {
					return bad
				}
				return &appkit.StatusError{System: "Box", Method: http.MethodGet, Path: "/collaborations", Status: http.StatusForbidden}
			}
			return err
		}
		for _, to := range g.list {
			if !to.ends.IsZero() {
				if !to.ends.After(time.Now()) {
					continue
				}
				out.Ends(to.ends)
			}
			out.Readers = append(out.Readers, to.who)
		}
		if g.odd {
			out.State, out.Note = appkit.Partly, "one entry could not be read and was left out"
		}
		return nil
	}
	none := e.Shared != nil && !*e.Shared
	if it.Folder {
		if err := add(s.folder(ctx, user, e.ID, true, none)); err != nil {
			return appkit.Access{}, err
		}
	} else if !none {
		if err := add(s.invited(ctx, user, "file", e.ID)); err != nil {
			return appkit.Access{}, err
		}
	}
	for _, up := range e.Path.Entries {
		if up.ID == "0" { // the top of the owner cannot be shared
			continue
		}
		if err := add(s.folder(ctx, user, up.ID, false, false)); err != nil {
			return appkit.Access{}, err
		}
	}
	if it.Folder {
		if e.stamp != "" {
			// The rights of folders go nowhere, they only decide whether the items below are read
			// again. A comparison may have seen the new rights before the event came, so an event
			// must always look like a change.
			out.Readers = append(out.Readers, "box/event/"+e.stamp)
		}
		return out, nil
	}
	// Links are for whoever has them. A link for collaborators gives nothing new.
	if l := e.Link; l != nil && l.Permission != "no_access" {
		level := l.Effective
		if level == "" {
			level = l.Access
		}
		switch level {
		case "open":
			out.Readers = append(out.Readers, appkit.LinkOnly)
		case "company":
			out.Readers = append(out.Readers, "box/enterprise-link/"+s.enterprise)
		}
	}
	return out, nil
}

type group struct{ ID, Name string }

// crew keeps people and groups between two readings. The events say what has to be read again, so
// asking every minute costs few calls, and what was kept is as good as what was read just now.
type crew struct {
	busy    sync.Mutex // one reading at a time
	users   []account
	groups  []group
	members map[string][]string // by group
	unknown map[string]bool
	read    time.Time // everything

	mu   sync.Mutex
	news staff
}

type staff struct {
	people, all bool
	groups      map[string]bool
}

const everything = 6 * time.Hour // all people and groups, in case an event was lost

func (c *crew) hear(e *event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case slices.Contains(aboutPeople, e.Type):
		c.news.people = true
	case !slices.Contains(aboutGroups, e.Type):
	case e.about.GroupID == "": // it does not say which group
		c.news.all = true
	default:
		if c.news.groups == nil {
			c.news.groups = map[string]bool{}
		}
		c.news.groups[string(e.about.GroupID)] = true
	}
}

// People lists the people of the enterprise and its groups. People from outside are left out:
// whether they may open an item also depends on policies that Box does not tell.
func (s *source) People(ctx context.Context) ([]appkit.Principal, error) {
	c := &s.crew
	c.busy.Lock()
	defer c.busy.Unlock()
	if err := s.advance(ctx); err != nil { // before reading, so that nothing falls between
		return nil, err
	}
	c.mu.Lock()
	news := c.news
	c.news = staff{}
	c.mu.Unlock()
	began := time.Now()
	last := c.read
	all := news.all || began.Sub(last) > everything
	c.read = time.Time{} // when something fails below, the next time reads everything
	if all || news.people {
		users, err := s.accounts(ctx)
		if err != nil {
			return nil, err
		}
		c.users = users
	}
	if all || len(news.groups) > 0 {
		if err := s.teams(ctx, all, news.groups); err != nil {
			return nil, err
		}
	}
	if c.read = last; all {
		c.read = began
	}
	return s.principals(), nil
}

// teams reads the groups, and the members of those that changed.
// https://developer.box.com/reference/get-groups-id-memberships
func (s *source) teams(ctx context.Context, all bool, changed map[string]bool) error {
	c := &s.crew
	list, err := listed[group](ctx, s, "/groups?fields=name")
	if err != nil {
		return err
	}
	members, state := make([][]string, len(list)), make([]bool, len(list))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(6)
	for i, one := range list {
		if old, ok := c.members[one.ID]; ok && !all && !changed[one.ID] {
			members[i], state[i] = old, c.unknown[one.ID]
			continue
		}
		g.Go(appkit.Calm(func() error {
			found, err := listed[struct{ User struct{ ID string } }](gctx, s, "/groups/"+url.PathEscape(one.ID)+"/memberships?")
			if appkit.Lasting(err) && appkit.Status(err) != http.StatusUnauthorized && appkit.Code(err) != "insufficient_scope" {
				state[i] = true
				return nil
			}
			for _, m := range found {
				members[i] = append(members[i], m.User.ID)
			}
			return err
		}))
	}
	if err := g.Wait(); err != nil {
		return err
	}
	c.groups, c.members, c.unknown = list, map[string][]string{}, map[string]bool{}
	for i, one := range list {
		c.members[one.ID], c.unknown[one.ID] = members[i], state[i]
	}
	return nil
}

// listed reads a list that Box gives by offset. It refuses offsets above 10,000 with an error, so
// a longer list never looks complete.
func listed[T any](ctx context.Context, s *source, path string) ([]T, error) {
	var out []T
	for {
		var page struct {
			Total   int `json:"total_count"`
			Entries []T
		}
		if err := s.get(ctx, "", path+"&limit=1000&offset="+strconv.Itoa(len(out)), &page); err != nil {
			return nil, err
		}
		if out = append(out, page.Entries...); len(page.Entries) == 0 || len(out) >= page.Total {
			return out, nil
		}
	}
}

func (s *source) principals() []appkit.Principal {
	c := &s.crew
	in := map[string][]string{}
	var out []appkit.Principal
	for _, g := range c.groups {
		p := appkit.Principal{ID: groupID(g.ID), Kind: "group", Name: g.Name}
		if c.unknown[g.ID] {
			p.State, p.Note = appkit.Unknown, "its members could not be read, so nobody sees anything through it"
		}
		for _, m := range c.members[g.ID] {
			in[m] = append(in[m], groupID(g.ID))
		}
		out = append(out, p)
	}
	for _, u := range c.users {
		if u.active() {
			out = append(out, appkit.Principal{ID: userID(u.ID), Kind: "person", Name: u.Name, Email: strings.ToLower(u.Login), Matches: append(in[u.ID], userID(u.ID))})
		}
	}
	return out
}
