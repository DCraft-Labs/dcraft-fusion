package jira

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/appkit/apptest"
)

type M = apptest.M

// site answers like Jira Cloud, REST API v3.
type site struct {
	sync.Mutex
	issues map[string]M // by ID
	order  []string
	browse []M
	level  []M      // members of security level 70
	group  []string // members of the only group
	asked  []string
	hold   func(question string) func() // may keep a request waiting
}

func init() { perSecond, saveEvery = 5000, 0 }

// source reads the site, with short intervals.
func (s *site) source(t *testing.T, more connect.Settings) (*source, func()) {
	server := httptest.NewServer(s)
	set := connect.Settings{"url": server.URL, "email": "a@x.com", "api_token": "t"}
	for k, v := range more {
		set[k] = v
	}
	g, err := newSource(set)
	if err != nil {
		t.Fatal(err)
	}
	g.poll, g.people, g.least, g.census.each = 20*time.Millisecond, 30*time.Millisecond, 30*time.Millisecond, 0
	return g, server.Close
}

var within, without, single = regexp.MustCompile(`project in \(([^)]*)\)`), regexp.MustCompile(`project not in \(([^)]*)\)`), regexp.MustCompile(`project = (\d+)`)

// fits understands the queries that are used here.
func fits(i M, jql string) bool {
	project := i["fields"].(M)["project"].(M)["id"].(string)
	of := func(list string) bool { return slices.Contains(strings.Split(list, ","), project) }
	if m := within.FindStringSubmatch(jql); m != nil && !of(m[1]) {
		return false
	}
	if m := without.FindStringSubmatch(jql); m != nil && of(m[1]) {
		return false
	}
	if m := single.FindStringSubmatch(jql); m != nil && !of(m[1]) {
		return false
	}
	return !strings.Contains(jql, "updated >=") || i["fresh"] != nil
}

func one(id, project string, fields M) M {
	f := M{"project": M{"id": project, "key": "P" + project}, "summary": "s" + id, "updated": "2026-01-01T10:00:00.000+0100", "comment": M{"comments": []M{}, "total": 0}}
	for k, v := range fields {
		f[k] = v
	}
	return M{"id": id, "key": "P" + project + "-" + id, "fields": f}
}

