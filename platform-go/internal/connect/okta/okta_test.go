package okta

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/directory"
)

func find(r *directory.Roster, id string) directory.Group {
	i := slices.IndexFunc(r.Groups, func(g directory.Group) bool { return g.ID == id })
	if i < 0 {
		return directory.Group{}
	}
	return r.Groups[i]
}

func TestCompleteReading(t *testing.T) {
	f := newFake(t)
	for _, s := range []string{"STAGED", "PROVISIONED", "RECOVERY", "PASSWORD_EXPIRED", "LOCKED_OUT", "SUSPENDED", "DEPROVISIONED", "SOMETHING_NEW"} {
		f.status[s] = s
	}
	g := f.open(nil)
	if err := g.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	r := look1(t, g)
	same(t, "active", active(r), "ann", "bob", "cat")
	if len(r.People) != 10 { // all but the deactivated one
		t.Errorf("%d people", len(r.People))
	}
	for _, p := range r.People {
		if len(p.Mails) > 0 {
			t.Error("a private address was taken over")
		}
	}
	same(t, "dev", r.Members["dev"], "ann", "bob", "cat")
	if len(r.Members["all"]) != 10 || slices.Contains(f.asked, "/api/v1/groups/all/users") {
		t.Errorf("Everyone: %v", r.Members["all"])
	}
	// The group of the app has the name of another one. A rule for that name must not mean it.
	if find(r, "ops").Name != "Operations" || find(r, "ad").Name != "" || !strings.HasPrefix(find(r, "ad").About, "Operations") {
		t.Errorf("names: %+v", r.Groups)
	}
}

func TestNames(t *testing.T) {
	st := &state{groups: map[string]*group{"a": {name: "Twice", kind: "OKTA_GROUP"}, "b": {name: " twice", kind: "OKTA_GROUP"},
		"c": {name: "A", kind: "OKTA_GROUP"}, "d": {name: "Good", kind: "OKTA_GROUP"}, "e": {name: "good", kind: "APP_GROUP"}, "f": {name: "New", kind: "NEW_KIND"}}}
	if got := fmt.Sprint(st.names()); got != "map[d:Good]" {
		t.Errorf("names that rules may use: %s", got)
	}
}

func TestChanges(t *testing.T) {
	f := newFake(t)
	g := f.open(nil)
	first := look1(t, g)
	steps := []struct {
		name string
		do   func()
		want func(*directory.Roster) bool
	}{
		{"removed from a group", func() {
			delete(f.members["dev"], "bob")
			f.say("group.user_membership.remove", "User:bob", "UserGroup:dev")
		}, func(r *directory.Roster) bool { return slices.Equal(r.Members["dev"], []string{"ann", "cat"}) }},
		{"an event is not believed", func() { f.say("group.user_membership.remove", "User:ann", "UserGroup:dev") },
			func(r *directory.Roster) bool { return slices.Equal(r.Members["dev"], []string{"ann", "cat"}) }},
		{"suspended", func() { f.status["ann"] = "SUSPENDED"; f.say("user.lifecycle.suspend", "User:ann") },
			func(r *directory.Roster) bool { return slices.Equal(active(r), []string{"bob", "cat"}) }},
		{"deactivated", func() { f.status["cat"] = "DEPROVISIONED"; f.say("user.lifecycle.deactivate", "User:cat") },
			func(r *directory.Roster) bool {
				return len(r.People) == 2 && len(r.Members["ad"]) == 0 && !slices.Contains(r.Members["all"], "cat")
			}},
		{"back again, but not in the same groups", func() {
			f.status["cat"] = "ACTIVE"
			delete(f.members["dev"], "cat")
			f.say("user.lifecycle.activate", "User:cat")
		}, func(r *directory.Roster) bool {
			return slices.Equal(r.Members["ad"], []string{"cat"}) && slices.Equal(r.Members["dev"], []string{"ann"})
		}},
		{"deleted", func() { delete(f.status, "ann"); f.say("user.lifecycle.delete.completed", "User:ann") },
			func(r *directory.Roster) bool { return len(r.People) == 2 && len(r.Members["dev"]) == 0 }},
		{"a new group", func() {
			f.group("new", "OKTA_GROUP", "Fresh", "bob")
			f.say("group.lifecycle.create", "UserGroup:new")
		}, func(r *directory.Roster) bool { return find(r, "new").Name == "Fresh" && len(r.Members["new"]) == 1 }},
		{"a member of a group that nobody told of", func() {
			f.group("new2", "OKTA_GROUP", "New2", "bob", "cat")
			f.say("group.user_membership.add", "User:bob", "UserGroup:new2")
		}, func(r *directory.Roster) bool { return len(r.Members["new2"]) == 2 }},
		{"another name", func() {
			f.groups["new"]["profile"] = M{"name": "Newer"}
			f.say("group.profile.update", "UserGroup:new")
		}, func(r *directory.Roster) bool { return find(r, "new").Name == "Newer" }},
		{"a deleted group", func() {
			delete(f.groups, "ops")
			delete(f.members, "ops")
			f.say("group.lifecycle.delete", "UserGroup:ops")
		}, func(r *directory.Roster) bool { return find(r, "ops").ID == "" && r.Members["ops"] == nil }},
		{"an import without events", func() {
			delete(f.members["new2"], "cat")
			f.groups["new2"]["lastMembershipUpdated"], f.touched["new2"] = "2026-02-02T00:00:00.000Z", true
			f.status["bob"], f.moved["bob"] = "SUSPENDED", true
		}, func(r *directory.Roster) bool {
			return slices.Equal(r.Members["new2"], []string{"bob"}) && slices.Equal(active(r), []string{"cat"})
		}},
	}
	for _, s := range steps {
		f.do(s.do)
		if r := look1(t, g); !s.want(r) {
			t.Errorf("%s: %+v", s.name, r)
		}
	}
	// The caller compares later, so an answer that was given must stay as it was.
	same(t, "the first answer", first.Members["dev"], "ann", "bob", "cat")
	if a, b := look1(t, g), look1(t, g); a != b {
		t.Error("nothing changed, but the answer was made again")
	}
}

