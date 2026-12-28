package confluence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
)

type group struct{ ID, Name string }

// groups lists groups: those with a right to the product ("user" or "admin"), or all with "".
// https://developer.atlassian.com/cloud/confluence/rest/v1/api-group-group/
func (g *source) groups(ctx context.Context, right string) (map[string]group, error) {
	out, q := map[string]group{}, url.Values{}
	if right != "" {
		q.Set("accessType", right)
	}
	err := counted(ctx, g.c, g.v1("group"), q, func(page []group) {
		for _, one := range page {
			if one.ID != "" {
				out[one.ID] = one
			}
		}
	})
	if err == nil && right == "user" && len(out) == 0 {
		err = connect.Fatal(errors.New("Confluence names no group whose members may use it, so nobody could be given access"))
	}
	return out, err
}

type person struct {
	AccountID, AccountType, AccountStatus, DisplayName, Email string
	IsExternalCollaborator                                    bool // a guest
}

// People is part of docstore.Store. It reads only the groups that some space or page names. When a
// space is public it reads all: guests may see it too, and no list says who the guests are.
func (s *store) People(ctx context.Context) ([]appkit.Principal, error) {
	if err := s.wait(ctx); err != nil {
		return nil, err
	}
	users, err := s.source.groups(ctx, "user")
	if err != nil {
		return nil, err
	}
	admins, err := s.source.groups(ctx, "admin")
	if err != nil {
		return nil, err
	}
	all, err := s.source.groups(ctx, "")
	if err != nil {
		return nil, err
	}
	named := s.named()
	in := map[string][]string{} // group to its people
	unread := map[string]bool{}
	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(4)
	for id := range all {
		token := s.name("group", id)
		must := has(users, id) || has(admins, id)
		if !named[token] && !must && !named[appkit.Anyone] {
			delete(all, id)
			continue
		}
		g.Go(appkit.Calm(func() error {
			var who []string
			err := counted(gctx, s.c, s.v1("group/"+url.PathEscape(id)+"/membersByGroupId"), url.Values{}, func(page []struct{ AccountID, AccountType string }) {
				for _, one := range page {
					if one.AccountID != "" && one.AccountType != "app" {
						who = append(who, one.AccountID)
					}
				}
			})
			mu.Lock()
			defer mu.Unlock()
			if appkit.Status(err) == http.StatusNotFound || refused(err) && !must { // deleted meanwhile, or closed to us
				unread[id] = true
				return nil
			}
			in[id] = who
			return err
		}))
	}
	if err := g.Wait(); err != nil {
		return nil, fmt.Errorf("the members of a group: %w", err)
	}
	ids := map[string]bool{}
	for _, who := range in {
		for _, id := range who {
			ids[id] = true
		}
	}
	for token := range named {
		if s.person(token) {
			ids[strings.TrimPrefix(token, s.name("user", ""))] = true
		}
	}
	people, err := s.source.persons(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("people: %w", err)
	}
	return s.principals(people, all, users, admins, in, unread), nil
}

// named lists every user and group that a space or a page names.
func (s *store) named() map[string]bool {
	out := map[string]bool{}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.doors {
		for _, t := range d.readers {
			out[t] = true
		}
	}
	for _, n := range s.nodes {
		if n.lim != nil {
			for _, t := range n.lim.who {
				out[t] = true
			}
		}
	}
	for _, sets := range s.sets {
		for _, one := range sets {
			for _, t := range one {
				out[t] = true
			}
		}
	}
	return out
}

