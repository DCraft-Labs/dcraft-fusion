package sharepoint

import (
	"context"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/docstore"
)

type identity struct{ ID, Email, LoginName, PrincipalID string }

// identities is a sharePointIdentitySet.
type identities struct {
	User, Group, SiteUser, SiteGroup, SharePointGroup *identity
}

type permission struct {
	Roles              []string
	Link               *struct{ Scope string }
	GrantedToV2        *identities
	GrantedToList      []identities `json:"grantedToIdentitiesV2"`
	ExpirationDateTime *time.Time
}

const (
	everyone  = "entra/everyone"  // signed in, guests included
	employees = "entra/employees" // everyone except guests
	ownersOf  = "entra/group-owners/"
)

func userID(id string) string  { return "entra/user/" + strings.ToLower(id) }
func mailID(m string) string   { return "entra/mail/" + strings.ToLower(m) }
func nameID(n string) string   { return "entra/login/" + strings.ToLower(n) } // the name for signing in, not an address
func groupID(id string) string { return "entra/group/" + strings.ToLower(id) }

func siteGroup(site, id string) string { return "sharepoint/" + strings.ToLower(site) + "/group/" + id }

// Rights reads who may see a file, inherited rights included.
func (g *source) Rights(ctx context.Context, it docstore.Item) (appkit.Access, error) {
	var all []permission
	err := list(ctx, g, g.at(it)+"/permissions", func(page []permission) error { all = append(all, page...); return nil })
	if err != nil {
		return appkit.Access{}, err
	}
	g.mu.Lock()
	at := g.sites[it.Drive]
	g.mu.Unlock()
	return access(all, at.ID, g.login.Tenant, g.login.Key != nil, time.Now()), nil
}

// access translates permissions. resolves says whether members of SharePoint groups can be read.
func access(all []permission, site, tenant string, resolves bool, now time.Time) appkit.Access {
	out := appkit.Access{State: appkit.Known}
	unclear := func(why string) { out.State, out.Note = appkit.Partly, why }
	for _, p := range all {
		if e := p.ExpirationDateTime; e != nil && e.Year() > 1 {
			if !e.After(now) {
				continue
			}
			out.Ends(*e)
		}
		if !slices.ContainsFunc(p.Roles, func(r string) bool { return r == "read" || r == "write" || r == "owner" }) {
			if len(p.Roles) > 0 {
				unclear("a permission with an unknown role was left out")
			}
			continue
		}
		given := p.GrantedToList
		if p.Link != nil {
			switch p.Link.Scope {
			case "anonymous":
				out.Readers = append(out.Readers, appkit.LinkOnly)
				continue
			case "organization": // whoever has the link and is in the organisation
				out.Readers = append(out.Readers, "entra/tenant-link/"+tenant)
				continue
			case "existingAccess": // gives nothing new
				continue
			case "users":
			default:
				unclear("a link of an unknown kind was left out")
				continue
			}
		}
		if p.GrantedToV2 != nil {
			given = append(given, *p.GrantedToV2)
		}
		for _, one := range given {
			who, group := one.principal(site)
			switch {
			case who == "":
				unclear("one entry could not be read and was left out")
			case group && !resolves:
				out.Readers = append(out.Readers, who)
				unclear("members of SharePoint groups cannot be read without a certificate, so nobody sees the file through them")
			default:
				out.Readers = append(out.Readers, who)
			}
		}
	}
	return out
}

func (i identities) principal(site string) (who string, group bool) {
	var named string
	if i.SiteUser != nil {
		named = claim(i.SiteUser.LoginName)
	}
	switch {
	case strings.HasPrefix(named, ownersOf): // comes together with the group, but means only its owners
		return named, false
	case i.SharePointGroup != nil && i.SharePointGroup.PrincipalID != "":
		return siteGroup(site, i.SharePointGroup.PrincipalID), true
	case i.SiteGroup != nil && i.SiteGroup.ID != "":
		return siteGroup(site, i.SiteGroup.ID), true
	case i.Group != nil && i.Group.ID != "":
		return groupID(i.Group.ID), false
	case i.User != nil && i.User.ID != "":
		return userID(i.User.ID), false
	case named != "":
		return named, false
	case i.User != nil && i.User.Email != "":
		return mailID(i.User.Email), false
	}
	return "", false
}

// claim translates a SharePoint login name. An unknown form gives "".
func claim(login string) string {
	login = strings.ToLower(login)
	if login == "c:0(.s|true" {
		return everyone
	}
	form := strings.Split(login, "|")
	if len(form) != 3 || form[2] == "" {
		return ""
	}
	switch form[0] + "|" + form[1] {
	case "i:0#.f|membership":
		return nameID(form[2])
	case "c:0t.c|tenant":
		return groupID(form[2])
	case "c:0o.c|federateddirectoryclaimprovider":
		if strings.HasSuffix(form[2], "_o") { // only the owners of the group
			return ownersOf + strings.TrimSuffix(form[2], "_o")
		}
		return groupID(form[2])
	case "c:0-.f|rolemanager":
		if strings.HasPrefix(form[2], "spo-grid-all-users/") {
			return employees
		}
	}
	return ""
}
