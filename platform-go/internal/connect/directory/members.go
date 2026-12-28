package directory

import (
	"context"
	"strconv"

	"dcraft/platform/internal/connect/appkit"
)

// memberships remembers who was sent as a member of what. People get numbers, so that each group
// is a small set of numbers: a million memberships take a few megabytes.
type memberships struct {
	Next   uint64                   `json:"next"`
	People appkit.KeySet            `json:"people"` // person to number
	All    map[string]*appkit.IDSet `json:"all"`    // group to people
	Direct map[string]*appkit.IDSet `json:"direct"` // group to those who are in it themselves
}

func (m *memberships) number(person string) (uint64, error) {
	if m.People.Has(person) {
		return strconv.ParseUint(m.People.Get(person), 10, 64)
	}
	m.Next++
	return m.Next, m.People.Set(person, strconv.FormatUint(m.Next, 10))
}

func (m *memberships) send(ctx context.Context, out *appkit.Out, r *Roster, load bool) error {
	all, direct := map[string]*appkit.IDSet{}, map[string]*appkit.IDSet{}
	name := map[uint64]string{}
	groups, own := r.belongs()
	put := func(to map[string]*appkit.IDSet, group string, n uint64) {
		if to[group] == nil {
			to[group] = &appkit.IDSet{}
		}
		to[group].Add(n)
	}
	for person, in := range groups {
		n, err := m.number(person)
		if err != nil {
			return err
		}
		name[n] = person
		for _, g := range in {
			put(all, g, n)
			if own[person][g] {
				put(direct, g, n)
			}
		}
	}
	row := func(group string, n uint64) error {
		return out.Put(ctx, "members", map[string]any{"group_id": group, "person_id": name[n], "direct": has(direct[group], n)})
	}
	if load {
		for g, set := range all {
			for _, n := range set.All() {
				if err := row(g, n); err != nil {
					return err
				}
			}
		}
		// What is sent live afterwards must not leave out rows that only this load brought.
		if len(m.All) == 0 {
			m.All, m.Direct = all, direct
		}
		return nil
	}
	for _, person := range m.People.All() {
		if n, err := m.number(person); err == nil && name[n] == "" {
			name[n] = person
		}
	}
	none := &appkit.IDSet{}
	for g, set := range all { // new, or no longer direct, or the other way round
		before, after := m.Direct[g], direct[g]
		if before == nil {
			before = none
		}
		if after == nil {
			after = none
		}
		changed := map[uint64]bool{}
		old := m.All[g]
		if old == nil {
			old = none
		}
		for _, list := range [][]uint64{set.Without(old), before.Without(after), after.Without(before)} {
			for _, n := range list {
				changed[n] = set.Has(n)
			}
		}
		for n, still := range changed {
			if still {
				if err := row(g, n); err != nil {
					return err
				}
			}
		}
	}
	for g, old := range m.All {
		now := all[g]
		if now == nil {
			now = none
		}
		for _, n := range old.Without(now) {
			if err := out.Delete(ctx, "members", map[string]any{"group_id": g, "person_id": name[n]}); err != nil {
				return err
			}
		}
	}
	m.All, m.Direct = all, direct
	for _, person := range m.People.All() { // forget who is in no group any more
		if len(groups[person]) == 0 {
			m.People.Remove(person)
		}
	}
	return nil
}

func has(s *appkit.IDSet, n uint64) bool { return s != nil && s.Has(n) }