func (s *site) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/rest/api/3/")
	var in struct {
		JQL            string
		IDs            []json.Number
		IssueIDsOrKeys []string
		NextPageToken  string
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	s.Lock()
	s.asked = append(s.asked, path+" "+in.JQL)
	if s.hold != nil {
		if wait := s.hold(path + " " + in.JQL); wait != nil {
			s.Unlock()
			wait()
			s.Lock()
		}
	}
	defer s.Unlock()
	list := func(v ...M) { apptest.JSON(w, M{"values": append([]M{}, v...), "isLast": true, "total": len(v)}) }
	switch {
	case path == "myself":
		apptest.JSON(w, M{"accountId": "me"})
	case path == "mypermissions":
		apptest.JSON(w, M{"permissions": M{"ADMINISTER": M{"havePermission": true}}})
	case path == "project/search":
		list(M{"id": "1", "key": "P1", "style": "classic", "lead": M{"accountId": "ann"}}, M{"id": "2", "key": "P2", "style": "next-gen"})
	case path == "project/1/permissionscheme": // without its permissions, because nothing is expanded
		apptest.JSON(w, M{"id": 500})
	case path == "permissionscheme/500" || path == "project/2/permissionscheme":
		grants := []M{}
		for _, h := range s.browse {
			grants = append(grants, M{"permission": "BROWSE_PROJECTS", "holder": h})
		}
		apptest.JSON(w, M{"id": 500 + len(path), "permissions": append(grants, M{"permission": "ADD_COMMENTS", "holder": M{"type": "anyone"}})})
	case strings.HasSuffix(path, "/role"):
		apptest.JSON(w, M{"Devs": "https://x/rest/api/3/project/1/role/10"})
	case strings.HasSuffix(path, "/role/10"):
		apptest.JSON(w, M{"actors": []M{{"actorUser": M{"accountId": "bob"}}}})
	case path == "project/1/issuesecuritylevelscheme":
		apptest.JSON(w, M{"id": 7})
	case path == "issuesecurityschemes/7/members":
		members := []M{}
		for _, h := range s.level {
			members = append(members, M{"issueSecurityLevelId": "70", "holder": h})
		}
		list(members...)
	case path == "users/search":
		people := []M{}
		if r.URL.Query().Get("startAt") == "0" {
			for _, u := range []string{"ann", "bob", "cat", "nolicence"} {
				people = append(people, M{"accountId": u, "accountType": "atlassian", "active": true, "emailAddress": u + "@x.com"})
			}
			people = append(people, M{"accountId": "customer", "accountType": "customer", "active": true, "emailAddress": "customer@x.com"})
		}
		apptest.JSON(w, people)
	case path == "group/bulk":
		list(M{"groupId": "g", "name": "users"})
	case path == "group/member":
		people := []M{}
		for _, u := range s.group {
			people = append(people, M{"accountId": u})
		}
		list(people...)
	case path == "applicationrole":
		apptest.JSON(w, []M{{"key": "jira-software", "groupDetails": []M{{"groupId": "g"}}}})
	case path == "search/jql": // one issue on each page
		var hits []M
		for _, id := range s.order {
			i := s.issues[id]
			if i == nil || !fits(i, in.JQL) {
				continue
			}
			hits = append(hits, i)
		}
		at := len(in.NextPageToken)
		out := M{"issues": []M{}, "isLast": at+1 >= len(hits)}
		if at < len(hits) {
			out["issues"] = hits[at : at+1]
		}
		if at+1 < len(hits) {
			out["nextPageToken"] = strings.Repeat("x", at+1)
		}
		apptest.JSON(w, out)
	case path == "issue/bulkfetch":
		found := []M{}
		for _, id := range in.IssueIDsOrKeys {
			if i := s.issues[id]; i != nil && i["shy"] == nil { // shy: an issue that this call leaves out
				found = append(found, i)
			}
		}
		apptest.JSON(w, M{"issues": found, "issueErrors": []M{}})
	case path == "comment/list":
		found := []M{}
		for _, i := range s.issues {
			for _, c := range i["fields"].(M)["comment"].(M)["comments"].([]M) {
				for _, id := range in.IDs {
					if id.String() == c["id"] {
						found = append(found, M{"id": c["id"], "self": "https://x/rest/api/3/issue/" + i["id"].(string) + "/comment/" + id.String()})
					}
				}
			}
		}
		apptest.JSON(w, M{"values": found, "total": len(found)})
	case strings.HasSuffix(path, "/comment") && s.issues[strings.TrimSuffix(path[6:], "/comment")] != nil:
		apptest.JSON(w, s.issues[strings.TrimSuffix(path[6:], "/comment")]["fields"].(M)["comment"])
	case strings.HasPrefix(path, "issue/") && s.issues[path[6:]] != nil:
		apptest.JSON(w, s.issues[path[6:]])
	default:
		w.WriteHeader(404)
	}
}

