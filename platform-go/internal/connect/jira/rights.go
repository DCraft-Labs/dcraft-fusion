package jira

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect/appkit"
)

type holder struct {
	Type, Parameter, Value string
	User                   struct{ AccountID string } // members of security levels have this instead of a value
}

// Holders whose people depend on the issue. The issue names its own people "as" such a holder of
// a scheme, and principals says whether the scheme has the holder. So taking "reporter" out of a
// scheme acts at once, for all its issues. See rules.plain for the exception.
var perIssue = map[string]bool{"reporter": true, "assignee": true, "userCustomField": true, "groupCustomField": true}

// Holders that stand for the same people everywhere.
var fixed = map[string]bool{"anyone": true, "applicationRole": true, "group": true, "projectLead": true, "projectRole": true, "user": true}

// rules are the rights of one project.
type rules struct {
	scheme string // the permission scheme, which projects can share
	// plain: issues name people without the scheme, and need new rows when such a holder is taken
	// out. Everybody would otherwise get an entry for each scheme, which is too much with many of
	// them. A project that its team manages has a scheme of its own.
	plain  bool
	why    string              // not empty: they could not be read, so nobody sees the issues
	browse []holder            // who may browse the project
	levels map[string][]holder // who belongs to a security level. nil: could not be read
	roles  map[string]string   // role name to its ID
	actors map[string]actors   // role ID to who has it here
}

type actors struct{ users, groups []string }

