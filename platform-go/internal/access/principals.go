package access

import (
	"slices"
	"strings"

	"dcraft/platform/internal/policy"
)

// Anyone matches every known caller in a store that keeps who may read an item.
const Anyone = "anyone"

// Principals is what one caller may be compared with in such a store.
type Principals struct {
	Caller Caller
	// Email finds the person in the table "principals" of an app source; its column "matches" is
	// then used letter by letter. It comes only from the verified token: people can change the
	// address in their own profile here. Empty means that such rights cannot be looked up, so
	// nothing with them may be shown.
	Email string
	// Own are the entries for rights kept as "user:<name>", "group:<name>" or "domain:<name>",
	// in lower case.
	Own []string
}

// PrincipalsOf answers for the callers of a verified token, as Callers or Person returned them.
// A caller may see an item only when every one of the returned principals may. ok is false when
// one of them is unknown: then nothing may be shown.
//
// An agent that acts for a person is compared as that person: what the agent itself may do is
// decided by DecideAll. An agent on its own is only "agent:<subject>" and its groups, never its
// owner and never "anyone": a right for everybody means people.
func PrincipalsOf(s *policy.State, c Claims, callers []Caller) (out []Principals, ok bool) {
	if s == nil || len(callers) == 0 {
		return nil, false
	}
	seen := map[string]bool{}
	for _, caller := range callers {
		who := s.Resolve(caller.Who)
		if !who.Known {
			return nil, false
		}
		if caller.OnBehalfOf != "" {
			if who = s.Resolve(caller.OnBehalfOf); !who.Known {
				return nil, false
			}
		}
		if seen[who.Key] {
			continue // several agents for the same person
		}
		seen[who.Key] = true
		out = append(out, principalsOf(s, c, caller, who))
	}
	return out, true
}

// groupsOf returns the groups of a caller. A token keeps old groups until it expires, so a
// connected directory replaces them. It is asked only for the verified address of the token.
// Who is not in it, or has no such address, is in no group. An agent on its own is in no
// directory, so its token counts.
func groupsOf(s *policy.State, c Claims, who policy.Identity) []string {
	if s.Directory == nil || who.Agent {
		return c.Groups
	}
	address := strings.ToLower(strings.TrimSpace(c.Email))
	if !c.EmailVerified || address == "" {
		return nil
	}
	return s.Directory.People[address]
}

func principalsOf(s *policy.State, c Claims, caller Caller, who policy.Identity) Principals {
	p := Principals{Caller: caller}
	add := func(kind, name string) {
		if name = strings.ToLower(strings.TrimSpace(name)); name != "" {
			p.Own = append(p.Own, kind+name)
		}
	}
	for _, g := range groupsOf(s, c, who) {
		add("group:", g)
	}
	for _, r := range who.Roles { // our own roles are not the customer's groups of the same name
		add("role:", r)
	}
	if who.Agent {
		add("", who.Key)
	} else {
		p.Own = append(p.Own, Anyone)
		add("", who.Key)
		for _, u := range s.Users {
			if "user:"+u.ID == who.Key && !strings.Contains(u.Username, "@") {
				add("user:", u.Username) // a name that looks like an address proves nothing about it
			}
		}
		if _, domain, found := strings.Cut(c.Email, "@"); found && c.EmailVerified {
			p.Email = strings.ToLower(strings.TrimSpace(c.Email))
			add("user:", c.Email)
			add("domain:", domain)
		}
	}
	slices.Sort(p.Own)
	p.Own = slices.Compact(p.Own)
	return p
}