// Okta tells of a change before its lists show it.
func TestSecondLook(t *testing.T) {
	f := newFake(t)
	g := f.open(nil)
	g.later = 20 * time.Millisecond
	look1(t, g)
	f.do(func() { f.say("group.user_membership.remove", "User:bob", "UserGroup:dev") })
	same(t, "too early", look1(t, g).Members["dev"], "ann", "bob", "cat")
	f.do(func() { delete(f.members["dev"], "bob") })
	time.Sleep(30 * time.Millisecond)
	same(t, "second look", look1(t, g).Members["dev"], "ann", "cat")
	if len(g.queue) != 0 {
		t.Errorf("there is a third look: %v", g.queue)
	}
}

func TestManyLeaveOneGroup(t *testing.T) {
	f := newFake(t)
	g := f.open(nil)
	look1(t, g)
	f.do(func() {
		f.asked = nil
		for _, p := range []string{"ann", "bob", "cat"} {
			delete(f.members["dev"], p)
			f.say("group.user_membership.remove", "User:"+p, "UserGroup:dev")
		}
	})
	if r := look1(t, g); len(r.Members["dev"]) != 0 {
		t.Errorf("%v", r.Members["dev"])
	}
	if !slices.Contains(f.asked, "/api/v1/groups/dev/users") || slices.Contains(f.asked, "/api/v1/users/ann/groups") {
		t.Errorf("each person was read: %v", f.asked)
	}
}

// A complete reading beside the changes holds old answers. They must not bring a right back.
func TestCompareDoesNotUndoChanges(t *testing.T) {
	f := newFake(t)
	g := f.open(nil)
	look1(t, g)
	read, goOn := make(chan bool), make(chan bool)
	var once sync.Once
	f.do(func() {
		f.gate = func(path string) {
			if path == "/api/v1/groups/ops/users" { // dev was read before
				once.Do(func() { read <- true; <-goOn })
			}
		}
		f.members["ad"]["ann"] = true // missed: no event, no new time
	})
	g.next = time.Now()
	look1(t, g)
	<-read
	f.do(func() {
		delete(f.members["dev"], "bob")
		f.say("group.user_membership.remove", "User:bob", "UserGroup:dev")
		f.status["cat"], f.moved["cat"] = "SUSPENDED", true
	})
	same(t, "beside the reading", look1(t, g).Members["dev"], "ann", "cat")
	f.do(func() { f.moved = map[string]bool{} })
	close(goOn)
	for g.beside != nil {
		r := look1(t, g)
		same(t, "dev", r.Members["dev"], "ann", "cat")
		same(t, "active", active(r), "ann", "bob")
		time.Sleep(time.Millisecond)
	}
	same(t, "what was missed", look1(t, g).Members["ad"], "ann", "cat")
}

