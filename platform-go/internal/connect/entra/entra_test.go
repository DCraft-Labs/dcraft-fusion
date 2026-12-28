package entra

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit/apptest"
)

type M = apptest.M

// The answers follow https://learn.microsoft.com/en-us/graph/delta-query-groups.
func TestChangeFeed(t *testing.T) {
	apptest.Local(t)
	var base string
	gone, refused := false, false
	user := func(id string, on bool) M {
		return M{"id": id, "displayName": id, "mail": id + "@x.com", "userPrincipalName": id + "@x.com", "accountEnabled": on, "userType": "Member"}
	}
	type answer struct {
		value []M
		next  string
	}
	answers := map[string]answer{
		"/users/delta?":   {[]M{user("ann", true), user("bob", true), user("cat", true), {"id": "old", "@removed": M{"reason": "changed"}}}, "delta=u1"},
		"/users/delta?u1": {[]M{user("cat", false), {"id": "bob", "@removed": M{"reason": "deleted"}}}, "delta=u2"},
		"/users/delta?u2": {nil, "delta=u2"},
		// one group in two pages, each with other members
		"/groups/delta?": {[]M{{"id": "big", "displayName": "Big", "members@delta": []M{{"@odata.type": "#microsoft.graph.user", "id": "ann"}, {"id": "bob"}}},
			{"id": "top", "displayName": "Top", "members@delta": []M{{"@odata.type": "#microsoft.graph.group", "id": "big"}}}}, "skip=g0"},
		"/groups/delta?g0": {[]M{{"id": "big", "displayName": "Big", "members@delta": []M{{"id": "cat"}}},
			{"id": "secret", "displayName": "S", "visibility": "HiddenMembership"}}, "delta=g1"},
		"/groups/delta?g1": {[]M{{"id": "big", "displayName": "Big", "members@delta": []M{{"id": "ann", "@removed": M{"reason": "deleted"}}, {"id": "dan"}}}}, "delta=g2"},
		"/groups/delta?g2": {nil, "delta=g2"},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/token") {
			apptest.JSON(w, M{"access_token": "t", "expires_in": 3600})
			return
		}
		q := r.URL.Query()
		at := q.Get("$skiptoken") + q.Get("$deltatoken")
		if at == "" && r.URL.Path == "/groups/delta" && !strings.Contains(q.Get("$select"), "members") {
			t.Error("members were not asked for")
		}
		if gone && strings.HasPrefix(at, "g") {
			gone, refused = false, true
			w.WriteHeader(http.StatusGone)
			return
		}
		a := answers[r.URL.Path+"?"+at]
		kind, token, _ := strings.Cut(a.next, "=")
		link := map[string]string{"skip": "@odata.nextLink", "delta": "@odata.deltaLink"}[kind]
		apptest.JSON(w, M{"value": append([]M{}, a.value...), link: base + r.URL.Path + "?$" + map[string]string{"skip": "skiptoken", "delta": "deltatoken"}[kind] + "=" + token})
	}))
	defer server.Close()
	base = server.URL
	s, err := newSystem(connect.Settings{"tenant_id": "11111111-1111-1111-1111-111111111111", "client_id": "c", "client_secret": "s", "auth": "client secret"})
	if err != nil {
		t.Fatal(err)
	}
	s.t.Base, s.login.At = base, base
	look := func() (people string, big []string) {
		r, err := s.Roster(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range r.People {
			if p.Active {
				people += p.ID + " "
			}
		}
		if len(r.Groups) != 3 || r.Groups[1].Hidden == "" || !slices.Equal(r.Members["top"], []string{"big"}) {
			t.Errorf("groups: %+v %v", r.Groups, r.Members)
		}
		return people, r.Members["big"]
	}
	if people, big := look(); people != "ann bob cat " || !slices.Equal(big, []string{"ann", "bob", "cat"}) {
		t.Fatal(people, big)
	}
	// Ann left the group, Bob's account was deleted (the group does not tell), Cat may not sign in.
	if people, big := look(); people != "ann " || slices.Contains(big, "ann") || !slices.Contains(big, "dan") {
		t.Fatal(people, big)
	}
	gone = true // the place in the feed was thrown away: everything is read again
	if people, big := look(); !refused || people != "ann bob cat " || !slices.Equal(big, []string{"ann", "bob", "cat"}) {
		t.Fatal(people, big)
	}
	if err := s.t.Get(context.Background(), "https://evil.example/users", nil); err == nil {
		t.Error("the token would go to another host")
	}
}
