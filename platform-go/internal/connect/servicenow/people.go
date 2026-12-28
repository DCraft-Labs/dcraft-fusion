package servicenow

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"

	"dcraft/platform/internal/connect/appkit"
)

// The tables that say who somebody is and what a knowledge base allows. Every column is needed:
// one that is held back from the login would look like a condition that is not set.
var (
	users   = ask{table: "sys_user", query: "active=true^locked_out=false", need: []string{"name", "email", "active", "locked_out", "company", "department", "location"}}
	members = ask{table: "sys_user_grmember", need: []string{"user", "group"}}
	holders = ask{table: "sys_user_has_role", need: []string{"user", "role", "state"}}

	groups   = ask{table: "sys_user_group", need: []string{"name", "active", "parent"}}
	roles    = ask{table: "sys_user_role", need: []string{"name", "elevated_privilege"}}
	criteria = ask{table: "user_criteria", need: append([]string{"active", "match_all", "advanced"}, usualFields...)}
	bases    = ask{table: "kb_knowledge_base", need: []string{"title", "active"}, more: []string{"sys_domain", "owner", "kb_managers"}}
	settings = ask{table: "sys_properties", query: "name=glide.knowman.block_access_with_no_user_criteria", need: []string{"name", "value"}}

	canRead          = link("kb_uc_can_read_mtom")
	cannotRead       = link("kb_uc_cannot_read_mtom")
	canContribute    = link("kb_uc_can_contribute_mtom")
	cannotContribute = link("kb_uc_cannot_contribute_mtom")

	small = []ask{groups, roles, criteria, bases, settings, canRead, cannotRead, canContribute, cannotContribute}
)

func link(table string) ask {
	return ask{table: table, need: []string{"kb_knowledge_base", "user_criteria"}}
}

type person struct{ name, email, company, department, location string }

type pair struct {
	user, of string
	active   bool
}

type holder struct {
	user   int
	active bool
}

// picture is who everybody is at one moment. It is never changed after it was made.
type picture struct {
	users    []string // IDs
	about    []person
	at       map[string]int   // ID to place
	with     map[string][]int // "company/ID" to people
	groups   map[string]record
	below    map[string][]string // group to the groups inside
	members  map[string][]int
	roles    map[string]record
	byName   map[string]string // role to its ID
	held     map[string][]holder
	verdicts map[string]verdict
	bases    []base
	added    []string // see source
}

type base struct {
	id, title, note string
	readers         set
}

// world reads people, groups and criteria. Only one goroutine reads; the main work takes the
// newest picture.
type world struct {
	g      *source
	whole  bool // a rule names columns with groups, so every group matters
	people mirror[person]
	small  map[string]*mirror[record]
	pairs  map[string]*mirror[pair] // by table and condition

	mu     sync.Mutex
	asked  map[string]bool // names of roles that articles ask for
	newest *picture
}

func newWorld(g *source) *world {
	w := &world{g: g, small: map[string]*mirror[record]{}, pairs: map[string]*mirror[pair]{}, asked: map[string]bool{"snc_external": true}}
	for _, r := range g.rules {
		w.whole = w.whole || len(r.Groups) > 0
		w.want(r.Roles)
	}
	w.people = mirror[person]{ask: users, take: func(r record) (person, bool) {
		return person{name: r.get("name"), email: strings.ToLower(r.get("email")), company: r.get("company"), department: r.get("department"), location: r.get("location")},
			r.get("active") == "true" && r.get("locked_out") == "false"
	}}
	w.people.fields = users.need
	return w
}

func (w *world) want(names []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, n := range names {
		w.asked[n] = true
	}
}

func (w *world) take() *picture {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.newest
}

func (w *world) table(ctx context.Context, a ask) (map[string]record, error) {
	m := w.small[a.table]
	if m == nil {
		if a.fields = slices.Concat(a.need, a.more); a.table == criteria.table {
			a.fields = nil // customers add conditions of their own
		}
		m = &mirror[record]{ask: a, take: func(r record) (record, bool) { return r, true }}
		w.small[a.table] = m
	}
	err := m.refresh(ctx, w.g)
	if a.table == settings.table && unreadable(err) {
		return nil, nil // many logins may not read it. Then it counts as not set, which opens nothing
	}
	if err != nil {
		return nil, err
	}
	return maps.Clone(m.rows), nil // the picture must not change with the next reading
}

