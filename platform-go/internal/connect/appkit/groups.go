package appkit

import "slices"

// Groups works out who is in which group when groups can hold groups.
type Groups struct {
	of      map[string][]string // person to groups
	parents map[string][]string // group to the groups that hold it
	above   map[string][]string // group to all groups around it, itself included
}

// Person says that a person is directly in a group.
func (g *Groups) Person(person, group string) { put(&g.of, person, group) }

// Nested says that a group is directly in another group.
func (g *Groups) Nested(inner, outer string) { put(&g.parents, inner, outer); g.above = nil }

func put(m *map[string][]string, k, v string) {
	if *m == nil {
		*m = map[string][]string{}
	}
	(*m)[k] = append((*m)[k], v)
}

// Of lists every group that a person is in, directly or through other groups.
func (g *Groups) Of(person string) []string {
	var out []string
	for _, direct := range g.of[person] {
		out = append(out, g.Around(direct)...)
	}
	return tidy(out)
}

// Around lists a group and every group that holds it. Circles are allowed.
func (g *Groups) Around(group string) []string {
	if found, ok := g.above[group]; ok {
		return found
	}
	seen, open := map[string]bool{group: true}, []string{group}
	for len(open) > 0 {
		next := open[len(open)-1]
		open = open[:len(open)-1]
		for _, p := range g.parents[next] {
			if !seen[p] {
				seen[p] = true
				open = append(open, p)
			}
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	slices.Sort(out)
	if g.above == nil {
		g.above = map[string][]string{}
	}
	g.above[group] = out
	return out
}
