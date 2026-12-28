package confluence

import (
	"context"
	"log/slog"
	"net/url"
	"regexp"
	"strings"
	"time"

	"dcraft/platform/internal/connect/appkit"
)

var digits = regexp.MustCompile(`[0-9]+$`)

// listen asks the audit log which restrictions were changed, and reads those pages at once. On a
// large site that is sooner than the search. Free sites have no such log, and only an
// administrator may read it, so nothing depends on it.
// https://developer.atlassian.com/cloud/admin/audit-log/rest/intro/
func (s *store) listen(ctx context.Context) error {
	if err := s.wait(ctx); err != nil || !s.rights {
		return err
	}
	for {
		from := time.Now()
		err := s.askLog(ctx)
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case appkit.Lasting(err) || s.noLog:
			slog.Info("the audit log of Confluence is not open to this login, or does not tell about restrictions; changed restrictions are found by comparing all pages")
			return nil
		case err != nil:
			slog.Warn("the audit log of Confluence did not answer; it is asked again later")
		}
		if err := appkit.Sleep(ctx, s.poll-time.Since(from)); err != nil {
			return err
		}
	}
}

func (s *store) askLog(ctx context.Context) error {
	if s.workspace == "" {
		id := s.cloud
		if id == "" {
			var info struct{ CloudID string }
			if err := s.log.Get(ctx, s.base+"/_edge/tenant_info", &info); err != nil {
				return err
			}
			if id = info.CloudID; !cloudID.MatchString(id) {
				s.noLog = true
				return nil
			}
		}
		at := s.gateway + "/audit-log/v1/workspaces/" + url.QueryEscape("ari:cloud:confluence::site/"+id)
		var catalog struct{ Data []struct{ ID string } }
		if err := s.log.Get(ctx, at+"/event-actions", &catalog); err != nil {
			return err
		}
		for _, a := range catalog.Data {
			if strings.Contains(a.ID, "restrict") {
				s.actions = append(s.actions, a.ID)
			}
		}
		if len(s.actions) == 0 {
			s.noLog = true // this site logs no restrictions
			return nil
		}
		s.workspace = at
	}
	// How late an event can appear is not documented, so each question looks back further.
	const back = 15 * time.Minute
	now := s.log.Time()
	for id, at := range s.events {
		if now.Sub(at) > 2*back {
			delete(s.events, id)
		}
	}
	type object struct{ ID string }
	q := url.Values{"from": {now.Add(-back).UTC().Format(time.RFC3339)}, "action": s.actions, "limit": {"1000"}}
	for range 10 {
		var page struct {
			Data []struct {
				ID         string
				Attributes struct{ Context, Container []object }
			}
			Links struct{ Next string }
		}
		if err := s.log.Get(ctx, s.workspace+"/events?"+q.Encode(), &page); err != nil {
			return err
		}
		var ask []place
		s.mu.Lock()
		for _, e := range page.Data {
			if _, old := s.events[e.ID]; old {
				continue
			}
			s.events[e.ID] = now
			for _, o := range append(e.Attributes.Context, e.Attributes.Container...) {
				if n := s.nodes[digits.FindString(o.ID)]; n != nil && n.kind != "attachment" {
					ask = append(ask, place{n.kind, n.id})
				}
			}
		}
		s.mu.Unlock()
		if err := s.properly(ctx, ask); err != nil {
			return err
		}
		next, err := url.Parse(page.Links.Next)
		if err != nil || next.Query().Get("cursor") == "" {
			return nil
		}
		q.Set("cursor", next.Query().Get("cursor"))
	}
	return nil
}
