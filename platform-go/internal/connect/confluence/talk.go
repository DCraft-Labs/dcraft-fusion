package confluence

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/connect/appkit"
)

// talk reads which comments there are.
func (s *store) talk(ctx context.Context, between func() error) error {
	seen, late := map[string]bool{}, map[string]content{}
	for _, kind := range []string{"footer-comments", "inline-comments"} {
		err := list(ctx, s.c, s.v2(kind), url.Values{"limit": {"250"}}, func(page []content) (bool, error) {
			s.mu.Lock()
			for _, c := range page {
				if seen[c.ID] = true; !s.heard(kind, c, nil) {
					late[c.ID] = c
				}
			}
			s.mu.Unlock()
			return true, between()
		})
		if err != nil {
			return err
		}
		s.mu.Lock()
		for left := -1; left != len(late); { // answers can come before what they answer
			left = len(late)
			for id, c := range late {
				if s.heard(kind, c, nil) {
					delete(late, id)
				}
			}
		}
		clear(late)
		s.mu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, r := range s.remarks {
		if !seen[id] && r.round != s.round { // deleted: the page is read again without it
			delete(s.remarks, id)
			delete(s.on[r.page], id)
			if n := s.nodes[r.page]; n != nil {
				s.offer(n)
			}
		}
	}
	return nil
}

// heard notes a comment, and in fresh whether it is new. It returns false when it is not clear
// yet which page it is on. The caller holds the lock.
func (s *store) heard(kind string, c content, fresh *bool) bool {
	page := c.PageID
	if page == "" {
		page = c.BlogPostID
	}
	if up := s.remarks[c.ParentCommentID]; page == "" && up != nil {
		page = up.page
	}
	if page == "" {
		return c.ParentCommentID == "" // on an attachment or an app's content
	}
	n := s.nodes[page]
	if n == nil || !n.listed || c.Status != "current" {
		return true
	}
	r := &remark{page: page, parent: c.ParentCommentID, kind: kind, version: c.Version.CreatedAt.Format(time.RFC3339Nano), round: s.round}
	if old := s.remarks[c.ID]; fresh != nil {
		*fresh = old == nil || old.version != r.version
	}
	s.remarks[c.ID] = r
	add(s.on, page, c.ID)
	s.offer(n)
	return true
}

// said returns the comments of a page, oldest first. Lists of a page hold only the first comment
// of each thread, so threads with answers are asked for once more.
// https://developer.atlassian.com/cloud/confluence/rest/v2/api-group-comment/
func (s *store) said(ctx context.Context, kind, id string) (string, error) {
	at := []string{s.v2(plural[kind] + "/" + id + "/footer-comments"), s.v2(plural[kind] + "/" + id + "/inline-comments")}
	s.mu.Lock()
	for one := range s.on[id] {
		if r := s.remarks[one]; r.parent != "" {
			at = append(at, s.v2(r.kind+"/"+r.parent+"/children"))
		}
	}
	s.mu.Unlock()
	slices.Sort(at)
	all := map[string]content{}
	for _, address := range slices.Compact(at) {
		err := list(ctx, s.c, address, url.Values{"body-format": {"storage"}, "limit": {"250"}}, func(page []content) (bool, error) {
			for _, c := range page {
				if c.Status == "current" {
					all[c.ID] = c
				}
			}
			return true, nil
		})
		if err != nil && appkit.Status(err) != http.StatusNotFound { // deleted meanwhile; the next comparison sees it
			return "", err
		}
	}
	ids := make([]content, 0, len(all))
	for _, c := range all {
		ids = append(ids, c)
	}
	slices.SortFunc(ids, func(a, b content) int {
		if len(a.ID) != len(b.ID) {
			return len(a.ID) - len(b.ID)
		}
		return strings.Compare(a.ID, b.ID)
	})
	var b strings.Builder
	for _, c := range ids {
		if c.Body.Storage != nil && c.Body.Storage.Value != nil && b.Len() < s.textLimit {
			if text := readable(ctx, *c.Body.Storage.Value, s.textLimit); text != "" {
				b.WriteString(text + "\n")
			}
		}
	}
	return b.String(), nil
}
