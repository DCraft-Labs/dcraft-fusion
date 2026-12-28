package confluence

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/appkit/apptest"
)

func TestInheritedRights(t *testing.T) {
	w := newWiki(t)
	w.put("page", "10", "")
	w.put("page", "11", "10", "group:devs")
	w.put("page", "12", "11", "group:ops")
	w.put("page", "13", "12")
	w.put("attachment", "att13", "13")
	w.put("folder", "20", "10", "user:cat")
	w.put("page", "21", "20")
	w.put("page", "22", "21", "user:ann", "user:bob")
	w.put("blogpost", "30", "", "user:eve") // may not see the space
	w.people["eve"] = M{"accountId": "eve", "accountType": "atlassian", "accountStatus": "active", "email": "eve@x.com"}
	w.groups["other"] = []string{"eve"}
	w.uses = append(w.uses, "other")
	read, f, _ := w.start(t)
	f.Run(read, then(
		sees(f, "10=ann bob cat", "11=ann bob", "12=bob", "13=bob", "att13=bob", "21=cat", "22=", "30="),
		do(w.edit(func() { w.groups["devs"] = []string{"ann"} })), // bob left the group
		sees(f, "10=ann bob cat", "11=ann", "12=", "13=", "att13="),
		do(w.edit(func() { w.docs["10"].only = []string{"user:cat"} })), // the version stays
		sees(f, "10=cat", "11=", "13=", "att13=", "21=cat"),
		do(w.edit(func() { w.docs["10"].only, w.docs["20"].only = nil, []string{"group:devs"} })), // a folder is not in the search
		sees(f, "10=ann bob cat", "11=ann", "21=ann", "22=ann"),
		do(w.edit(func() { w.docs["21"].parent, w.docs["21"].up = "12", "page" })), // moved
		sees(f, "21=", "22="),
		do(w.edit(func() { w.docs["12"].only = nil })),
		sees(f, "13=ann", "att13=ann", "21=ann", "22=ann"),
		do(w.edit(func() { w.perms["1"] = []M{{"type": "user", "id": "cat"}} })), // the space
		sees(f, "10=cat", "11=", "22=", "att13="),
	))
}

func TestUnclearIsNobody(t *testing.T) {
	w := newWiki(t)
	w.put("page", "10", "")
	w.put("page", "11", "10").shut = true
	w.put("page", "12", "11")
	w.put("page", "13", "10").only = []string{} // restricted, and the list is empty
	w.put("page", "14", "13")
	w.put("page", "15", "99") // below something that we may not open
	w.put("embed", "16", "10")
	w.put("page", "17", "16")
	w.spaces["2"] = "current" // without the right to read its permissions
	w.put("page", "50", "").space = "2"
	read, f, _ := w.start(t)
	f.Run(read, then(
		sees(f, "10=ann bob cat", "11=", "12=", "13=", "14=", "15=", "17=", "50="),
		func() bool { return f.Row("access", "files", "15")["state"] == appkit.Unknown },
		do(w.edit(func() { w.docs["11"].shut = false; w.docs["13"].only = nil })),
		sees(f, "11=ann bob cat", "12=ann bob cat", "14=ann bob cat"),
		do(w.edit(func() { w.docs["10"].mute, w.docs["10"].only = true, []string{} })), // only the slow way shows it
		sees(f, "10=", "11=", "14="),
	))
}

func TestSpaceRoles(t *testing.T) {
	w := newWiki(t)
	w.put("page", "10", "")
	w.put("page", "11", "10", "group:devs")
	guest := M{"accountId": "dan", "accountType": "atlassian", "accountStatus": "active", "email": "dan@x.com", "isExternalCollaborator": true}
	w.people["dan"] = guest
	w.groups["guests"] = []string{"dan"}
	assign := func(kind, id, role string) M {
		return M{"principal": M{"principalType": kind, "principalId": id}, "roleId": role}
	}
	w.mode, w.perms["1"] = "ROLES", nil
	w.assigned["1"] = []M{assign("ACCESS_CLASS", "all-licensed-users", "viewer"), assign("GROUP", "guests", "blind")}
	read, f, _ := w.start(t)
	f.Run(read, then(
		sees(f, "10=ann bob cat", "11=ann bob"),
		do(w.edit(func() { w.assigned["1"] = []M{assign("GROUP", "guests", "viewer"), assign("USER", "cat", "viewer")} })),
		sees(f, "10=cat dan", "11="),
		do(w.edit(func() { w.assigned["1"] = []M{assign("ACCESS_CLASS", "anonymous-users", "viewer")} })),
		sees(f, "10=", "11="), // the site is closed to strangers
		do(w.edit(func() { w.public = true })),
		sees(f, "10=ann bob cat dan", "11=ann bob"),
		do(w.edit(func() { w.assigned["1"] = []M{assign("ACCESS_CLASS", "jsm-project-admins", "viewer")} })),
		sees(f, "10=", "11="),
		func() bool { return f.Row("access", "files", "10")["state"] == appkit.Partly },
		do(w.edit(func() { w.mode, w.perms["1"] = "ROLES_TRANSITION", []M{{"type": "user", "id": "ann"}} })), // both count
		sees(f, "10=ann", "11=ann"),
	))
}

