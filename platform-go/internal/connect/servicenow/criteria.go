package servicenow

import (
	"math/bits"
	"regexp"
	"slices"
	"strings"
)

// set holds places in the list of people, one bit each.
type set []uint64

func (p *picture) none() set { return make(set, (len(p.users)+63)/64) }

func (p *picture) everyone() set {
	s := p.none()
	for i := range p.users {
		s.add(i)
	}
	return s
}

func (s set) add(i int) { s[i/64] |= 1 << (i % 64) }

func (s set) or(other set) set {
	for i := range s {
		s[i] |= other[i]
	}
	return s
}

func (s set) and(other set) set {
	for i := range s {
		s[i] &= other[i]
	}
	return s
}

func (s set) without(other set) set {
	for i := range s {
		s[i] &^= other[i]
	}
	return s
}

func (s set) each(do func(int)) {
	for i, word := range s {
		for ; word != 0; word &= word - 1 {
			do(i*64 + bits.TrailingZeros64(word))
		}
	}
}

// verdict says whom a user criterion means. Who is let in is taken from sure, who is kept out
// from possible, so that every doubt shows an article to fewer people, never to more.
type verdict struct {
	sure, possible set
	doubt          bool
}

var idList = regexp.MustCompile(`^[0-9a-f]{32}(,[0-9a-f]{32})*$`)

var usualFields = []string{"user", "group", "role", "company", "department", "location"}

// judge works out a user criterion.
// https://servicenow.github.io/sdk/api/usercriteria-api
func (p *picture) judge(r record) verdict {
	var list []verdict
	for _, field := range usualFields {
		if ids := r.list(field); len(ids) > 0 {
			list = append(list, p.meant(field, ids))
		}
	}
	odd := r.get("advanced") != "false" // a script. Only ServiceNow can run it
	for name, value := range r {
		// Customers can add conditions, as columns that hold a list and are called like one of sys_user.
		// https://www.servicenow.com/docs/r/servicenow-platform/service-catalog/t_ExtendUserCriteria.html
		if v := strings.TrimSpace(value.Value); v != "" && !slices.Contains(usualFields, name) && !strings.HasPrefix(name, "sys_") &&
			(custom(name) || idList.MatchString(v)) {
			odd = true
		}
	}
	for _, name := range p.added {
		if _, ok := r[name]; !ok { // held back, so nobody knows what it says
			odd = true
		}
	}
	if kind := r.get("sys_class_name"); kind != "" && kind != criteria.table { // it can have more conditions elsewhere
		odd = true
	}
	if odd {
		list = append(list, verdict{sure: p.none(), possible: p.everyone(), doubt: true})
	}
	if len(list) == 0 { // what a criterion without any condition means is not documented
		return verdict{sure: p.none(), possible: p.everyone(), doubt: true}
	}
	out := verdict{sure: p.none(), possible: p.none(), doubt: odd}
	all, any := r.get("match_all") == "true", r.get("match_all") == "false" // when neither is said, the more careful way counts
	if !any {
		out.sure = p.everyone()
	}
	if all {
		out.possible = p.everyone()
	}
	for _, one := range list {
		if any {
			out.sure.or(one.sure)
		} else {
			out.sure.and(one.sure)
		}
		if all {
			out.possible.and(one.possible)
		} else {
			out.possible.or(one.possible)
		}
	}
	if r.get("active") != "true" { // switched off: it lets nobody in. That it still keeps people out is only caution
		out.sure = p.none()
	}
	return out
}

func (p *picture) meant(field string, ids []string) verdict {
	v := verdict{sure: p.none(), possible: p.none()}
	for _, id := range ids {
		switch field {
		case "user":
			if i, ok := p.at[id]; ok {
				v.sure.add(i)
				v.possible.add(i)
			}
		case "group":
			if p.groups[id].get("active") == "true" {
				for _, i := range p.members[id] {
					v.sure.add(i)
				}
			}
			// The documentation says that people of an inner group are not members of the outer one,
			// and customers report that criteria treat them as members. So they are kept out with it,
			// but not let in with it.
			// https://www.servicenow.com/docs/r/platform-administration/user-administration/t_CreateAGroup.html
			for _, inner := range p.inside(id) {
				for _, i := range p.members[inner] {
					v.possible.add(i)
				}
			}
		case "role":
			v.possible.or(p.holding(id, false))
			// "User criteria don't apply to roles with elevated privileges."
			if p.roles[id].get("elevated_privilege") == "false" {
				v.sure.or(p.holding(id, true))
			}
		default:
			for _, i := range p.with[field+"/"+id] {
				v.sure.add(i)
				v.possible.add(i)
			}
		}
	}
	return v
}

func (p *picture) holding(role string, active bool) set {
	s := p.none()
	for _, h := range p.held[role] {
		if !active || h.active {
			s.add(h.user)
		}
	}
	return s
}

// inside lists a group and every group below it. Circles are allowed.
func (p *picture) inside(group string) []string {
	out := []string{group}
	for i := 0; i < len(out); i++ {
		for _, c := range p.below[out[i]] {
			if !slices.Contains(out, c) {
				out = append(out, c)
			}
		}
	}
	return out
}

// union adds up criteria. One that is not in the list of criteria is hidden from this login or
// deleted: it lets nobody in and keeps everybody out.
func (p *picture) union(ids []string) verdict {
	out := verdict{sure: p.none(), possible: p.none()}
	for _, id := range ids {
		v, ok := p.verdicts[id]
		if !ok {
			v = verdict{sure: p.none(), possible: p.everyone(), doubt: true}
		}
		out.sure.or(v.sure)
		out.possible.or(v.possible)
		out.doubt = out.doubt || v.doubt
	}
	return out
}

// limit is a combination of conditions that single articles add to those of their knowledge base.
type limit struct {
	Can    []string `json:"can,omitempty"`
	Cannot []string `json:"cannot,omitempty"`
	Roles  []string `json:"roles,omitempty"` // names
}

// meets lists the people who meet a limit.
func (p *picture) meets(l limit) (set, bool) {
	who, doubt := p.open(), false
	if len(l.Can) > 0 {
		can := p.union(l.Can)
		who, doubt = can.sure, can.doubt
	}
	if len(l.Roles) > 0 { // "a user must meet both roles and user criteria conditions for read access"
		hold := p.none()
		for _, name := range l.Roles {
			hold.or(p.holding(p.byName[name], true))
		}
		who.and(hold)
	}
	cannot := p.union(l.Cannot)
	return who.without(cannot.possible), doubt || cannot.doubt
}

// open is for "all users". Outsiders of the "explicit roles" plugin are left out of it.
func (p *picture) open() set { return p.everyone().without(p.holding(p.byName["snc_external"], false)) }
