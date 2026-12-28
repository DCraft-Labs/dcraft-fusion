// Package policy answers questions from the gateways using rules held in memory.
package policy

import (
	"strings"
	"time"

	"dcraft/platform/internal/contract"
)

// Identity is a caller matched against the users and agents we know.
type Identity struct {
	Known bool
	Key   string // user:<id> or agent:<subject>
	Agent bool
	Owner string // user id responsible for the agent
	Off   bool   // a registered agent that was disabled. It is not Known, and always refused
	Roles []string
}

// State is one bundle prepared for lookups. It never changes after it is built.
type State struct {
	contract.Bundle
	LoadedAt time.Time
	byName   map[string]Identity
}

// NewState decides who owns a name that several users and agents have. People can change the
// address in their own profile, so an address never takes a name away from anybody: our own ids
// count first, then user names, then agents, then addresses. When two of the same kind have one
// name, it stands for nobody.
func NewState(b contract.Bundle) *State {
	s := &State{Bundle: b, LoadedAt: time.Now(), byName: map[string]Identity{}}
	add := func(level map[string]Identity, name string, id Identity) {
		if name = strings.ToLower(name); name == "" {
			return
		}
		if have, taken := level[name]; taken && have.Key != id.Key {
			id = Identity{Key: "unknown:" + name} // stays unknown for a third one too
		}
		level[name] = id
	}
	ids, names, agents, addresses := map[string]Identity{}, map[string]Identity{}, map[string]Identity{}, map[string]Identity{}
	for _, u := range b.Users {
		id := Identity{Known: true, Key: "user:" + u.ID, Roles: u.Roles}
		add(ids, u.ID, id)
		add(ids, "user:"+u.ID, id)
		add(names, u.Username, id)
		add(addresses, u.Email, id)
	}
	for _, a := range b.Agents {
		id := Identity{Known: true, Key: "agent:" + a.Subject, Agent: true, Owner: a.Owner}
		add(ids, "agent:"+a.Subject, id)
		add(agents, a.Subject, id) // a bare name that belongs to a person stays that person
	}
	for _, subject := range b.DisabledAgents {
		id := Identity{Key: "agent:" + subject, Agent: true, Off: true}
		add(ids, "agent:"+subject, id)
		add(agents, subject, id)
	}
	for _, level := range []map[string]Identity{ids, names, agents, addresses} {
		for name, id := range level {
			if _, taken := s.byName[name]; !taken {
				s.byName[name] = id
			}
		}
	}
	return s
}

// Resolve finds the caller. Roles come from our own records, never from the question.
func (s *State) Resolve(who string) Identity {
	if id, ok := s.byName[strings.ToLower(who)]; ok {
		return id
	}
	return Identity{Key: "unknown:" + who}
}

// Tags returns a column's tags. checked is false when nobody has looked at the column.
func (s *State) Tags(table, column string) (tags []string, checked bool) {
	tags, checked = s.Tables[strings.ToLower(table)].Tags[strings.ToLower(column)]
	return tags, checked
}

// Match reports whether pattern covers value. A star stands for any text, wherever it is:
// "*", "schema.*", "*.people".
func Match(pattern, value string) bool {
	parts := strings.Split(strings.ToLower(pattern), "*")
	value = strings.ToLower(value)
	if len(parts) == 1 {
		return parts[0] == value
	}
	value, ok := strings.CutPrefix(value, parts[0])
	if !ok {
		return false
	}
	last := len(parts) - 1
	for _, p := range parts[1:last] {
		if _, value, ok = strings.Cut(value, p); !ok {
			return false
		}
	}
	return strings.HasSuffix(value, parts[last])
}

func matchAny(patterns []string, value string) bool {
	for _, p := range patterns {
		if Match(p, value) {
			return true
		}
	}
	return false
}

// CoversSubject reports whether a policy applies to this caller.
func CoversSubject(sc contract.Scope, id Identity) bool {
	if matchAny(sc.Subjects, id.Key) {
		return true
	}
	for _, r := range id.Roles {
		if matchAny(sc.Subjects, "role:"+r) {
			return true
		}
	}
	return false
}

// CoversTable and CoversTool report whether a policy applies to this table or tool.
func CoversTable(sc contract.Scope, ref string) bool { return matchAny(sc.Tables, ref) }
func CoversTool(sc contract.Scope, tool string) bool { return matchAny(sc.Tools, tool) }