// persons looks people up and leaves out who cannot sign in: closed and suspended accounts, apps.
// https://developer.atlassian.com/cloud/confluence/rest/v2/api-group-user/
func (g *source) persons(ctx context.Context, ids map[string]bool) ([]person, error) {
	list := make([]string, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	slices.Sort(list)
	var out []person
	for part := range slices.Chunk(list, 100) {
		var got struct{ Results []person }
		if _, err := g.c.JSON(ctx, http.MethodPost, g.v2("users-bulk"), map[string]any{"accountIds": part}, &got); err != nil {
			return nil, err
		}
		if got.Results == nil {
			return nil, errors.New("an answer of Confluence holds no list")
		}
		var mails []string
		for _, p := range got.Results {
			if p.AccountStatus == "active" && p.AccountType == "atlassian" {
				if out = append(out, p); p.Email != "" {
					mails = append(mails, p.Email)
				}
			}
		}
		if err := g.shutOut(ctx, mails); err != nil {
			return nil, err
		}
	}
	return slices.DeleteFunc(out, func(p person) bool { return g.shut[strings.ToLower(p.Email)] }), nil
}

// shutOut notes which of these people may not use the site. A person whose access was suspended
// there can still have an active account and be in the groups. Only one goroutine reads people.
// https://developer.atlassian.com/cloud/confluence/rest/v2/api-group-user/#api-user-access-check-access-by-email-post
func (g *source) shutOut(ctx context.Context, mails []string) error {
	if len(mails) == 0 {
		return nil
	}
	body, err := json.Marshal(map[string]any{"emails": mails})
	if err != nil {
		return err
	}
	ask := appkit.Req{Method: http.MethodPost, URL: g.v2("user/access/check-access-by-email"), Body: body, Tries: 2,
		Header: http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json"}}}
	_, raw, err := g.c.Do(ctx, ask)
	for n := 0; n < 5 && appkit.Status(err) == http.StatusTooManyRequests; n++ {
		_, raw, err = g.c.Do(ctx, ask)
	}
	if refused(err) || appkit.Status(err) >= 500 { // 503 is the documented answer when this is turned off, so it is not tried for long
		if !g.told { // those that were shut out before stay so
			slog.Warn("Confluence does not say whose access to the site was suspended; only closed accounts are left out")
		}
		g.told = true
		return nil
	}
	if err != nil {
		return err
	}
	var in struct{ EmailsWithoutAccess []string }
	if err := g.c.Decode(raw, &in); err != nil {
		return err
	}
	if g.shut == nil {
		g.shut = map[string]bool{}
	}
	for _, m := range mails {
		delete(g.shut, strings.ToLower(m))
	}
	for _, m := range in.EmailsWithoutAccess {
		g.shut[strings.ToLower(m)] = true
	}
	return nil
}

func (s *store) principals(people []person, all, users, admins map[string]group, in map[string][]string, unread map[string]bool) []appkit.Principal {
	matches, guest := map[string][]string{}, map[string]bool{}
	for _, p := range people {
		matches[p.AccountID], guest[p.AccountID] = nil, p.IsExternalCollaborator
	}
	holders := map[string][]string{} // entry to the people who match it
	give := func(token string, who ...string) {
		for _, id := range who {
			if _, ok := matches[id]; ok {
				matches[id] = append(matches[id], token)
				holders[token] = append(holders[token], id)
			}
		}
	}
	member, admin := map[string]bool{}, map[string]bool{}
	for id := range users {
		for _, who := range in[id] {
			member[who] = true
		}
	}
	for id := range admins {
		for _, who := range in[id] {
			member[who], admin[who] = true, true
		}
	}
	for id := range matches {
		if !member[id] && !guest[id] { // without the product nobody gets in, whatever a page says
			delete(matches, id)
			continue
		}
		give(s.name("user", id), id)
		if !guest[id] {
			give(s.name("class", "users"), id)
			if admin[id] {
				give(s.name("class", "admins"), id)
			}
		}
	}
	var out []appkit.Principal
	for id, one := range all {
		p := appkit.Principal{ID: s.name("group", id), Kind: "group", Name: one.Name}
		if unread[id] {
			p.State, p.Note = appkit.Unknown, "Confluence did not let us read its members, so nobody sees anything through it"
		}
		out = append(out, p)
		who := slices.Clone(in[id])
		slices.Sort(who)
		give(p.ID, slices.Compact(who)...)
	}
	s.mu.Lock()
	for name, sets := range s.sets {
		met := map[string]int{} // person to how many of the sets let the person in
		for i, one := range sets {
			for _, token := range one {
				for _, id := range holders[token] {
					if met[id] == i {
						met[id]++
					}
				}
			}
		}
		for id, n := range met {
			if n == len(sets) {
				matches[id] = append(matches[id], name)
			}
		}
	}
	s.mu.Unlock()
	for _, p := range people {
		m, ok := matches[p.AccountID]
		if !ok {
			continue
		}
		one := appkit.Principal{ID: s.name("user", p.AccountID), Kind: "person", Name: p.DisplayName, Email: strings.ToLower(p.Email), Matches: m}
		if p.Email == "" {
			one.State, one.Note = appkit.Partly, "this person hides the mail address in the Atlassian profile, so the person cannot be found by it"
		} else if guest[p.AccountID] {
			one.Note = "a guest of this site"
		}
		out = append(out, one)
	}
	return out
}
