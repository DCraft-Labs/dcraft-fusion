package confluence

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect/appkit"
)

// newest reads only what was changed last, until it meets what is known.
func (s *store) newest(ctx context.Context) error {
	for _, kind := range []string{"page", "blogpost", "attachment"} {
		parts := s.chunks()
		if kind == "attachment" {
			parts = [][]string{nil}
		}
		for _, part := range parts {
			q := url.Values{"status": {"current"}, "limit": {"50"}, "sort": {"-modified-date"}}
			if part != nil {
				q.Set("space-id", strings.Join(part, ","))
			}
			pages := 0
			err := list(ctx, s.c, s.v2(plural[kind]), q, func(page []content) (bool, error) {
				pages++
				return !s.take(kind, page) && pages < mostNew, nil
			})
			if st := appkit.Status(err); err != nil && st != http.StatusNotFound && st != http.StatusBadRequest { // see tree
				return err
			}
		}
	}
	for _, kind := range []string{"footer-comments", "inline-comments"} {
		if !s.comments {
			break
		}
		pages := 0
		err := list(ctx, s.c, s.v2(kind), url.Values{"limit": {"50"}, "sort": {"-modified-date"}}, func(page []content) (bool, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			pages++
			all := true
			for _, c := range page {
				fresh := true
				s.heard(kind, c, &fresh)
				all = all && fresh
			}
			return all && pages < mostNew, nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

const mostNew = 20 // pages of a list that newest reads. The next round finds what is beyond

type place struct{ kind, id string }

// search compares the restrictions of all pages with what is known, many with one question. Where
// something looks different, the page is asked for properly.
func (s *store) search(ctx context.Context, between func() error) error {
	s.mu.Lock()
	var ids []string
	for id, n := range s.nodes {
		if n.kind != "attachment" && n.kind != "embed" {
			ids = append(ids, id)
		}
	}
	s.mu.Unlock()
	slices.Sort(ids)
	for some := range slices.Chunk(ids, 4*atOnce) {
		g, gctx := errgroup.WithContext(ctx)
		for part := range slices.Chunk(some, atOnce) {
			g.Go(appkit.Calm(func() error { return s.compare(gctx, part) }))
		}
		if err := g.Wait(); err != nil {
			return err
		}
		if err := between(); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) compare(ctx context.Context, ids []string) error {
	found, err := s.compareLimits(ctx, ids)
	if refused(err) { // perhaps one of them was deleted just now
		slog.Warn("Confluence refused to compare the restrictions of many pages at once; they are asked for one by one, which is slower", "status", appkit.Status(err))
	} else if err != nil {
		return err
	}
	var ask []place
	s.mu.Lock()
	for _, id := range ids {
		n := s.nodes[id]
		if n == nil || n.lim == nil && s.loading { // the load asks for it itself
			continue
		}
		mark, answered := found[id]
		if n.lim != nil && n.lim.why == "" && !n.stale && answered &&
			(mark == n.mark || n.mark == "" && mark == strings.TrimPrefix(n.lim.text(), "partly ")) {
			n.mark = mark
			continue
		}
		n.mark = mark
		ask = append(ask, place{n.kind, id})
	}
	s.mu.Unlock()
	return s.properly(ctx, ask)
}

func (s *store) properly(ctx context.Context, ask []place) error {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(3)
	for _, p := range ask {
		g.Go(appkit.Calm(func() error { return s.readLimits(gctx, p.kind, p.id) }))
	}
	return g.Wait()
}

// again asks properly for the pages that were asked for longest ago. It finds, some time, what
// the search cannot show, and keeps this source right should the search ever answer less.
func (s *store) again(ctx context.Context, between func() error) error {
	s.mu.Lock()
	var all []*node
	for _, n := range s.nodes {
		if n.lim != nil && n.kind != "attachment" && n.kind != "embed" {
			all = append(all, n)
		}
	}
	slices.SortFunc(all, func(a, b *node) int { return a.asked.Compare(b.asked) })
	all = all[:min(len(all), max(10, int(s.poll.Seconds())*s.perSecond/5))]
	ask := make([]place, len(all))
	for i, n := range all {
		ask[i] = place{n.kind, n.id}
	}
	s.mu.Unlock()
	for part := range slices.Chunk(ask, 10) {
		if err := s.properly(ctx, part); err != nil {
			return err
		}
		if err := between(); err != nil {
			return err
		}
	}
	return nil
}
