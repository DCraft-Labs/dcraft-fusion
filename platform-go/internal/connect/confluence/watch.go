package confluence

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect/appkit"
)

// watch reads the tree of all spaces and the restrictions of all pages, again and again. That
// is how deletes, moves and changed restrictions are noticed, because Confluence announces none
// of them. One round takes about one question for every 250 pages, attachments and comments, and
// one for every 50 pages; then the next one begins, but not more often than poll.
func (s *store) watch(ctx context.Context) error {
	quick := time.Now()
	between := func() error { // new content must not wait for a long round
		s.mu.Lock()
		on := s.started
		s.mu.Unlock()
		if !on || time.Since(quick) < s.poll {
			return nil
		}
		quick = time.Now()
		return s.newest(ctx)
	}
	for {
		from := time.Now()
		if err := s.tree(ctx, between); err != nil {
			return err
		}
		s.begin()
		if err := s.wait(ctx); err != nil {
			return err
		}
		if s.rights {
			if err := s.search(ctx, between); err != nil {
				return fmt.Errorf("who may see each page: %w", err)
			}
			if err := s.again(ctx, between); err != nil {
				return fmt.Errorf("who may see each page: %w", err)
			}
		}
		s.mu.Lock()
		s.watched, quick = from, time.Now()
		s.tidySets()
		s.mu.Unlock()
		if err := appkit.Sleep(ctx, s.poll-time.Since(from)); err != nil {
			return err
		}
	}
}

// begin lets docstore start, once both the tree and the rights of the spaces were read.
func (s *store) begin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started || s.round == 0 || s.guarded.IsZero() || !s.whole {
		return
	}
	s.started = true
	for _, n := range s.nodes { // what changed while nobody looked
		s.offer(n)
	}
	close(s.ready)
}

// chunks splits the chosen spaces, because a question takes 100 of them.
func (s *store) chunks() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.spaces))
	for id := range s.spaces {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return slices.Collect(slices.Chunk(ids, 100))
}

// take puts a page of a list into the tree. It returns whether something in it was known already.
func (s *store) take(kind string, page []content) (known bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range page {
		if c.ID == "" || c.Status != "current" {
			continue
		}
		n := c.node(kind, s.site)
		if kind != "attachment" {
			if _, chosen := s.spaces[n.space]; !chosen {
				continue
			}
			n.listed = true
		}
		if !s.see(n) {
			known = true
		}
	}
	return known
}

// tree reads everything there is, without content.
func (s *store) tree(ctx context.Context, between func() error) error {
	if err := s.signedIn(ctx); err != nil {
		return err
	}
	spaces, err := s.source.spaces(ctx)
	if err != nil {
		return err
	}
	if err := s.closed(ctx, spaces); err != nil {
		return err
	}
	s.mu.Lock()
	s.spaces = spaces
	s.round++
	s.mu.Unlock()
	for _, kind := range []string{"page", "blogpost", "attachment"} {
		parts := s.chunks()
		if kind == "attachment" { // v2 lists those of the whole site only
			parts = [][]string{nil}
		}
		for _, part := range parts {
			q := url.Values{"status": {"current"}, "limit": {"250"}}
			if part != nil {
				q.Set("space-id", strings.Join(part, ","))
				q.Set("sort", "id")
			}
			err := list(ctx, s.c, s.v2(plural[kind]), q, func(page []content) (bool, error) { s.take(kind, page); return true, between() })
			if st := appkit.Status(err); st == http.StatusNotFound || st == http.StatusBadRequest {
				if now, bad := s.source.spaces(ctx); bad == nil && !maps.Equal(now, spaces) { // one was deleted just now
					return s.tree(ctx, between)
				}
			}
			if err != nil {
				return fmt.Errorf("the list of %s: %w", plural[kind], err)
			}
		}
	}
	if s.comments {
		if err := s.talk(ctx, between); err != nil {
			return fmt.Errorf("the list of comments: %w", err)
		}
	}
	if err := s.missing(ctx); err != nil {
		return err
	}
	if err := s.holders(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.whole = true
	// What is stored about content that is no longer there. docstore removes the rows of what
	// vanished while nobody looked: it compares everything after a start.
	for _, id := range s.saved.Read.Some(s.saved.Read.Len()) {
		if n := s.nodes[id]; n == nil || !n.listed {
			s.saved.Read.Remove(id)
		}
	}
	for _, id := range s.saved.Limits.Some(s.saved.Limits.Len()) {
		if s.nodes[id] == nil {
			s.saved.Limits.Remove(id)
		}
	}
	return nil
}

// closed asks for each space that is no longer in the list before all its pages are removed.
func (s *store) closed(ctx context.Context, now map[string]space) error {
	s.mu.Lock()
	before := s.spaces
	s.mu.Unlock()
	gone := false
	for id, old := range before {
		if _, there := now[id]; there {
			continue
		}
		gone = true
		var sp space
		err := s.c.Get(ctx, s.v2("spaces/"+id), &sp)
		if err == nil && sp.Status == "current" && sp.Key == old.Key {
			return errors.New("the list of spaces was not complete")
		}
		if st := appkit.Status(err); err != nil && st != http.StatusNotFound && st != http.StatusForbidden {
			return err
		}
	}
	if !gone {
		return nil
	}
	return s.signedIn(ctx)
}

// missing looks for what was there before and is not in the lists now. Each is asked for before it
// is removed. Archived pages are removed too: Confluence itself does not find them in its search.
func (s *store) missing(ctx context.Context) error {
	s.mu.Lock()
	var gone []*node
	for _, n := range s.nodes {
		if n.listed && n.round != s.round {
			gone = append(gone, n)
		}
	}
	s.mu.Unlock()
	if len(gone) == 0 {
		return nil
	}
	still := make([]*node, len(gone))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(3)
	for i, n := range gone {
		s.mu.Lock()
		_, chosen := s.spaces[n.space]
		s.mu.Unlock()
		if !chosen { // the whole space is gone or hidden from us
			continue
		}
		g.Go(appkit.Calm(func() error {
			got, c, err := s.fetch(gctx, n.kind, n.id, false)
			if err == nil && got != nil && s.copied(c, got) {
				got.listed, still[i] = true, got
			}
			return err
		}))
	}
	if err := g.Wait(); err != nil {
		return err
	}
	// If the login stopped working in the middle, all of this looked deleted to a stranger.
	if err := s.signedIn(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, n := range gone {
		if still[i] == nil {
			s.forget(n)
		} else {
			s.see(still[i])
		}
	}
	return nil
}

// holders reads what is above the pages and is no current page itself: folders, whiteboards,
// databases, links in the tree, archived pages. Confluence has no list of them.
func (s *store) holders(ctx context.Context) error {
	done := map[string]bool{}
	for {
		var next []place
		s.mu.Lock()
		for _, n := range s.nodes {
			if up := s.nodes[n.parent]; n.parent != "" && n.kind != "attachment" && (n.listed || done[n.id]) && (up == nil || !up.listed) && !done[n.parent] {
				done[n.parent] = true
				next = append(next, place{n.parentKind, n.parent})
			}
		}
		if len(next) == 0 {
			for id, n := range s.nodes {
				if !n.listed && !done[id] {
					s.forget(n)
				}
			}
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(3)
		for _, p := range next {
			g.Go(appkit.Calm(func() error { return s.holder(gctx, p.kind, p.id) }))
		}
		if err := g.Wait(); err != nil {
			return err
		}
	}
}
