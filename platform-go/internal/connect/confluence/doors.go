package confluence

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect/appkit"
)

// door is who may see a space.
type door struct {
	readers []string
	sum     string
	partly  bool
	why     string // not empty: it could not be read
}

func (d *door) same(o *door) bool {
	return d.partly == o.partly && d.why == o.why && slices.Equal(d.readers, o.readers)
}

// roles are the roles of a site. Confluence is moving from single permissions to roles; between
// the two, both count.
// https://support.atlassian.com/confluence-cloud/docs/faq-role-based-access-in-confluence/
type roles struct {
	mode   string          // PRE_ROLES, ROLES_TRANSITION, ROLES, or "" when we may not know
	view   map[string]bool // role to whether it lets people see the space
	public bool            // people without a login may use the site
}

// refused says whether Confluence understood the question and will not answer it. A login that is
// not accepted at all is something else, and stops the source.
func refused(err error) bool {
	return appkit.Lasting(err) && appkit.Status(err) != http.StatusUnauthorized
}

func (g *source) roles(ctx context.Context) (roles, error) {
	out := roles{view: map[string]bool{}}
	var mode struct{ Mode string }
	// https://developer.atlassian.com/cloud/confluence/rest/v2/api-group-space-roles/
	if err := g.c.Get(ctx, g.v2("space-role-mode"), &mode); err != nil && !refused(err) {
		return out, err
	}
	out.mode = mode.Mode
	if out.mode != "PRE_ROLES" {
		err := list(ctx, g.c, g.v2("space-roles"), url.Values{"limit": {"250"}}, func(page []struct {
			ID               string
			SpacePermissions []string
		}) (bool, error) {
			for _, one := range page {
				out.view[one.ID] = slices.Contains(one.SpacePermissions, "read/space")
			}
			return true, nil
		})
		if err != nil && !refused(err) {
			return out, err
		}
	}
	// A space can only be public when the site is. We ask for what a stranger may do.
	// https://support.atlassian.com/confluence-cloud/docs/make-a-space-public/
	var stranger struct {
		Operations []struct{ Operation, TargetType string }
	}
	if err := g.c.Get(ctx, g.v1("user/anonymous")+"?expand=operations", &stranger); err != nil && !refused(err) {
		return out, err
	}
	for _, o := range stranger.Operations {
		out.public = out.public || o.Operation == "use" && o.TargetType == "application"
	}
	return out, nil
}

// door asks who may see a space.
func (g *source) door(ctx context.Context, id string, in roles) (*door, error) {
	d := &door{readers: []string{}}
	if in.mode != "ROLES" {
		// https://developer.atlassian.com/cloud/confluence/rest/v2/api-group-space-permissions/
		err := list(ctx, g.c, g.v2("spaces/"+id+"/permissions"), url.Values{"limit": {"250"}}, func(page []struct {
			Principal struct{ Type, ID string }
			Operation struct{ Key, TargetType string }
		}) (bool, error) {
			for _, one := range page {
				if one.Operation.Key != "read" || one.Operation.TargetType != "space" {
					continue
				}
				switch p := one.Principal; {
				case p.ID != "" && (p.Type == "user" || p.Type == "group"):
					d.readers = append(d.readers, g.name(p.Type, p.ID))
				case p.Type == "role" && has(in.view, p.ID): // the assignments below say who has it
				case p.Type == "role":
					g.class(d, p.ID, in.public)
				default:
					d.partly = true
				}
			}
			return true, nil
		})
		if refused(err) {
			return &door{why: "refused"}, nil
		}
		if err != nil {
			return nil, err
		}
	}
	if in.mode != "PRE_ROLES" {
		err := list(ctx, g.c, g.v2("spaces/"+id+"/role-assignments"), url.Values{"limit": {"250"}}, func(page []struct {
			RoleID    string
			Principal struct{ PrincipalType, PrincipalID string }
		}) (bool, error) {
			for _, one := range page {
				if !has(in.view, one.RoleID) {
					d.partly = true
				}
				if !in.view[one.RoleID] {
					continue
				}
				switch p := one.Principal; p.PrincipalType {
				case "USER", "GROUP":
					d.readers = append(d.readers, g.name(strings.ToLower(p.PrincipalType), p.PrincipalID))
				case "ACCESS_CLASS":
					g.class(d, p.PrincipalID, in.public)
				default:
					d.partly = true
				}
			}
			return true, nil
		})
		if refused(err) {
			if in.mode == "ROLES" {
				return &door{why: "refused"}, nil
			}
			d.partly = d.partly || in.mode != ""
		} else if err != nil {
			return nil, err
		}
	}
	slices.Sort(d.readers)
	d.readers = slices.Compact(d.readers)
	if slices.Contains(d.readers, appkit.Anyone) {
		d.readers = []string{appkit.Anyone}
	}
	d.sum = sumOf(d.readers)
	return d, nil
}

func has[T any](m map[string]T, k string) bool { _, ok := m[k]; return ok }

// class lets in the people that Confluence itself puts together. Guests are in none of them: they
// see a space only when they, or a group of theirs, are named.
func (g *source) class(d *door, id string, public bool) {
	switch id {
	case "all-licensed-users", "authenticated-users":
		d.readers = append(d.readers, g.name("class", "users"))
	case "all-product-admins":
		d.readers = append(d.readers, g.name("class", "admins"))
	case "anonymous-users":
		if public {
			d.readers = append(d.readers, appkit.Anyone)
		}
	default: // jsm-project-admins: Confluence does not tell who they are
		d.partly = true
	}
}

// guard reads again and again who may see each space.
func (s *store) guard(ctx context.Context) error {
	for first := true; ; first = false {
		from := time.Now()
		spaces, err := s.source.spaces(ctx)
		if err != nil {
			return err
		}
		in, err := s.source.roles(ctx)
		if err != nil {
			return fmt.Errorf("the roles of spaces: %w", err)
		}
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(3)
		for id := range spaces {
			g.Go(appkit.Calm(func() error {
				d, err := s.source.door(gctx, id, in)
				if err != nil {
					return fmt.Errorf("who may see a space: %w", err)
				}
				s.setDoor(id, d)
				return nil
			}))
		}
		if err := g.Wait(); err != nil {
			return err
		}
		s.mu.Lock()
		s.guarded = from
		s.mu.Unlock()
		if first {
			s.begin()
		}
		if err := appkit.Sleep(ctx, s.people-time.Since(from)); err != nil {
			return err
		}
	}
}

func (s *store) setDoor(id string, d *door) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.doors[id]; old != nil && !old.same(d) {
		s.tell(id, "root", wholeSpace)
	}
	s.doors[id] = d
}

func (s *store) readDoor(ctx context.Context, id string) error {
	in, err := s.source.roles(ctx)
	if err != nil {
		return err
	}
	d, err := s.source.door(ctx, id, in)
	if err == nil {
		s.setDoor(id, d)
	}
	return err
}