func unreadable(err error) bool {
	return errors.Is(err, errHeld) || appkit.Status(err) == http.StatusForbidden
}

// linked reads who is in some groups or has some roles.
func (w *world) linked(ctx context.Context, a ask, column string, ids []string, same map[string]string, used map[string]bool, do func(pair)) error {
	slices.Sort(ids)
	ids = slices.Compact(ids)
	parts := [][]string{nil} // the whole table
	if len(ids) <= 500 && !(w.whole && a.table == members.table) {
		parts = slices.Collect(slices.Chunk(ids, 50))
	}
	for _, part := range parts {
		key := a.table
		b := a
		if b.fields = a.need; part != nil {
			b.query = in(column, part)
			key += b.query
		}
		used[key] = true
		m := w.pairs[key]
		if m == nil {
			m = &mirror[pair]{ask: b, all: b.query, take: func(r record) (pair, bool) {
				return pair{user: keepOne(same, r.get("user")), of: keepOne(same, r.get(column)), active: r.get("state") == "active"}, true
			}}
			w.pairs[key] = m
		}
		if err := m.refresh(ctx, w.g); err != nil {
			return err
		}
		for _, one := range m.rows {
			do(one)
		}
	}
	return nil
}

// keepOne holds each ID once, however many rows name it.
func keepOne(same map[string]string, id string) string {
	if one, ok := same[id]; ok {
		return one
	}
	same[id] = strings.Clone(id)
	return same[id]
}

func (w *world) read(ctx context.Context) ([]appkit.Principal, error) {
	p := &picture{at: map[string]int{}, with: map[string][]int{}, below: map[string][]string{}, members: map[string][]int{},
		byName: map[string]string{}, held: map[string][]holder{}, verdicts: map[string]verdict{}, added: w.g.added}
	var err error
	if p.groups, err = w.table(ctx, groups); err != nil {
		return nil, err
	}
	if p.roles, err = w.table(ctx, roles); err != nil {
		return nil, err
	}
	found := map[string]map[string]record{}
	if w.g.articles {
		for _, a := range small[2:] {
			if found[a.table], err = w.table(ctx, a); err != nil {
				return nil, err
			}
		}
	}
	if err := w.people.refresh(ctx, w.g); err != nil {
		return nil, err
	}
	for id := range w.people.rows {
		p.users = append(p.users, id)
	}
	slices.Sort(p.users)
	for i, id := range p.users {
		one := w.people.rows[id]
		p.about, p.at[id] = append(p.about, one), i
		for field, v := range map[string]string{"company": one.company, "department": one.department, "location": one.location} {
			if v != "" {
				p.with[field+"/"+v] = append(p.with[field+"/"+v], i)
			}
		}
	}
	for id, one := range p.groups {
		if above := one.get("parent"); above != "" {
			p.below[above] = append(p.below[above], id)
		}
	}
	for id, one := range p.roles {
		p.byName[one.get("name")] = id
	}
	if err := w.links(ctx, p, found[criteria.table]); err != nil {
		return nil, err
	}
	for id, one := range found[criteria.table] {
		p.verdicts[id] = p.judge(one)
	}
	p.knowledgeBases(found)
	w.mu.Lock()
	w.newest = p
	w.mu.Unlock()
	return nil, nil
}

// links reads the groups and roles that matter.
func (w *world) links(ctx context.Context, p *picture, criteria map[string]record) error {
	var inGroups, haveRoles []string
	for _, c := range criteria {
		for _, id := range c.list("group") {
			inGroups = append(inGroups, p.inside(id)...)
		}
		haveRoles = append(haveRoles, c.list("role")...)
	}
	w.mu.Lock()
	for name := range w.asked {
		if id := p.byName[name]; id != "" {
			haveRoles = append(haveRoles, id)
		}
	}
	w.mu.Unlock()
	same, used := map[string]string{}, map[string]bool{}
	err := w.linked(ctx, members, "group", inGroups, same, used, func(one pair) {
		if i, ok := p.at[one.user]; ok {
			p.members[one.of] = append(p.members[one.of], i)
		}
	})
	if err != nil {
		return err
	}
	// Roles that come from a group or from another role have rows of their own here.
	// https://www.servicenow.com/docs/r/platform-security/access-control/Role-Mgmt-V2.html
	err = w.linked(ctx, holders, "role", haveRoles, same, used, func(one pair) {
		if i, ok := p.at[one.user]; ok {
			p.held[one.of] = append(p.held[one.of], holder{user: i, active: one.active})
		}
	})
	for key := range w.pairs {
		if !used[key] {
			delete(w.pairs, key)
		}
	}
	return err
}

