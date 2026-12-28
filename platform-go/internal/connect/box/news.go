package box

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/docstore"
)

// news is what a batch of events means, by owner.
type news struct {
	items  map[string][]docstore.Item
	gone   map[string][]string
	away   map[string]string // items of an unknown former owner, with the owner they have now
	closed map[string]bool   // people who were deactivated
	// whole holds people whose rights must all be read again, "" for everybody, with the event.
	whole map[string]string
}

// ref is an item that events named.
type ref struct {
	kind, id, owner, by string
	stamp               string // the event, when the rights of what is below may have changed
	moved               bool   // it may have had another owner

	now *entry // as it is now, nil when nobody can open it
}

// digest finds out how the named items are now. Events come late, twice and in any order, so what
// they say about the item itself does not count.
func (s *source) digest(ctx context.Context, b *batch) (*news, time.Time, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.news != nil {
		return b.news, b.read, nil
	}
	n := &news{items: map[string][]docstore.Item{}, gone: map[string][]string{}, away: map[string]string{}, closed: map[string]bool{}, whole: map[string]string{}}
	at, refs := map[string]*ref{}, []*ref(nil)
	for _, e := range b.events {
		if slices.Contains(aboutWalls, e.Type) {
			n.whole[""] = e.ID
			continue
		}
		if slices.Contains(aboutPeople, e.Type) {
			if u := string(e.about.UserID); u != "" && s.reads(u) && !n.closed[u] {
				on, err := s.alive(ctx, u)
				if err != nil {
					return nil, time.Time{}, err
				}
				n.closed[u] = !on
			}
			continue
		}
		if slices.Contains(aboutGroups, e.Type) {
			continue // People takes care of them
		}
		owner, by := "", ""
		if e.about.OwnedBy != nil {
			owner = string(e.about.OwnedBy.ID)
		}
		if e.By != nil {
			by = string(e.By.ID)
		}
		moves, shares := slices.Contains(aboutMoves, e.Type), slices.Contains(aboutRights, e.Type)
		kind, id := e.about.item()
		if kind == "" {
			if moves || shares {
				slog.Warn("an event of Box about rights does not name its item; all rights are read again", "event", e.Type)
				n.whole[owner] = e.ID
			}
			continue
		}
		r := at[key(kind, id)]
		if r == nil {
			r = &ref{kind: kind, id: id}
			at[key(kind, id)] = r
			refs = append(refs, r)
		}
		if owner != "" {
			r.owner = owner
		}
		r.by, r.moved = by, r.moved || moves || shares // a new owner is a change of role
		if moves || shares {
			r.stamp = e.ID
		}
	}
	began := time.Now()
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(6)
	for _, r := range refs {
		g.Go(appkit.Calm(func() error { return s.locate(gctx, r) }))
	}
	if err := g.Wait(); err != nil {
		return nil, time.Time{}, err
	}
	for _, r := range refs {
		s.sort(n, r)
	}
	b.news, b.read = n, began
	return n, began, nil
}

// locate asks for an item as the people who may own it, and at last as its real owner, who alone
// sees the whole path above it.
func (s *source) locate(ctx context.Context, r *ref) error {
	asked := map[string]bool{}
	for _, user := range []string{r.owner, s.seen.owner(key(r.kind, r.id)), r.by} {
		for user != "" && !asked[user] && s.reads(user) {
			asked[user] = true
			e, err := s.find(ctx, user, r.kind, r.id)
			if err != nil {
				return err
			}
			if e == nil {
				break
			}
			if e.Owner.ID == user {
				if s.belongs(e, user) {
					e.stamp, r.now = r.stamp, e
				}
				return nil
			}
			user = e.Owner.ID
		}
	}
	return nil
}

// sort puts an item where it belongs, and takes it away from where it was.
func (s *source) sort(n *news, r *ref) {
	k := key(r.kind, r.id)
	before := s.seen.owner(k)
	if r.now != nil {
		owner := r.now.Owner.ID
		switch {
		case before == "" && r.moved:
			n.away[k] = owner
		case before != "" && before != owner:
			s.lose(n, before, k)
		}
		s.seen.put(owner, *r.now)
		n.items[owner] = append(n.items[owner], r.now.item())
		return
	}
	switch {
	case before != "":
		s.lose(n, before, k)
	case r.owner != "" && !r.moved:
		if s.reads(r.owner) {
			s.lose(n, r.owner, k)
		}
	default:
		n.away[k] = ""
	}
}

// lose takes an item and everything in it away from a person. While not everything in a folder is
// known, the folder is named too: then the framework looks which files are gone.
func (s *source) lose(n *news, user, k string) {
	files := s.seen.cut(k)
	if !s.seen.complete(user) && !slices.Contains(files, k) {
		files = append(files, k)
	}
	n.gone[user] = append(n.gone[user], files...)
}