func TestRightsAndDeletes(t *testing.T) {
	apptest.Local(t)
	note := func(id string, see M) M {
		return M{"id": id, "body": M{"type": "doc", "content": []M{{"type": "text", "text": "hi"}}}, "visibility": see}
	}
	notes := func(list ...M) M { return M{"comments": list, "total": len(list)} }
	s := &site{order: []string{"100", "101", "102", "103", "104"}, group: []string{"ann", "bob", "cat"},
		level: []M{{"type": "projectRole", "value": "10"}, {"type": "reporter"}}, browse: []M{{"type": "applicationRole"}, {"type": "sd.customer.portal.only"}}, issues: map[string]M{
			"100": one("100", "1", M{"comment": notes(note("900", nil), note("901", M{"type": "role", "value": "Devs", "identifier": "Devs"}), note("902", M{"type": "role", "value": "Unheard"}))}),
			"101": one("101", "1", M{"security": M{"id": "70", "name": "Secret"}, "reporter": M{"accountId": "cat"}, "comment": notes(note("903", M{"type": "group", "identifier": "g"}))}),
			"102": one("102", "1", M{"security": M{"id": "71", "name": "Unknown level"}}),
			"103": one("103", "2", M{"issuerestriction": M{"issuerestrictions": M{}}}),
			"104": one("104", "2", nil), // does not say whether it is limited
		}}
	g, end := s.source(t, nil)
	defer end()
	f := apptest.New(t, schema, "issues", "comments", "access", "principals")
	read := func(ctx context.Context) error { return g.read(ctx, f) }
	f.Run(read, func() bool { return f.Tables()[0].Loaded && f.Len("issues") == 5 && f.Len("comments") == 4 })
	who := func(table, id string) string {
		var out []string
		for _, u := range []string{"ann", "bob", "cat", "nolicence", "customer"} {
			if f.Sees(u+"@x.com", table, id) {
				out = append(out, u)
			}
		}
		return strings.Join(out, " ")
	}
	for _, c := range []struct{ table, id, want string }{{"issues", "100", "ann bob cat"}, {"issues", "101", "bob cat"}, {"issues", "102", ""},
		{"issues", "103", "ann bob cat"}, {"issues", "104", ""}, {"comments", "900", "ann bob cat"}, {"comments", "901", "bob"}, {"comments", "902", ""}, {"comments", "903", ""}} {
		if got := who(c.table, c.id); got != c.want {
			t.Errorf("%s %s: seen by %q, not %q\n%v", c.table, c.id, got, c.want, f.Row("access", c.table, c.id))
		}
	}
	if f.Row("access", "issues", "102")["state"] != appkit.Unknown || f.Row("issues", "100")["updated"] != "2026-01-01T09:00:00Z" || f.Row("comments", "900")["body"] != "hi" {
		t.Error(f.Dump())
	}

	s.Lock()
	delete(s.issues, "103")
	s.order = []string{"100", "102", "104"} // the index misses 101, which still exists
	s.issues["101"]["shy"] = true
	s.issues["100"]["fields"].(M)["comment"] = notes(note("900", nil))
	s.issues["104"]["fields"].(M)["project"] = M{"id": "3", "key": "OTHER"} // moved to a project that is not copied
	s.browse = []M{{"type": "reporter"}, {"type": "projectLead"}}
	s.Unlock()
	f.Run(read, func() bool {
		return f.Row("issues", "103") == nil && f.Row("access", "issues", "103") == nil && f.Row("issues", "104") == nil && f.Row("comments", "901") == nil &&
			f.Row("access", "comments", "901") == nil && who("issues", "100") == "ann"
	})
	if f.Row("issues", "101") == nil {
		t.Error("an issue was deleted only because the search did not list it")
	}
}

func TestHoldersOfOneIssue(t *testing.T) {
	g := &source{site: "x"}
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	i := issue{Fields: map[string]json.RawMessage{"reporter": raw(`{"accountId":"r"}`), "assignee": raw(`null`), "customfield_1": raw(`[{"accountId":"u"}]`), "customfield_2": raw(`{"groupId":"g"}`)}}
	p := &project{ID: "1", rules: rules{browse: []holder{{Type: "reporter"}, {Type: "assignee"}, {Type: "userCustomField", Value: "customfield_1"},
		{Type: "groupCustomField", Value: "customfield_2"}, {Type: "something new"}}, scheme: "5"}}
	for plain, want := range map[bool]string{
		false: "jira/x/browse/1 jira/x/user/r/as/reporter@scheme/5 jira/x/user/u/as/customfield_1@scheme/5 jira/x/group/g/as/customfield_2@scheme/5",
		true:  "jira/x/browse/1 jira/x/user/r/licensed jira/x/user/u/licensed jira/x/group/g/licensed"} {
		p.plain = plain
		got := g.access(p, i)
		if strings.Join(got.Readers, " ") != want || got.State != appkit.Partly {
			t.Errorf("%+v", got)
		}
		// Who matches these entries: the people of the holders that the scheme has now, with a product.
		d := &directory{groups: []group{{GroupID: "all"}, {GroupID: "g"}}, in: map[string][]string{"all": {"r", "u", "m"}, "g": {"m", "free"}}, apps: map[string][]string{"jira": {"all"}}}
		for _, u := range []string{"r", "u", "m", "free", "other"} {
			d.users = append(d.users, user{AccountID: u, AccountType: "atlassian", Active: true, EmailAddress: u})
		}
		who := func(readers []string) (out []string) {
			for _, one := range g.principals(d, map[string]*project{"1": p}) {
				if one.Kind == "person" && slices.ContainsFunc(one.Matches, func(m string) bool { return slices.Contains(readers, m) }) {
					out = append(out, one.Email)
				}
			}
			return out
		}
		if seen := fmt.Sprint(who(got.Readers)); seen != "[r u m]" {
			t.Errorf("plain %v: seen by %s", plain, seen)
		}
		if !plain {
			old := p.browse
			p.browse = old[1:]
			if seen := fmt.Sprint(who(got.Readers)); seen != "[u m]" {
				t.Errorf("without the reporter in the scheme: seen by %s", seen)
			}
			p.browse = old
		}
	}
}
