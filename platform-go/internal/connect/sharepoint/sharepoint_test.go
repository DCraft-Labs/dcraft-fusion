package sharepoint

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/appkit/apptest"
	"dcraft/platform/internal/connect/entra"
)

type M = apptest.M

const tenant = "11111111-1111-1111-1111-111111111111"

func id(who string) string { return "u" + who }

func TestAccess(t *testing.T) {
	past, none := time.Now().Add(-time.Hour), time.Time{}
	person := func(u string) *identities { return &identities{User: &identity{ID: id(u)}} }
	read := []string{"read"}
	scoped := func(scope string) *struct{ Scope string } { return &struct{ Scope string }{scope} }
	for name, c := range map[string]struct {
		in       permission
		resolves bool
		want     string
		state    string
	}{
		"person":                     {permission{Roles: read, GrantedToV2: person("ann"), ExpirationDateTime: &none}, true, "entra/user/uann", appkit.Known},
		"expired":                    {permission{Roles: read, GrantedToV2: person("ann"), ExpirationDateTime: &past}, true, "", appkit.Known},
		"link for all":               {permission{Roles: read, Link: scoped("anonymous")}, true, "link", appkit.Known},
		"link for company":           {permission{Roles: read, Link: scoped("organization")}, true, "entra/tenant-link/" + tenant, appkit.Known},
		"link for persons":           {permission{Roles: read, Link: scoped("users"), GrantedToList: []identities{*person("bob")}}, true, "entra/user/ubob", appkit.Known},
		"link of a new sort":         {permission{Roles: read, Link: scoped("galaxy")}, true, "", appkit.Partly},
		"odd role":                   {permission{Roles: []string{"sp.limited"}, GrantedToV2: person("ann")}, true, "", appkit.Partly},
		"site group":                 {permission{Roles: read, GrantedToV2: &identities{SiteGroup: &identity{ID: "5"}}}, true, "sharepoint/s/group/5", appkit.Known},
		"site group, no certificate": {permission{Roles: read, GrantedToV2: &identities{SiteGroup: &identity{ID: "5"}}}, false, "sharepoint/s/group/5", appkit.Partly},
		"owners only": {permission{Roles: read, GrantedToV2: &identities{Group: &identity{ID: "G"},
			SiteUser: &identity{LoginName: "c:0o.c|federateddirectoryclaimprovider|G_o"}}}, true, "entra/group-owners/g", appkit.Known},
		"unknown login": {permission{Roles: read, GrantedToV2: &identities{SiteUser: &identity{LoginName: "c:0-.w|s-1-5"}}}, true, "", appkit.Partly},
	} {
		got := access([]permission{c.in}, "S", tenant, c.resolves, time.Now())
		if strings.Join(got.Readers, ",") != c.want || got.State != c.state {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestPrincipals(t *testing.T) {
	yes, no := true, false
	list := principals(&entra.Tracker{Users: map[string]entra.User{"Ann": {ID: "Ann", UserPrincipalName: "Ann@x.com", UserType: "Member", AccountEnabled: &yes},
		"guest": {ID: "guest", UserPrincipalName: "g_y#EXT#@x.com", Mail: "g@y.com", UserType: "Guest", AccountEnabled: &yes},
		"left":  {ID: "left", UserPrincipalName: "left@x.com", UserType: "Member", AccountEnabled: &no}},
		Groups: map[string]*entra.Group{"G": {ID: "G", Members: map[string]bool{"inner": true, "guest": true}, Owners: map[string]bool{"Ann": true}},
			"inner":  {ID: "inner", Members: map[string]bool{"Ann": true, "left": true}},
			"secret": {ID: "secret", Visibility: "HiddenMembership"}}},
		[]siteMembers{{site{ID: "S"}, []restGroup{{ID: 5, Users: []struct{ LoginName string }{{"c:0o.c|federateddirectoryclaimprovider|g"}}},
			{ID: 6, Users: []struct{ LoginName string }{{"c:0o.c|federateddirectoryclaimprovider|g_o"}}},
			{ID: 7, Users: []struct{ LoginName string }{{"c:0-.f|rolemanager|spo-grid-all-users/" + tenant}}},
			{ID: 8, Users: []struct{ LoginName string }{{"i:0#.f|membership|ann@x.com"}}}}}})
	got := map[string]string{}
	for _, p := range list {
		if p.Kind == "person" {
			got[p.ID] = " " + strings.Join(p.Matches, " ") + " "
		}
	}
	if len(got) != 2 {
		t.Fatalf("people: %v", got)
	}
	for _, name := range []string{"sharepoint/s/group/5", "sharepoint/s/group/6", "sharepoint/s/group/7", "sharepoint/s/group/8", employees} {
		if !strings.Contains(got["entra/user/ann"], " "+name+" ") {
			t.Errorf("Ann is missing in %s", name)
		}
		if want := name == "sharepoint/s/group/5"; strings.Contains(got["entra/user/guest"], " "+name+" ") != want {
			t.Errorf("the guest in %s: not %v", name, want)
		}
	}
}

type graph struct {
	sync.Mutex
	t       *testing.T
	items   []M // of the next delta
	rights  map[string][]M
	turn    int
	expired bool
	silent  bool   // the feed tells nothing
	store   string // where the content is
}

func (g *graph) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.Lock()
	defer g.Unlock()
	base := "http://" + r.Host
	if !strings.HasSuffix(r.URL.Path, "/token") && r.Header.Get("Authorization") != "Bearer t" {
		w.WriteHeader(401)
		return
	}
	switch path := r.URL.Path; {
	case strings.HasSuffix(path, "/token"):
		apptest.JSON(w, M{"access_token": "t", "expires_in": 3600})
	case path == "/sites/getAllSites":
		apptest.JSON(w, M{"value": []M{{"id": "S", "webUrl": "https://x.sharepoint.com/s", "displayName": "Site"}, {"id": "P", "isPersonalSite": true}}})
	case path == "/sites/S/drives":
		apptest.JSON(w, M{"value": []M{{"id": "D", "name": "Docs"}}})
	case strings.HasSuffix(path, "/root/delta"):
		if !strings.Contains(r.Header.Get("Prefer"), "deltashowsharingchanges") {
			g.t.Error("changed rights were not asked for")
		}
		token := r.URL.Query().Get("token")
		if g.expired && token == "1" {
			w.WriteHeader(410)
			return
		}
		out := M{"@odata.deltaLink": base + "/drives/D/root/delta?token=1", "value": []M{}}
		if (token == "1") != (r.Header.Get("deltaExcludeParent") != "") {
			g.t.Error("the folders above a change are to be left out of a feed, and only there")
		}
		if token == "" {
			out["value"] = append([]M{{"id": "root", "root": M{}, "name": "root"}}, g.items...)
		} else if token == "1" && !g.silent {
			out["value"] = g.items
		}
		apptest.JSON(w, out)
	case path == "/drives/D/root":
		apptest.JSON(w, M{"id": "root", "root": M{}, "name": "root"})
	case path == "/drives/D/items/root/children":
		apptest.JSON(w, M{"value": g.items})
	case strings.HasSuffix(path, "/permissions"):
		apptest.JSON(w, M{"value": append([]M{}, g.rights[strings.Split(path, "/")[4]]...)})
	case strings.HasSuffix(path, "/content"):
		http.Redirect(w, r, g.store+"/file?sig=1", http.StatusFound)
	case path == "/users/delta":
		apptest.JSON(w, M{"@odata.deltaLink": base + "/users/delta?$deltatoken=1", "value": []M{{"id": "ann", "displayName": "Ann", "mail": "ann@x.com", "userPrincipalName": "ann@x.com", "accountEnabled": true, "userType": "Member"}}})
	case path == "/groups/delta":
		apptest.JSON(w, M{"@odata.deltaLink": base + "/groups/delta?$deltatoken=1", "value": []M{}})
	default:
		for _, it := range g.items {
			if strings.HasSuffix(path, "/items/"+it["id"].(string)) && it["deleted"] == nil {
				apptest.JSON(w, it)
				return
			}
		}
		w.WriteHeader(404)
	}
}

func TestDelta(t *testing.T) {
	apptest.Local(t)
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("the login went to the server with the content")
		}
		_, _ = w.Write([]byte("hello"))
	}))
	defer store.Close()
	file := func(id string) M {
		return M{"id": id, "name": id + ".txt", "file": M{"mimeType": "text/plain"}, "size": 5, "parentReference": M{"id": "root"}}
	}
	ann := []M{{"roles": []string{"read"}, "grantedToV2": M{"user": M{"id": "ann"}}}}
	g := &graph{t: t, store: store.URL, items: []M{file("a"), file("b"), file("c")}, rights: map[string][]M{"a": ann, "b": ann}}
	server := httptest.NewServer(g)
	defer server.Close()
	f := apptest.New(t, schema, "files", "access", "principals")
	read := func(ctx context.Context) error {
		s, err := newSource(connect.Settings{"tenant_id": tenant, "client_id": "c", "client_secret": "s", "auth": "client secret"})
		if err != nil {
			t.Fatal(err)
		}
		s.tracker.Base, s.login.At, s.Poll = server.URL, server.URL, 20*time.Millisecond
		return s.Reader.Read(ctx, f)
	}
	f.Run(read, func() bool { return f.Len("files") == 3 && f.Tables()[0].Loaded })
	if f.Row("files", "D/a")["text"] != "hello" || !f.Sees("ann@x.com", "files", "D/a") || f.Sees("ann@x.com", "files", "D/c") {
		t.Fatal(f.Dump())
	}
	f.Run(read, func() bool {
		g.Lock()
		g.rights["a"] = nil
		g.items = []M{file("a"), {"id": "b", "deleted": M{"state": "deleted"}}, file("c")}
		g.Unlock()
		return !f.Sees("ann@x.com", "files", "D/a") && f.Row("files", "D/b") == nil && f.Row("access", "files", "D/b") == nil
	})
	// Somebody gets a right on the whole library and loses it again. The feed does not tell.
	set := func(library []M) {
		g.Lock()
		defer g.Unlock()
		g.items, g.silent, g.rights["root"], g.rights["c"] = []M{file("a"), file("c")}, true, library, library
	}
	set(nil)
	stop := f.Start(read)
	time.Sleep(300 * time.Millisecond) // the comparison after the start
	set(ann)
	f.Until(func() bool { return f.Sees("ann@x.com", "files", "D/c") })
	set(nil)
	f.Until(func() bool { return !f.Sees("ann@x.com", "files", "D/c") })
	stop()

	g.Lock()
	g.items, g.expired = []M{file("a")}, true
	g.Unlock()
	f.Run(read, func() bool { return f.Len("files") == 1 && f.Row("access", "files", "D/c") == nil })
}