const (
	unset    = "nobody is named for this knowledge base, and the property glide.knowman.block_access_with_no_user_criteria does not say false or cannot be read, so it is shown to nobody but its owner and managers"
	doubtful = "a condition of this knowledge base runs a script, is empty or cannot be read. It lets nobody in, and where it keeps people out it keeps out everybody"
)

// knowledgeBases works out who may read each knowledge base.
// https://www.servicenow.com/docs/r/servicenow-platform/knowledge-management/user-access-knowledge.html
func (p *picture) knowledgeBases(found map[string]map[string]record) {
	open := false // the default is documented in two ways, so only a clear "false" opens anything
	for _, one := range found[settings.table] {
		open = one.get("name") == "glide.knowman.block_access_with_no_user_criteria" && strings.EqualFold(one.get("value"), "false")
	}
	named := func(a ask) map[string][]string {
		out := map[string][]string{}
		for _, one := range found[a.table] {
			id := one.get("kb_knowledge_base")
			out[id] = append(out[id], one.get("user_criteria")) // an empty one is a criterion that cannot be read
		}
		return out
	}
	can, cannot, write, noWrite := named(canRead), named(cannotRead), named(canContribute), named(cannotContribute)
	for id, one := range found[bases.table] {
		b := base{id: id, title: one.get("title"), readers: p.none()}
		if one.get("active") != "true" || foreign(one) {
			if b.note = "this knowledge base is switched off"; foreign(one) {
				b.note = otherDomain
			}
			p.bases = append(p.bases, b)
			continue
		}
		read, kept, writers, notWriters := p.union(can[id]), p.union(cannot[id]), p.union(write[id]), p.union(noWrite[id])
		switch {
		case len(can[id]) > 0:
			b.readers = read.sure
		case open:
			b.readers = p.open()
		default:
			b.note = unset
		}
		if read.doubt || kept.doubt {
			b.note = doubtful
		}
		b.readers.or(writers.sure.without(notWriters.possible)) // who may write in it may also read it
		for _, u := range append(one.list("kb_managers"), one.get("owner")) {
			if i, ok := p.at[u]; ok {
				b.readers.add(i)
			}
		}
		b.readers.without(kept.possible) // "cannot read" beats everything
		p.bases = append(p.bases, b)
	}
}

// principals lists all people with what they match.
func (p *picture) principals(g *source, limits map[string]limit) []appkit.Principal {
	matches := make([][]string, len(p.users))
	give := func(name string) func(int) { return func(i int) { matches[i] = append(matches[i], name) } }
	var out []appkit.Principal
	group := func(id, name, note string) {
		one := appkit.Principal{ID: id, Kind: "group", Name: name, Note: note}
		if note != "" {
			one.State = appkit.Partly
		}
		out = append(out, one)
	}
	for _, b := range p.bases {
		name := g.name("kb", b.id+"/read")
		b.readers.each(give(name))
		group(name, b.title, b.note)
	}
	for id, l := range limits {
		who, doubt := p.meets(l)
		name, note := g.name("limit", id), ""
		who.each(give(name))
		if doubt {
			note = "a condition of these articles runs a script, is empty or cannot be read. It lets nobody in, and where it keeps people out it keeps out everybody"
		}
		group(name, "readers of articles with conditions of their own", note)
	}
	byGroup := false
	for _, r := range g.rules {
		byGroup = byGroup || len(r.Groups) > 0
		for _, role := range r.Roles {
			id := g.name("role", role)
			if slices.ContainsFunc(out, func(q appkit.Principal) bool { return q.ID == id }) {
				continue // another rule names it, too
			}
			p.holding(p.byName[role], true).each(give(id))
			group(id, role, "")
		}
	}
	for id, one := range p.groups {
		if byGroup && one.get("active") == "true" {
			seen := map[int]bool{}
			for _, i := range p.members[id] {
				if !seen[i] {
					seen[i] = true
					give(g.name("group", id))(i)
				}
			}
			group(g.name("group", id), one.get("name"), "")
		}
	}
	for i, id := range p.users {
		out = append(out, appkit.Principal{ID: g.name("user", id), Kind: "person", Name: p.about[i].name, Email: p.about[i].email,
			Matches: append(matches[i], g.name("user", id))})
	}
	return out
}
