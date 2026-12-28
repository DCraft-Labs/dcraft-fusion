package sharepoint

import (
	"context"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/entra"
)

type restGroup struct {
	ID    int `json:"Id"`
	Title string
	Users []struct{ LoginName string }
}

// locals are the groups that exist only inside a site. Reading them takes one question per site,
// so with many sites it runs beside the changes of people and groups, which need only a few.
type locals struct {
	list []siteMembers
	from time.Time
	busy bool
	err  error
}

// People reads people, groups with their members through nested groups, and the groups that
// exist only inside a site.
func (g *source) People(ctx context.Context) ([]appkit.Principal, error) {
	if err := g.tracker.Update(ctx); err != nil {
		return nil, err
	}
	if g.login.Key == nil {
		return principals(&g.tracker, nil), nil
	}
	g.mu.Lock()
	first := g.local.from.IsZero()
	begin := !first && !g.local.busy
	g.local.busy = g.local.busy || begin
	g.mu.Unlock()
	if first {
		g.readLocals(ctx)
	} else if begin {
		go g.readLocals(ctx)
	}
	g.mu.Lock()
	list, err := g.local.list, g.local.err
	g.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return principals(&g.tracker, list), nil
}

func (g *source) readLocals(ctx context.Context) {
	var list []siteMembers
	from := time.Now()
	err := appkit.Calm(func() (err error) { list, err = g.siteGroups(ctx); return err })()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.local.busy, g.local.err = false, err; err == nil {
		g.local.list, g.local.from = list, from
	}
}

// PeopleSince is when the oldest part of the last answer of People was read.
func (g *source) PeopleSince() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.login.Key == nil {
		return time.Now()
	}
	return g.local.from
}

type siteMembers struct {
	site   site
	groups []restGroup
}

func principals(t *entra.Tracker, local []siteMembers) []appkit.Principal {
	var in appkit.Groups // names are what readers hold
	var out []appkit.Principal
	for _, one := range t.Groups {
		p := appkit.Principal{ID: groupID(one.ID), Kind: "group", Name: one.DisplayName}
		for m := range one.Members {
			if t.Groups[m] != nil {
				in.Nested(groupID(m), groupID(one.ID))
			} else {
				in.Person(m, groupID(one.ID))
			}
		}
		for m := range one.Owners {
			in.Person(m, ownersOf+strings.ToLower(one.ID))
		}
		if one.Hidden() {
			p.State, p.Note = appkit.Unknown, "its members could not be read, so nobody sees anything through it"
		}
		out = append(out, p)
	}
	for _, s := range local {
		for _, one := range s.groups {
			id := siteGroup(s.site.ID, strconv.Itoa(one.ID))
			p := appkit.Principal{ID: id, Kind: "group", Name: s.site.DisplayName + " / " + one.Title}
			for _, u := range one.Users {
				if who := claim(u.LoginName); who != "" {
					in.Nested(who, id)
				} else {
					p.State, p.Note = appkit.Partly, "some members have a form that is not known and were left out"
				}
			}
			out = append(out, p)
		}
	}
	for _, u := range t.Users {
		if !u.Enabled() {
			continue // cannot sign in, so sees nothing
		}
		mine := append(in.Of(u.ID), userID(u.ID), everyone)
		if u.Mail != "" {
			mine = append(mine, mailID(u.Mail))
		}
		if u.UserPrincipalName != "" {
			mine = append(mine, nameID(u.UserPrincipalName))
		}
		if u.UserType == "Member" {
			mine = append(mine, employees)
		}
		var all []string
		for _, name := range mine {
			all = append(all, in.Around(name)...)
		}
		mail := u.Mail
		if mail == "" {
			mail = u.UserPrincipalName
		}
		out = append(out, appkit.Principal{ID: userID(u.ID), Kind: "person", Name: u.DisplayName, Email: strings.ToLower(mail), Matches: all})
	}
	return out
}

// siteGroups asks SharePoint itself: Graph does not tell who is in the groups of a site.
// SharePoint accepts applications only when they sign in with a certificate.
func (g *source) siteGroups(ctx context.Context) ([]siteMembers, error) {
	g.mu.Lock()
	sites := map[string]site{}
	for _, s := range g.sites {
		sites[s.ID] = s
	}
	g.mu.Unlock()
	all := make([]site, 0, len(sites))
	for _, s := range sites {
		all = append(all, s)
	}
	out := make([]siteMembers, len(all))
	eg, ectx := errgroup.WithContext(ctx)
	eg.SetLimit(4)
	for i, s := range all {
		eg.Go(appkit.Calm(func() (err error) { out[i], err = g.groupsOf(ectx, s); return err }))
	}
	return out, eg.Wait()
}

func (g *source) groupsOf(ctx context.Context, s site) (siteMembers, error) {
	one := siteMembers{site: s}
	u, err := appkit.CheckURL(s.WebURL)
	if err != nil {
		return one, err
	}
	g.mu.Lock()
	c := g.rest[u.Host]
	if c == nil {
		// Slower than Graph: SharePoint counts all applications of a tenant together.
		c = g.login.Connect("SharePoint", "https://"+u.Host+"/.default", 8)
		g.rest[u.Host] = c
	}
	g.mu.Unlock()
	base := strings.TrimRight(s.WebURL, "/") + "/_api/"
	for at := base + "web/sitegroups?$select=Id,Title,Users/LoginName&$expand=Users"; at != ""; {
		var page struct {
			Value []restGroup `json:"value"`
			Next  string      `json:"odata.nextLink"`
		}
		if err := c.Get(ctx, at, &page); err != nil {
			return one, err
		}
		one.groups = append(one.groups, page.Value...)
		if at = page.Next; at != "" && !strings.HasPrefix(at, "https://"+u.Host+"/") {
			at = base + strings.TrimPrefix(at, "/") // SharePoint may give it without the host
		}
	}
	return one, nil
}