func TestPeople(t *testing.T) {
	w := newWiki(t)
	w.put("page", "10", "")
	person := func(id string, more M) {
		w.people[id] = M{"accountId": id, "accountType": "atlassian", "accountStatus": "active", "email": id + "@x.com"}
		for k, v := range more {
			w.people[id][k] = v
		}
		w.groups["staff"] = append(w.groups["staff"], id)
	}
	person("dan", M{"accountStatus": "inactive"})
	person("eve", M{"accountType": "app"})
	person("shy", M{"email": ""})
	w.perms["1"] = append(w.perms["1"], M{"type": "user", "id": "zoe"}) // without the product
	w.people["zoe"] = M{"accountId": "zoe", "accountType": "atlassian", "accountStatus": "active", "email": "zoe@x.com"}
	read, f, site := w.start(t)
	f.Run(read, then(sees(f, "10=ann bob cat"),
		do(w.edit(func() { w.shut = []string{"Bob@x.com"}; w.people["cat"]["accountStatus"] = "closed" })),
		sees(f, "10=ann"),
	))
	if row := f.Row("principals", "confluence/"+site+"/user/shy"); row == nil || row["state"] != appkit.Partly {
		t.Errorf("a person with a hidden mail address: %v", row)
	}
	for _, id := range []string{"dan", "eve", "zoe", "bob"} {
		if f.Row("principals", "confluence/"+site+"/user/"+id) != nil {
			t.Errorf("%s should not be among the people", id)
		}
	}
}

func TestContentAndDeletes(t *testing.T) {
	w := newWiki(t)
	for _, id := range []string{"10", "11", "12", "13", "14"} {
		w.put("page", id, "")
	}
	w.spaces["2"], w.perms["2"] = "current", w.perms["1"]
	w.put("page", "60", "").space = "2"
	w.put("attachment", "att1", "10")
	w.put("attachment", "att2", "11").title = "a.png"
	w.docs["att2"].kind = "attachment"
	w.put("footer-comment", "80", "10").body = "<p>first</p>"
	w.put("footer-comment", "81", "80").body = "<p>answer</p>"
	read, f, site := w.start(t)
	has := func(id, part string) func() bool { return func() bool { return strings.Contains(text(f, id), part) } }
	gone := func(ids ...string) func() bool {
		return func() bool {
			for _, id := range ids {
				if f.Row("files", id) != nil || f.Row("access", "files", id) != nil {
					return false
				}
			}
			return true
		}
	}
	f.Run(read, then(has("10", "body 10\n\nComments:\nfirst\nanswer"), has("att1", "file of att1"), has("60", "body 60"), has("14", "body"),
		func() bool { return f.Row("files", "10")["web_url"] == "https://"+site+"/wiki/spaces/S/pages/10" },
		do(w.edit(func() { w.docs["10"].body, w.docs["10"].version = "<p>new</p>", 2; delete(w.docs, "81") })),
		has("10", "new\n\nComments:\nfirst"), func() bool { return !strings.Contains(text(f, "10"), "answer") },
		do(w.edit(func() {
			w.docs["11"].status, w.docs["12"].status = "trashed", "archived"
			delete(w.docs, "13")
			w.put("page", "15", "12") // below an archived page, whose restrictions still count
			w.docs["12"].only = []string{"user:ann"}
		})),
		gone("11", "att2", "12", "13"), sees(f, "15=ann"), has("15", "body 15"),
		do(w.edit(func() { w.docs["11"].status = "current" })), has("11", "body 11"), // restored
		do(w.edit(func() { w.docs["10"].space, w.docs["att1"].space = "2", "2" })), // moved
		func() bool {
			return f.Row("files", "10")["drive_id"] == "2" && f.Row("files", "att1")["drive_id"] == "2"
		}, has("10", "new"),
		do(w.edit(func() { delete(w.spaces, "2") })), gone("60", "10", "att1"), has("14", "body 14"),
	))
	w.with(func() {
		if w.leaked {
			t.Error("the login was sent to the store of files")
		}
	})
}

func TestRestart(t *testing.T) {
	w := newWiki(t)
	for _, id := range []string{"10", "11", "12", "13"} {
		w.put("page", id, "")
	}
	w.put("page", "14", "13")
	read, f, _ := w.start(t)
	filled := func() bool { return f.Len("files") == 5 && who(f, "14") == "ann bob cat" }
	f.Run(read, filled)
	// Once more without a change: nothing is read again.
	rows := func() (n int) {
		for _, op := range f.Ops() {
			if strings.HasPrefix(op, "files ") {
				n++
			}
		}
		return n
	}
	f.Run(read, func() bool { return strings.Count(strings.Join(f.Ops(), "\n"), "access UPDATE [files 10]") > 1 })
	before := rows()
	w.with(func() {
		delete(w.docs, "10")
		w.docs["11"].body, w.docs["11"].version = "<p>changed</p>", 2
		w.docs["13"].only = []string{"user:ann"}
		w.put("page", "16", "14")
		w.asked = map[string]int{}
	})
	f.Run(read, func() bool {
		return f.Row("files", "10") == nil && text(f, "11") == "changed" && who(f, "14") == "ann" && who(f, "16") == "ann" && text(f, "16") == "body 16"
	})
	if before > 10 {
		t.Errorf("a restart read content again: %d rows", before)
	}
	w.with(func() {
		if w.asked["api/v2/pages/12"] > 0 {
			t.Error("an unchanged page was read again after a restart")
		}
	})
}