func TestLostPlace(t *testing.T) {
	f := newFake(t)
	g := f.open(nil)
	look1(t, g)
	f.do(func() { delete(f.members["dev"], "bob") })
	g.place = "/api/v1/logs?after=lost&sortOrder=ASCENDING"
	same(t, "read again", look1(t, g).Members["dev"], "ann", "cat")
}

// Whatever cannot be read must be an error, because what is missing counts as gone.
func TestNothingIsLeftOutInSilence(t *testing.T) {
	for path, body := range map[string]string{"/api/v1/users": "null", "/api/v1/groups/dev/users": "null", "/api/v1/groups": "[]",
		"/api/v1/groups/ops/users": `[{"status":"ACTIVE"}]`, "/api/v1/logs": "[]"} {
		f := newFake(t)
		f.body[path] = body
		if r, err := f.open(nil).Roster(context.Background()); err == nil || r != nil {
			t.Errorf("%s with %s was accepted", path, body)
		}
	}
	f := newFake(t)
	f.body["/api/v1/users"] = "[]"
	if _, err := f.open(nil).Roster(context.Background()); err == nil {
		t.Error("an empty organisation was accepted")
	}

	f = newFake(t)
	f.refuse["/api/v1/logs"] = 403
	g := f.open(nil)
	for _, err := range []error{g.Check(context.Background()), func() error { _, err := g.Roster(context.Background()); return err }()} {
		if err == nil || !strings.Contains(err.Error(), "okta.logs.read") || strings.Contains(err.Error(), "secret") {
			t.Errorf("no log: %v", err)
		}
	}

	f = newFake(t)
	f.refuse["/api/v1/groups/dev/users"] = 403
	r := look1(t, f.open(nil))
	if find(r, "dev").Hidden == "" || r.Members["dev"] != nil || len(r.Members["ops"]) != 1 {
		t.Errorf("hidden members: %+v", r)
	}

	f = newFake(t)
	f.refuse["/api/v1/groups/dev/users"] = 404 // but the group itself is there
	if _, err := f.open(nil).Roster(context.Background()); err == nil {
		t.Error("members that were not found count as none")
	}

	f = newFake(t)
	g = f.open(nil)
	look1(t, g)
	f.do(func() {
		f.refuse["/api/v1/users/bob/groups"] = 403
		f.say("group.user_membership.remove", "User:bob", "UserGroup:dev")
	})
	if _, err := g.Roster(context.Background()); err == nil {
		t.Error("an old answer was given although the change could not be read")
	}
	f.do(func() { clear(f.refuse); delete(f.members["dev"], "bob") })
	same(t, "the event is not forgotten", look1(t, g).Members["dev"], "ann", "cat")
}

func TestLinksStayAtHome(t *testing.T) {
	h := http.Header{"Link": {`<https://a.okta.com/api/v1/users?limit=2>; rel="self"`, `<https://evil.example/api/v1/users?after=x&limit=2>; rel="next"`}}
	if next, err := follow(h, "/api/v1/users?limit=2"); err != nil || next != "/api/v1/users?after=x&limit=2" {
		t.Errorf("%q %v", next, err) // the host is thrown away
	}
	h.Set("Link", `<https://a.okta.com/api/v1/other>; rel="next"`)
	if _, err := follow(h, "/api/v1/users"); err == nil {
		t.Error("another path was accepted")
	}
}

func TestSettings(t *testing.T) {
	for text, want := range map[string]string{"https://Acme.okta.com/": "https://acme.okta.com", "https://id.example.com": "https://id.example.com",
		"https://acme-admin.okta.com": "", "https://acme.okta.com/oauth2/default": "", "http://acme.okta.com": "", "https://10.0.0.1": "", "https://a:b@acme.okta.com": ""} {
		if got, err := orgURL(text); got != want || (err == nil) != (want != "") {
			t.Errorf("%s: %q %v", text, got, err)
		}
	}
	for _, s := range []connect.Settings{{}, {"url": "https://a.okta.com"}, {"url": "https://a.okta.com", "auth": "api token"}, {"url": "https://a.okta.com", "auth": "x"},
		{"url": "https://a.okta.com", "client_id": "c", "private_key": "no key"}} {
		if g, err := newSystem(s); err == nil || g != nil {
			t.Errorf("%v was accepted", s)
		}
	}
}