// mark changes when the issues need new rows in access. Who is in a group, role or level, and
// which fixed holders a scheme has, is told by principals and does not count.
func (r rules) mark() string {
	h := fnv.New64a()
	moving := func(list []holder) []string { // reporter and assignee are in the rows in any case
		var out []string
		for _, one := range list {
			always := !r.plain && (one.Type == "reporter" || one.Type == "assignee")
			if !fixed[one.Type] && !always && one.Type != portalOnly {
				out = append(out, one.Type+" "+one.Value)
			}
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	fmt.Fprintln(h, "2", r.scheme, r.plain, r.why, moving(r.browse), r.levels == nil)
	for _, id := range slices.Sorted(maps.Keys(r.levels)) {
		fmt.Fprintln(h, id, moving(r.levels[id]))
	}
	for _, name := range slices.Sorted(maps.Keys(r.roles)) {
		fmt.Fprintln(h, name+"\x00"+r.roles[name])
	}
	return fmt.Sprintf("%x", h.Sum64())
}

const portalOnly = "sd.customer.portal.only" // customers see requests in the portal, not issues

// fields lists the fields of an issue that its rights depend on.
func (r rules) fields() []string {
	out := []string{"project", "security", "reporter", "assignee", "issuerestriction", "comment"}
	add := func(list []holder) {
		for _, h := range list {
			if h.Type == "userCustomField" || h.Type == "groupCustomField" {
				out = append(out, h.Value)
			}
		}
	}
	add(r.browse)
	for _, l := range r.levels {
		add(l)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (g *source) name(kind, id string) string { return "jira/" + g.site + "/" + kind + "/" + id }

func (g *source) schemeOf(p *project) string { return "scheme/" + p.scheme }

func levelPlace(level string) string { return "level/" + level }

// as names somebody as the holder of a kind in one scheme or security level.
func (g *source) as(h holder, place, kind, id string) string {
	what := h.Type
	if h.Type == "userCustomField" || h.Type == "groupCustomField" {
		what = h.Value
	}
	return g.name(kind, id+"/as/"+what+"@"+place)
}

// licensed names people only if they may use a product at all. Without one nobody gets in.
func (g *source) licensed(kind, id string) string { return g.name(kind, id+"/licensed") }

// readProjects reads all projects and their rules.
func (g *source) readProjects(ctx context.Context) (map[string]*project, error) {
	projects, err := g.projects(ctx)
	if err != nil {
		return nil, err
	}
	var eg errgroup.Group
	eg.SetLimit(12)
	schemes := &schemes{found: map[string]*shared{}}
	for _, p := range projects {
		eg.Go(appkit.Calm(func() error {
			if err := g.readRules(ctx, p, schemes); err != nil {
				return fmt.Errorf("the rights of project %s: %w", p.Key, err)
			}
			return nil
		}))
	}
	return projects, eg.Wait()
}

// schemes holds what projects share, so that it is asked for once in a round.
type schemes struct {
	sync.Mutex
	found map[string]*shared
}

type shared struct {
	once   sync.Once
	lists  map[string][]holder
	failed error
}

func (s *schemes) get(key string, read func() (map[string][]holder, error)) (map[string][]holder, error) {
	s.Lock()
	one := s.found[key]
	if one == nil {
		one = &shared{failed: errors.New("the answer about a scheme was lost")}
		s.found[key] = one
	}
	s.Unlock()
	one.once.Do(func() { one.lists, one.failed = read() })
	return one.lists, one.failed
}

type scheme struct {
	ID          json.Number
	Permissions []struct {
		Holder     holder
		Permission string
	}
}

// browsers reads who has the permission to browse. Schemes come without their permissions unless
// something is expanded.
// https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-project-permission-schemes/
func (g *source) browsers(ctx context.Context, path string) (id string, out []holder, err error) {
	var s scheme
	if err := g.get(ctx, path+"?expand=all", &s); err != nil {
		return "", nil, err
	}
	cost(ctx, 2*len(s.Permissions))
	for _, one := range s.Permissions {
		if one.Permission == "BROWSE_PROJECTS" {
			out = append(out, one.Holder)
		}
	}
	return s.ID.String(), out, nil
}

// readRules asks for the rights of a project. What is refused leaves nobody with rights.
func (g *source) readRules(ctx context.Context, p *project, all *schemes) error {
	p.rules = rules{roles: map[string]string{}, actors: map[string]actors{}, levels: map[string][]holder{}}
	at := "project/" + url.PathEscape(p.ID) + "/"
	hide := func(why string, err error) error {
		if !refused(err) {
			return err
		}
		p.rules = rules{why: why}
		return nil
	}
	const noScheme = "who may browse this project could not be read"
	if p.managed() {
		id, browse, err := g.browsers(ctx, at+"permissionscheme")
		if err != nil {
			return hide(noScheme, err)
		}
		p.scheme, p.browse = id, browse
	} else { // many projects have the same scheme
		var s scheme
		if err := g.get(ctx, at+"permissionscheme", &s); err != nil {
			return hide(noScheme, err)
		}
		if p.scheme = s.ID.String(); p.scheme == "" {
			return errors.New("Jira did not say which permission scheme it has")
		}
		lists, err := all.get("permissions/"+p.scheme, func() (map[string][]holder, error) {
			_, browse, err := g.browsers(ctx, "permissionscheme/"+url.PathEscape(p.scheme))
			return map[string][]holder{"": browse}, err
		})
		if err != nil {
			return hide(noScheme, err)
		}
		p.browse = lists[""]
	}
	const noRoles = "the roles of this project could not be read"
	var roles map[string]string // name to address
	if err := g.get(ctx, at+"role", &roles); err != nil {
		return hide(noRoles, err)
	}
	for name, address := range roles {
		id := address[strings.LastIndexByte(address, '/')+1:]
		var role struct {
			Actors []struct {
				ActorUser  *struct{ AccountID string }
				ActorGroup *struct{ GroupID string }
			}
		}
		if err := g.get(ctx, at+"role/"+url.PathEscape(id), &role); err != nil {
			return hide(noRoles, err)
		}
		cost(ctx, 2*len(role.Actors))
		var who actors
		for _, a := range role.Actors {
			if a.ActorUser != nil {
				who.users = append(who.users, a.ActorUser.AccountID)
			}
			if a.ActorGroup != nil {
				who.groups = append(who.groups, a.ActorGroup.GroupID)
			}
		}
		p.roles[name], p.actors[id] = id, who
	}
	var security struct{ ID json.Number }
	err := g.get(ctx, at+"issuesecuritylevelscheme", &security)
	if err != nil && !refused(err) {
		return err
	}
	if id := security.ID.String(); err == nil && id != "" {
		if p.levels, err = all.get("levels/"+id, func() (map[string][]holder, error) { return g.levels(ctx, id) }); err != nil {
			return err
		}
	} else if err != nil && appkit.Status(err) != http.StatusNotFound {
		p.levels = nil
	}
	return nil
}

// https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-issue-security-schemes/
func (g *source) levels(ctx context.Context, scheme string) (map[string][]holder, error) {
	out := map[string][]holder{}
	err := pages(ctx, g, "issuesecurityschemes/"+url.PathEscape(scheme)+"/members?expand=all&maxResults=50", func(page []struct {
		Holder               holder
		IssueSecurityLevelID json.Number
	}) error {
		for _, m := range page {
			out[m.IssueSecurityLevelID.String()] = append(out[m.IssueSecurityLevelID.String()], m.Holder)
		}
		return nil
	})
	if refused(err) {
		return nil, nil
	}
	return out, err
}

// persons names the people and groups of one issue as the holders of a scheme or level.
func (g *source) persons(holders []holder, place string, plain bool, i issue) (out []string, known bool) {
	name := func(h holder, kind, id string) {
		if plain {
			out = append(out, g.licensed(kind, id))
		} else {
			out = append(out, g.as(h, place, kind, id))
		}
	}
	either := func(h holder) {
		if id := into[user](i, h.Type).AccountID; id != "" {
			name(h, "user", id)
		}
	}
	if known = true; !plain {
		either(holder{Type: "reporter"})
		either(holder{Type: "assignee"})
	}
	for _, h := range holders {
		switch h.Type {
		case "userCustomField":
			all := into[[]user](i, h.Value)
			if all == nil {
				all = []user{into[user](i, h.Value)}
			}
			for _, u := range all {
				if u.AccountID != "" {
					name(h, "user", u.AccountID)
				}
			}
		case "groupCustomField":
			all := into[[]group](i, h.Value)
			if all == nil {
				all = []group{into[group](i, h.Value)}
			}
			for _, one := range all {
				if one.GroupID != "" {
					name(h, "group", one.GroupID)
				}
			}
		case "reporter", "assignee":
			if plain {
				either(h)
			}
		case portalOnly:
		default:
			known = known && fixed[h.Type]
		}
	}
	return out, known
}

// managed says whether the team runs the project itself. Its issues can be limited to roles.
func (p *project) managed() bool { return p.Style == "next-gen" }

func restriction(i issue) (map[string][]struct{ ID json.Number }, bool) {
	var limit struct {
		IssueRestrictions map[string][]struct{ ID json.Number }
	}
	err := json.Unmarshal(i.Fields["issuerestriction"], &limit)
	return limit.IssueRestrictions, err == nil && limit.IssueRestrictions != nil
}

// limitOf is the restriction of an issue as a short text, to compare.
func limitOf(i issue) string {
	limit, ok := restriction(i)
	if !ok {
		return "?"
	}
	var out []string
	for kind, list := range limit {
		out = append(out, kind)
		for _, one := range list {
			out = append(out, kind+" "+one.ID.String())
		}
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

// access is the row for an issue.
func (g *source) access(p *project, i issue) appkit.Access {
	if p.why != "" {
		return appkit.Hidden(p.why)
	}
	a := appkit.Access{State: appkit.Known, Readers: []string{g.name("browse", p.ID)}}
	unclear := func() { a.State, a.Note = appkit.Partly, "a holder of an unknown kind was left out" }
	who, known := g.persons(p.browse, g.schemeOf(p), p.plain, i)
	if a.Readers = append(a.Readers, who...); !known {
		unclear()
	}
	level := into[named](i, "security").ID
	if raw := string(i.Fields["security"]); level == "" && raw != "" && raw != "null" {
		return appkit.Hidden("the security level of this issue could not be read")
	}
	if p.managed() { // projects that their team manages limit issues to roles
		limit, ok := restriction(i)
		if !ok {
			return appkit.Hidden("Jira does not tell whether this issue is limited to some roles")
		}
		for kind, list := range limit {
			if kind != "projectrole" {
				return appkit.Hidden("this issue is limited in a way that is not known")
			}
			for _, role := range list {
				a.LimitedTo = append(a.LimitedTo, g.role(p, role.ID.String()))
			}
		}
		if len(limit) > 0 && len(a.LimitedTo) == 0 || level != "" {
			return appkit.Hidden("this issue is limited in a way that is not known")
		}
		return a
	}
	if level == "" {
		return a
	}
	members, ok := p.levels[level]
	if !ok {
		return appkit.Hidden("who belongs to the security level of this issue could not be read")
	}
	who, known = g.persons(members, levelPlace(level), p.plain, i)
	if a.LimitedTo = append([]string{g.level(p, level)}, who...); !known {
		unclear()
	}
	return a
}

func (g *source) role(p *project, id string) string  { return g.name("role", p.ID+"/"+id) }
func (g *source) level(p *project, id string) string { return g.name("security", id+"@"+p.ID) }

// commentAccess narrows the rights of the issue.
func (g *source) commentAccess(p *project, of appkit.Access, c comment) appkit.Access {
	if c.Visibility == nil || of.State == appkit.Unknown {
		return of
	}
	if len(of.LimitedTo) > 0 {
		return appkit.Hidden("both the issue and the comment are limited, which one row cannot say")
	}
	switch v := c.Visibility; v.Type {
	case "group":
		if v.Identifier != "" {
			of.LimitedTo = []string{g.name("group", v.Identifier)}
			return of
		}
	case "role":
		if id := p.roles[v.Value]; id != "" {
			of.LimitedTo = []string{g.role(p, id)}
			return of
		}
	}
	return appkit.Hidden("the comment is limited to a group or role that is not known")
}
