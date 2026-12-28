package confluence

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/docstore"
)

// limits are the view restrictions that were set on one page itself.
type limits struct {
	who    []string // users and groups. nil: everybody who may see the space
	sum    string   // stands for who, to compare quickly
	partly bool     // some entries were of a kind we do not know, and were left out
	why    string   // not empty: they could not be read, so nobody sees the page
}

func (l *limits) same(o *limits) bool {
	return l.partly == o.partly && l.why == o.why && (l.who == nil) == (o.who == nil) && slices.Equal(l.who, o.who)
}

// text and known write limits into the stored state and back.
func (l *limits) text() string {
	out := "open"
	if l.who != nil {
		out = strings.Join(append([]string{"only"}, l.who...), "\n")
	}
	if l.partly {
		out = "partly " + out
	}
	return out
}

func known(text string) *limits {
	rest, partly := strings.CutPrefix(text, "partly ")
	switch parts := strings.Split(rest, "\n"); parts[0] {
	case "open":
		return &limits{partly: partly}
	case "only":
		return only(append([]string{}, parts[1:]...), partly)
	}
	return nil
}

func only(who []string, partly bool) *limits {
	slices.Sort(who)
	who = slices.Compact(who)
	return &limits{who: who, sum: sumOf(who), partly: partly}
}

func sumOf(who []string) string {
	h := sha256.Sum256([]byte(strings.Join(who, "\n")))
	return hex.EncodeToString(h[:16])
}

// learn takes in the restrictions of a page as they were at a moment. When they are different
// from before, all that is below gets new rows. The caller holds the lock.
func (s *store) learn(id string, l *limits, at time.Time) {
	n := s.nodes[id]
	if n == nil || at.Before(n.asked) {
		return // an older answer that came late
	}
	if n.lim != nil && !n.lim.same(l) || n.lim == nil && !n.early && len(s.below[id]) > 0 {
		s.tell(s.home(n), "root", id)
	}
	n.lim, n.asked, n.stale = l, at, false
	if l.why != "" {
		s.saved.Limits.Remove(id)
	} else if err := s.saved.Limits.Set(id, l.text()); err != nil && s.saved.full == nil {
		s.saved.full = err
	}
}

// home is the space of a node. What we may not open does not say, but what is below it does.
func (s *store) home(n *node) string {
	for range deepest {
		if n.space != "" {
			return n.space
		}
		next := n
		for id := range s.below[n.id] {
			if s.nodes[id] != nil {
				next = s.nodes[id]
				break
			}
		}
		if next == n {
			return ""
		}
		n = next
	}
	return ""
}