// A login that stopped working must not look like an empty wiki.
func TestStranger(t *testing.T) {
	w := newWiki(t)
	w.put("page", "10", "")
	read, f, _ := w.start(t)
	f.Run(read, sees(f, "10=ann bob cat"))
	w.with(func() { w.stranger = true })
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if err := read(ctx); err == nil || !strings.Contains(err.Error(), "did not accept the login") {
		t.Errorf("a login that is not known: %v", err)
	}
	if f.Row("files", "10") == nil {
		t.Error("the page was deleted")
	}
}

// The log is only a faster way, so it is tried here without the others.
func TestAuditLog(t *testing.T) {
	w := newWiki(t)
	w.put("page", "10", "", "user:ann")
	w.put("page", "11", "10", "user:ann")
	apptest.Local(t)
	_, _, site := w.start(t)
	g, err := newSource(connect.Settings{"url": "http://" + site, "email": "me@x.com", "api_token": "token"})
	if err != nil {
		t.Fatal(err)
	}
	s := newStore(g)
	for _, id := range []string{"10", "11"} {
		s.nodes[id] = &node{id: id, kind: "page", space: "1", listed: true, lim: &limits{}}
	}
	if err := s.askLog(t.Context()); !appkit.Lasting(err) {
		t.Errorf("a closed log: %v", err)
	}
	w.with(func() {
		w.actions = []M{{"id": "content_restriction_added"}, {"id": "space_created"}}
		w.events = []M{{"id": "e1", "attributes": M{"context": []M{{"id": "ari:cloud:confluence::page/10"}}}}}
	})
	for range 2 {
		if err := s.askLog(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if s.nodes["10"].lim.who == nil || s.nodes["11"].lim.who != nil {
		t.Error("the page in the log should be read again, and only that one")
	}
	w.with(func() {
		if n := w.asked["api/v2/pages/10/restriction-state"]; n != 1 {
			t.Errorf("one event was followed %d times", n)
		}
	})
}

func TestServiceAccount(t *testing.T) {
	apptest.Local(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			if r.FormValue("grant_type") != "client_credentials" || r.FormValue("client_secret") != "b" || r.Header.Get("Authorization") != "" {
				w.WriteHeader(400)
				return
			}
			apptest.JSON(w, M{"access_token": "good", "expires_in": 3600})
			return
		}
		if r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(401)
			return
		}
		apptest.JSON(w, M{"type": "known", "accountId": "me"})
	}))
	defer srv.Close()
	g, err := newSource(connect.Settings{"url": srv.URL, "auth": "oauth", "client_id": "a", "client_secret": "b", "cloud_id": "11111111-1111-1111-1111-111111111111"})
	if err != nil {
		t.Fatal(err)
	}
	if g.base != "https://api.atlassian.com/ex/confluence/11111111-1111-1111-1111-111111111111" {
		t.Errorf("the address for requests is %s", g.base)
	}
	g.base, g.login = srv.URL, srv.URL+"/oauth/token"
	if err := g.signedIn(t.Context()); err != nil {
		t.Error(err)
	}
}

func TestCheckAndSettings(t *testing.T) {
	w := newWiki(t)
	w.put("page", "10", "")
	apptest.Local(t)
	_, _, site := w.start(t)
	good := connect.Settings{"url": "http://" + site, "email": "me@x.com", "api_token": "token", "requests_per_second": 30}
	g, err := newSource(good)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Check(t.Context()); err != nil {
		t.Error(err)
	}
	w.with(func() { w.docs["10"].shut = true })
	if err := g.Check(t.Context()); err == nil {
		t.Error("a login that may not read restrictions was accepted")
	}
	for name, s := range map[string]connect.Settings{
		"no address":  {"email": "a", "api_token": "b"},
		"inside":      {"url": "https://10.0.0.1", "email": "a", "api_token": "b"},
		"no token":    {"url": "https://x.atlassian.net", "email": "a"},
		"no cloud ID": {"url": "https://x.atlassian.net", "auth": "oauth", "client_id": "a", "client_secret": "b"},
		"odd cloud":   {"url": "https://x.atlassian.net", "auth": "oauth", "client_id": "a", "client_secret": "b", "cloud_id": "../../x"},
		"odd space":   {"url": "https://x.atlassian.net", "email": "a", "api_token": "b", "spaces": "A B?x"},
	} {
		if src, err := open(t.Context(), s); err == nil || src != nil {
			t.Errorf("%s: %v, %v", name, src, err)
		}
	}
}
