package salesforce

import (
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/connect/appkit"
)

// people is what was read about users, roles, groups and permissions.
type people struct {
	users, groups, members, assigned, object, sets []record

	roles  map[string]string // user to role, users who left included
	parent map[string]string // role to the role above it
}

func (w *people) index(roles []record) {
	w.roles, w.parent = map[string]string{}, map[string]string{}
	for _, u := range w.users {
		if u["UserRoleId"] != "" {
			w.roles[u["Id"]] = u["UserRoleId"]
		}
	}
	for _, r := range roles {
		w.parent[r["Id"]] = r["ParentRoleId"]
	}
}

// chain lists what is above id, without id itself. Circles end.
func chain(parent map[string]string, id string) []string {
	var out []string
	for at := parent[id]; at != "" && at != id && !slices.Contains(out, at); at = parent[at] {
		out = append(out, at)
	}
	return out
}

func (g *source) principals(w *people, objects []*object, plans map[string]plan, now time.Time) []appkit.Principal {
	var in appkit.Groups // of groups
	users := map[string]record{}
	below := map[string][]string{} // role to it and all above it
	lower := map[string][]string{} // role to all below it
	bosses := map[string]string{}
	for _, u := range w.users {
		users[u["Id"]] = u
		bosses[u["Id"]] = u["ManagerId"]
	}
	for role := range w.parent {
		up := chain(w.parent, role)
		for _, above := range up {
			lower[above] = append(lower[above], role)
		}
		below[role] = append(up, role)
	}
	standard := func(id string) bool { return users[id]["UserType"] == "Standard" }

	raised := map[string]map[string]bool{} // role to groups: whoever is above the role sees what the group sees
	raise := func(role, group string) {
		if role == "" {
			return
		}
		if raised[role] == nil {
			raised[role] = map[string]bool{}
		}
		raised[role][group] = true
	}
	var out []appkit.Principal
	about := map[string][]string{}  // type and user or role to groups
	var everybody []string          // groups of all internal users
	direct := map[string][]string{} // group to users who are named in it
	for _, m := range w.members {
		if id := m["UserOrGroupId"]; strings.HasPrefix(id, "00G") {
			in.Nested(id, m["GroupId"])
		} else {
			in.Person(id, m["GroupId"])
			direct[m["GroupId"]] = append(direct[m["GroupId"]], id)
		}
	}
	for _, one := range w.groups {
		id, of := one["Id"], one["RelatedId"]
		name := one["Name"]
		if name == "" {
			name = one["DeveloperName"]
		}
		if name == "" {
			name = one["Type"]
		}
		p := appkit.Principal{ID: g.name("group", id), Kind: "group", Name: name}
		switch one["Type"] {
		case "Regular", "Queue":
			if one["DoesIncludeBosses"] == "true" {
				for _, u := range direct[id] {
					raise(w.roles[u], id)
				}
			}
		case "Role", "RoleAndSubordinates", "RoleAndSubordinatesInternal", "Manager", "ManagerAndSubordinatesInternal":
			about[one["Type"]+of] = append(about[one["Type"]+of], id)
			if strings.HasPrefix(one["Type"], "Role") {
				raise(of, id)
			}
		case "Organization":
			everybody = append(everybody, id)
		case "CollaborationGroup":
			continue // never holds shares
		default:
			p.State, p.Note = appkit.Unknown, "Salesforce does not tell who is in a group of this type, so nobody sees anything through it"
		}
		out = append(out, p)
	}

	for u := range users {
		join := func(kind, of string) {
			for _, group := range about[kind+of] {
				in.Person(u, group)
			}
		}
		role := w.roles[u]
		join("Role", role)
		for _, above := range below[role] {
			join("RoleAndSubordinates", above)
			if standard(u) {
				join("RoleAndSubordinatesInternal", above)
			}
		}
		if standard(u) {
			join("ManagerAndSubordinatesInternal", u)
			for _, group := range everybody {
				in.Person(u, group)
			}
		}
		for _, boss := range chain(bosses, u) {
			if standard(u) {
				join("ManagerAndSubordinatesInternal", boss)
			}
			for _, group := range about["Manager"+u] {
				in.Person(boss, group)
			}
		}
	}
	// A rule that hides all records of an object, and a sharing model that opens them, act here,
	// so that a change of them needs no new rows for the records.
	can := g.permissions(w, slices.DeleteFunc(slices.Clone(objects), func(o *object) bool { return plans[o.name].why != "" }), now)
	open := []string{g.internal()} // rows of earlier versions name it
	for _, o := range objects {
		if p := plans[o.name]; p.public && p.why == "" {
			open = append(open, g.name("object", o.name+"/public"))
		}
	}
	for id, u := range users {
		if u["IsActive"] != "true" {
			continue
		}
		mine := append([]string{g.name("user", id)}, can[id]...)
		if standard(id) {
			mine = append(mine, open...)
		}
		for _, group := range in.Of(id) {
			mine = append(mine, g.name("group", group))
		}
		if role := w.roles[id]; role != "" {
			for _, under := range lower[role] {
				mine = append(mine, g.name("above-role", under))
				for group := range raised[under] {
					mine = append(mine, g.name("group-above", group))
				}
			}
		}
		out = append(out, appkit.Principal{ID: g.name("user", id), Kind: "person", Name: u["Name"], Email: strings.ToLower(u["Email"]), Matches: mine})
	}
	return out
}

// permissions says for each user which objects may be read, and of which every record.
func (g *source) permissions(w *people, objects []*object, now time.Time) map[string][]string {
	known := map[string]bool{}
	for _, o := range objects {
		known[o.name] = true
	}
	gives, set := map[string][]string{}, map[string]string{} // set: a group of permission sets to the set with all its rights
	asks := map[string]bool{}
	for _, s := range w.sets {
		if s["PermissionSetGroupId"] != "" {
			set[s["PermissionSetGroupId"]] = s["Id"]
		}
		if asks[s["Id"]] = s["HasActivationRequired"] == "true"; s["PermissionsViewAllData"] == "true" {
			for _, o := range objects {
				gives[s["Id"]] = append(gives[s["Id"]], g.name("object", o.name+"/read"), g.name("object", o.name+"/all"))
			}
		}
	}
	for _, p := range w.object {
		if p["PermissionsRead"] != "true" || !known[p["SobjectType"]] {
			continue
		}
		gives[p["ParentId"]] = append(gives[p["ParentId"]], g.name("object", p["SobjectType"]+"/read"))
		if p["PermissionsViewAllRecords"] == "true" {
			gives[p["ParentId"]] = append(gives[p["ParentId"]], g.name("object", p["SobjectType"]+"/all"))
		}
	}
	out := map[string][]string{}
	for _, a := range w.assigned {
		if end, ok := stamp(a["ExpirationDate"]); ok && !end.After(now) {
			continue
		}
		id := a["PermissionSetId"]
		if group := a["PermissionSetGroupId"]; group != "" {
			id = set[group]
		}
		if !asks[id] { // a set for single sessions gives nothing by itself
			out[a["AssigneeId"]] = append(out[a["AssigneeId"]], gives[id]...)
		}
	}
	return out
}