// readLimits asks who may see a page, apart from what it inherits. Only the state says whether a
// page is restricted at all: a restricted page can have an empty list, and an open one can have
// entries that do not count.
// https://developer.atlassian.com/cloud/confluence/rest/v2/api-group-content-permissions/
func (s *store) readLimits(ctx context.Context, kind, id string) error {
	at := time.Now()
	l, err := s.askLimits(ctx, kind, id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.learn(id, l, at)
	return nil
}

func (g *source) askLimits(ctx context.Context, kind, id string) (*limits, error) {
	hidden := &limits{why: "Confluence did not let us read who may see this page or something above it"}
	if kind == "embed" || kind == "attachment" || plural[kind] == "" {
		return &limits{why: "it is below something whose restrictions Confluence does not tell"}, nil
	}
	var is struct{ State string }
	err := g.c.Get(ctx, g.v2(plural[kind]+"/"+id+"/restriction-state"), &is)
	if st := appkit.Status(err); st == http.StatusNotFound || st == http.StatusForbidden {
		return hidden, nil
	}
	if err != nil {
		return nil, err
	}
	switch is.State {
	case "OPEN", "EDIT_RESTRICTED":
		return &limits{}, nil
	case "VIEW_RESTRICTED":
	default:
		return hidden, nil
	}
	who, partly := []string{}, false
	err = list(ctx, g.c, g.v2(plural[kind]+"/"+id+"/permissions"), url.Values{"operation": {"read"}, "limit": {"250"}}, func(page []struct {
		Operation string
		Principal struct{ PrincipalType, PrincipalID string }
	}) (bool, error) {
		for _, one := range page {
			p := one.Principal
			switch {
			case one.Operation != "read":
			case p.PrincipalID != "" && (p.PrincipalType == "user" || p.PrincipalType == "group"):
				who = append(who, g.name(p.PrincipalType, p.PrincipalID))
			default:
				partly = true
			}
		}
		return true, nil
	})
	if st := appkit.Status(err); st == http.StatusNotFound || st == http.StatusForbidden {
		return hidden, nil
	}
	return only(who, partly), err
}

// At most this many IDs go into one search. With expansions the search gives fewer results than
// were asked for, and does not say so. The numbers are only written down for Data Center:
// https://support.atlassian.com/confluence/kb/searching-for-content-with-the-rest-api-and-cql-always-limits-results-to-50/
const atOnce = 50

// compareLimits asks the search for the restrictions of many pages in one go. v2 has nothing like
// it, and Atlassian says that these expansions stay:
// https://community.developer.atlassian.com/t/new-confluence-v2-content-permissions-rest-apis/103298
//
// Its answer is only used to notice a change, never as the truth: it cannot tell an open page
// from a restricted one without entries. IDs without a full answer are missing in the result.
func (g *source) compareLimits(ctx context.Context, ids []string) (map[string]string, error) {
	type people struct {
		Results []struct{ AccountID, ID string }
		Limit   int
		Links   struct{ Next string } `json:"_links"`
	}
	var out struct {
		Results []struct {
			ID           string
			Restrictions struct {
				Read *struct {
					Restrictions struct{ User, Group *people }
				}
			}
		}
	}
	q := url.Values{"cql": {"id in (" + strings.Join(ids, ",") + ")"}, "limit": {"50"},
		"expand": {"restrictions.read.restrictions.user,restrictions.read.restrictions.group"}}
	if err := g.c.Get(ctx, g.v1("content/search")+"?"+q.Encode(), &out); err != nil {
		return nil, err
	}
	if out.Results == nil {
		return nil, errors.New("an answer of Confluence holds no list")
	}
	full := func(p *people) bool {
		return p != nil && p.Results != nil && p.Links.Next == "" && (p.Limit == 0 || len(p.Results) < p.Limit)
	}
	found := map[string]string{}
	for _, one := range out.Results {
		read := one.Restrictions.Read
		if read == nil || !full(read.Restrictions.User) || !full(read.Restrictions.Group) {
			continue
		}
		var who []string
		for _, u := range read.Restrictions.User.Results {
			who = append(who, g.name("user", u.AccountID))
		}
		for _, one := range read.Restrictions.Group.Results {
			who = append(who, g.name("group", one.ID))
		}
		if found[one.ID] = "open"; len(who) > 0 {
			found[one.ID] = only(who, false).text()
		}
	}
	return found, nil
}

const (
	mostDirect = 500     // entries in one list. Longer ones become one entry that people match
	mostSets   = 2000    // such entries of a source: every person can have all of them
	mostTokens = 100_000 // and what they are made of, which is stored
)

// access works out who may see a page. A person must be let in by the space, and by every page
// above it that is restricted, and by the page itself. The caller holds the lock.
func (s *store) access(n *node) appkit.Access {
	in := s.doors[n.space]
	if in == nil || in.why != "" {
		return appkit.Hidden("who may see this space could not be read")
	}
	if n.kind == "attachment" { // it has the rights of its page
		if n = s.nodes[n.parent]; n == nil {
			return appkit.Hidden("the page of this attachment is not known")
		}
	}
	var sets []*limits
	partly := in.partly
	for up, level := n, 0; ; level++ {
		if up == nil || up.lim == nil {
			return appkit.Hidden("who may see something above this page is not known yet")
		}
		if up.lim.why != "" {
			return appkit.Hidden(up.lim.why)
		}
		if level >= deepest {
			return appkit.Hidden("the pages above this one have no end")
		}
		if partly = partly || up.lim.partly; up.lim.who != nil {
			sets = append(sets, up.lim)
		}
		if up.parent == "" {
			break
		}
		up = s.nodes[up.parent]
	}
	a := appkit.Access{State: appkit.Known}
	if partly {
		a.State, a.Note = appkit.Partly, "an entry of an unknown kind was left out"
	}
	var ok bool
	if a.Readers, ok = s.joined([]*limits{{who: in.readers, sum: in.sum}}); ok && len(sets) > 0 {
		a.LimitedTo, ok = s.joined(sets)
	}
	if !ok {
		return appkit.Hidden("there are more combinations of restrictions than this source can keep apart")
	}
	return a
}

// joined is direct with a memory, because many pages are below the same ones.
func (s *store) joined(all []*limits) ([]string, bool) {
	key, sets := make([]string, len(all)), make([][]string, len(all))
	for i, l := range all {
		key[i], sets[i] = l.sum, l.who
	}
	slices.Sort(key)
	name := strings.Join(slices.Compact(key), " ")
	if out, ok := s.lists[name]; ok {
		return out, true
	}
	out, ok := s.direct(sets)
	if ok {
		s.lists[name] = out
	}
	return out, ok
}

// direct returns one list that lets in exactly those who are in every set. When users and groups
// are mixed that cannot be written as a list. Then it is one entry with a name of its own, which
// People gives to everybody who fulfils all sets.
func (s *store) direct(sets [][]string) ([]string, bool) {
	var left [][]string
	for i, one := range sets {
		wider := false // another set that lies inside this one makes this one needless
		for j, other := range sets {
			wider = wider || i != j && inside(other, one) && (len(other) < len(one) || j < i)
		}
		if !wider {
			left = append(left, one)
		}
	}
	if len(left) > 1 && !slices.ContainsFunc(left, func(one []string) bool { return slices.ContainsFunc(one, func(t string) bool { return !s.person(t) }) }) {
		both := slices.Clone(left[0])
		for _, one := range left[1:] {
			both = slices.DeleteFunc(both, func(t string) bool { return !in(one, t) })
		}
		left = [][]string{both}
	}
	if len(left) == 1 && len(left[0]) == 0 { // an empty limited_to would mean "no condition"
		return []string{s.name("nobody", "")}, true
	}
	if len(left) == 1 && len(left[0]) <= mostDirect {
		return left[0], true
	}
	slices.SortFunc(left, slices.Compare)
	h, size := sha256.New(), 0
	for _, one := range left {
		size += len(one)
		_, _ = h.Write([]byte(strings.Join(one, "\n") + "\n\n"))
	}
	// The name comes from the content. When restrictions change, rows get a new name, and nobody
	// has it before the people were compared with the new restrictions.
	name := s.name("all-of", hex.EncodeToString(h.Sum(nil)[:16]))
	if s.sets[name] == nil {
		for _, one := range s.sets {
			for _, part := range one {
				size += len(part)
			}
		}
		if len(s.sets) >= mostSets || size > mostTokens {
			return nil, false
		}
		s.sets[name] = left
	}
	return []string{name}, true
}

func (s *store) person(token string) bool { return strings.HasPrefix(token, s.name("user", "")) }

func in(sorted []string, t string) bool { _, ok := slices.BinarySearch(sorted, t); return ok }

func inside(small, large []string) bool {
	return !slices.ContainsFunc(small, func(t string) bool { return !in(large, t) })
}

// tidySets forgets combinations that no page needs any more. The caller holds the lock.
func (s *store) tidySets() {
	var ids []string
	for id, n := range s.nodes {
		if n.lim == nil && n.kind != "attachment" && n.kind != "embed" {
			return // not everything is known yet
		}
		if n.listed && n.kind != "attachment" {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids) // when there is no room for all, it is always the same pages that have none
	s.sets, s.lists = map[string][][]string{}, map[string][]string{}
	for _, id := range ids {
		s.access(s.nodes[id])
	}
}

// Rights is part of docstore.Store.
func (s *store) Rights(ctx context.Context, it docstore.Item) (appkit.Access, error) {
	if it.Folder {
		// Only sent when everything below needs new rows. The answer is different every time, so
		// that docstore always goes through all of it.
		return appkit.Access{State: appkit.Known, Readers: []string{time.Now().Format(time.RFC3339Nano)}}, nil
	}
	if err := s.wait(ctx); err != nil {
		return appkit.Access{}, err
	}
	if err := s.parents(ctx, it.ID); err != nil {
		return appkit.Access{}, err
	}
	s.mu.Lock()
	n := s.nodes[it.ID]
	if n == nil {
		s.mu.Unlock()
		return appkit.Hidden("this page is gone"), nil
	}
	space, there := n.space, s.doors[n.space] != nil
	s.mu.Unlock()
	if !there { // a space that is newer than the last round of guard
		if err := s.readDoor(ctx, space); err != nil {
			return appkit.Access{}, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.access(n), nil
}
