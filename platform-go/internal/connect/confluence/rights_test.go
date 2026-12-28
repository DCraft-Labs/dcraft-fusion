package confluence

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"dcraft/platform/internal/connect/appkit"
)

// Random trees, restrictions and groups: who sees a page must be exactly who passes the space and
// every restriction above it. This is computed here in the plainest way and compared.
func TestEveryRestrictionCounts(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for round := range 200 {
		s := newStore(&source{site: "x"})
		in, people, all := map[string][]string{}, []person{}, map[string]group{}
		for i := range 6 {
			id := fmt.Sprint("p", i)
			people = append(people, person{AccountID: id, Email: id + "@x.com"})
			in["staff"] = append(in["staff"], id)
			for g := range 3 {
				if r.IntN(2) == 0 {
					in[fmt.Sprint("g", g)] = append(in[fmt.Sprint("g", g)], id)
				}
			}
		}
		for _, g := range []string{"staff", "g0", "g1", "g2"} {
			all[g] = group{ID: g, Name: g}
		}
		some := func() []string {
			out := []string{}
			for range r.IntN(4) {
				if r.IntN(2) == 0 {
					out = append(out, s.name("group", fmt.Sprint("g", r.IntN(3))))
				} else {
					out = append(out, s.name("user", fmt.Sprint("p", r.IntN(6))))
				}
			}
			return out
		}
		passes := func(who string, set []string) bool {
			return slices.ContainsFunc(set, func(token string) bool {
				if g, ok := strings.CutPrefix(token, s.name("group", "")); ok {
					return slices.Contains(in[g], who)
				}
				return token == s.name("user", who)
			})
		}
		space := only(append(some(), some()...), false)
		s.doors["1"] = &door{readers: space.who, sum: space.sum}
		must := map[string][][]string{}
		for i := range 12 {
			id := fmt.Sprint(i)
			n := &node{id: id, kind: "page", space: "1", listed: true, lim: &limits{}}
			if i > 0 {
				n.parent = fmt.Sprint(r.IntN(i))
			}
			must[id] = slices.Clone(must[n.parent])
			if r.IntN(2) == 0 {
				n.lim = only(some(), false)
				must[id] = append(must[id], n.lim.who)
			}
			s.nodes[id] = n
		}
		rows := map[string]appkit.Access{}
		for id, n := range s.nodes {
			rows[id] = s.access(n)
		}
		s.tidySets()
		for _, p := range s.principals(people, all, map[string]group{"staff": all["staff"]}, nil, in, nil) {
			if p.Kind != "person" {
				continue
			}
			who := strings.TrimSuffix(p.Email, "@x.com")
			for id, a := range rows {
				want := passes(who, space.who)
				for _, set := range must[id] {
					want = want && passes(who, set)
				}
				meets := func(list []string) bool {
					return slices.ContainsFunc(list, func(t string) bool { return slices.Contains(p.Matches, t) })
				}
				if got := meets(a.Readers) && (len(a.LimitedTo) == 0 || meets(a.LimitedTo)); got != want {
					t.Fatalf("round %d, page %s, %s: sees it: %v, should: %v\n%v\n%v", round, id, who, got, want, a, must[id])
				}
			}
		}
	}
}

func TestTooManyCombinationsHide(t *testing.T) {
	s := newStore(&source{site: "x"})
	s.doors["1"] = &door{readers: []string{appkit.Anyone}, sum: sumOf([]string{appkit.Anyone})}
	hidden := 0
	for i := range mostSets + 5 {
		up := &node{id: fmt.Sprint("u", i), kind: "page", space: "1", listed: true, lim: only([]string{s.name("group", fmt.Sprint(i))}, false)}
		n := &node{id: fmt.Sprint(i), kind: "page", space: "1", listed: true, parent: up.id, lim: only([]string{s.name("group", "g")}, false)}
		s.nodes[up.id], s.nodes[n.id] = up, n
		if a := s.access(n); a.State == appkit.Unknown {
			hidden++
		} else if len(a.LimitedTo) != 1 {
			t.Fatalf("no second condition: %v", a)
		}
	}
	if hidden != 5 {
		t.Errorf("%d pages are hidden, not 5", hidden)
	}
}

func TestLimitsAreStored(t *testing.T) {
	for _, l := range []*limits{{}, {partly: true}, only([]string{}, false), only([]string{"b", "a"}, true)} {
		if got := known(l.text()); got == nil || !got.same(l) || got.sum != l.sum {
			t.Errorf("%q became %v", l.text(), got)
		}
	}
	if known("") != nil || known("odd") != nil {
		t.Error("what is not stored must not be open")
	}
}

func TestStorageFormat(t *testing.T) {
	for in, want := range map[string]string{
		`<h1>One</h1><p>two <strong>three</strong>&nbsp;four&ndash;five</p>`:        "One\ntwo three four–five",
		`<ul><li>a</li><li>b</li></ul><table><tr><td>1</td><td>2</td></tr></table>`: "a\nb\n1\t2",
		`<ac:structured-macro ac:name="code"><ac:parameter ac:name="language">go</ac:parameter><ac:plain-text-body><![CDATA[a  <b>
  c]]></ac:plain-text-body></ac:structured-macro>`: "a  <b>\n  c",
		`<p><ac:link><ri:page ri:content-title="Other"/></ac:link> and <ac:link><ri:page ri:content-title="X"/><ac:plain-text-link-body><![CDATA[own words]]></ac:plain-text-link-body></ac:link></p>`: "Other and own words",
		`<ac:structured-macro ac:name="include"><ac:parameter ac:name=""><ac:link><ri:page ri:content-title="Secret"/></ac:link></ac:parameter></ac:structured-macro><p>x</p>`:                         "x",
		`<ac:structured-macro ac:name="panel"><ac:parameter ac:name="title">Note</ac:parameter><ac:rich-text-body><p>inside</p></ac:rich-text-body></ac:structured-macro>`:                             "Note\ninside",
		`<ac:task-list><ac:task><ac:task-id>7</ac:task-id><ac:task-status>incomplete</ac:task-status><ac:task-body>do <time datetime="2026-01-02"/></ac:task-body></ac:task></ac:task-list>`:           "do 2026-01-02",
		``: "",
	} {
		if got, ok := plainText(in); !ok || got != want {
			t.Errorf("%s\n got %q\nwant %q", in, got, want)
		}
	}
}
