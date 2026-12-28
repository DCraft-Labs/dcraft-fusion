package google_drive

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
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

// google answers like Drive API v3 and the Directory API.
type google struct {
	sync.Mutex
	files   map[string]M
	rights  map[string][]M
	refuse  map[string]int // status for the rights of a file
	changes []M
	expired bool
	gone    map[string]bool // people who were taken out of the inner group
}

func (g *google) change(f func()) { g.Lock(); defer g.Unlock(); f() }

func (g *google) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.Lock()
	defer g.Unlock()
	fail := func(status int, reason string) {
		w.WriteHeader(status)
		apptest.JSON(w, M{"error": M{"code": status, "errors": []M{{"reason": reason}}}})
	}
	path := r.URL.Path
	if path != "/token" && r.Header.Get("Authorization") != "Bearer t" {
		fail(401, "authError")
		return
	}
	id := strings.Split(strings.TrimPrefix(path, "/files/"), "/")[0]
	switch {
	case path == "/token":
		apptest.JSON(w, M{"access_token": "t", "expires_in": 3600})
	case path == "/drives":
		apptest.JSON(w, M{"drives": []M{{"id": "D", "name": "Team"}}})
	case path == "/changes/startPageToken":
		apptest.JSON(w, M{"startPageToken": "0"})
	case path == "/changes":
		from := int(r.URL.Query().Get("pageToken")[0] - '0')
		if g.expired && from == 0 {
			fail(410, "gone")
			return
		}
		apptest.JSON(w, M{"newStartPageToken": string(rune('0' + len(g.changes))), "changes": append([]M{}, g.changes[from:]...)})
	case path == "/files":
		parent, below := "", strings.Contains(r.URL.Query().Get("q"), " in parents")
		if below {
			parent = strings.Split(r.URL.Query().Get("q"), "'")[1]
		}
		list := []M{}
		for _, f := range g.files {
			if !below || f["parents"].([]string)[0] == parent {
				list = append(list, f)
			}
		}
		apptest.JSON(w, M{"files": list})
	case strings.HasSuffix(path, "/permissions"):
		if s := g.refuse[id]; s != 0 {
			fail(s, "insufficientFilePermissions")
			return
		}
		apptest.JSON(w, M{"permissions": append([]M{}, g.rights[id]...)})
	case strings.HasPrefix(path, "/files/"):
		if g.files[id] == nil {
			fail(404, "notFound")
		} else if r.URL.Query().Get("alt") == "media" {
			_, _ = w.Write([]byte("text of " + id))
		} else {
			apptest.JSON(w, g.files[id])
		}
	case path == "/users":
		apptest.JSON(w, M{"users": []M{{"id": "1", "primaryEmail": "Ann@x.com", "name": M{"fullName": "Ann"}}, {"id": "2", "primaryEmail": "bob@x.com"},
			{"id": "3", "primaryEmail": "gone@x.com", "suspended": true}}})
	case path == "/groups":
		apptest.JSON(w, M{"groups": []M{{"id": "in", "email": "inner@x.com"}, {"id": "out", "email": "outer@x.com"}}})
	case path == "/groups/in/members":
		list := []M{}
		for id, mail := range map[string]string{"1": "ann@x.com", "3": "gone@x.com"} {
			if !g.gone[id] {
				list = append(list, M{"id": id, "type": "USER", "email": mail})
			}
		}
		apptest.JSON(w, M{"members": list})
	case path == "/groups/out/members":
		apptest.JSON(w, M{"members": []M{{"id": "in", "type": "GROUP", "email": "inner@x.com"}}})
	default:
		fail(404, "notFound")
	}
}

func doc(id, parent string) M {
	return M{"id": id, "name": id + ".txt", "mimeType": "text/plain", "parents": []string{parent}, "driveId": "D", "size": "9", "version": "1", "modifiedTime": "2026-01-01T00:00:00Z"}
}

func key(t *testing.T) string {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(k)
	raw, _ := json.Marshal(M{"client_email": "s@x", "private_key_id": "1", "private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))})
	return string(raw)
}

func TestRightsAndDeletes(t *testing.T) {
	apptest.Local(t)
	user := func(mail string) M { return M{"type": "user", "role": "reader", "emailAddress": mail} }
	g := &google{refuse: map[string]int{"secret": 403}, files: map[string]M{
		"folder": {"id": "folder", "name": "folder", "mimeType": folderMIME, "parents": []string{"D"}, "driveId": "D"},
		"a":      doc("a", "folder"), "linked": doc("linked", "D"), "secret": doc("secret", "D"), "b": doc("b", "D")},
		rights: map[string][]M{"folder": {user("ann@x.com")}, "a": {{"type": "group", "role": "reader", "emailAddress": "outer@x.com"}},
			"linked": {{"type": "anyone", "role": "reader"}}, "b": {user("bob@x.com"), user("gone@x.com")}, "secret": {{"type": "anyone", "role": "reader", "allowFileDiscovery": true}}}}
	server := httptest.NewServer(g)
	defer server.Close()
	account := key(t)
	open := func() *source {
		s, err := newSource(connect.Settings{"service_account": account, "directory_admin": "admin@x.com"})
		if err != nil {
			t.Fatal(err)
		}
		s.drive, s.directory, s.token, s.Poll, s.Reader.People = server.URL, server.URL, server.URL+"/token", 20*time.Millisecond, 20*time.Millisecond
		return s
	}
	f := apptest.New(t, schema, "files", "access", "principals")
	read := func(ctx context.Context) error { return open().Reader.Read(ctx, f) }
	f.Run(read, func() bool { return f.Len("files") == 4 && f.Len("principals") > 0 && f.Tables()[0].Loaded })

	if got := f.Row("files", "a")["text"]; got != "text of a" {
		t.Errorf("text: %v", got)
	}
	for _, c := range []struct {
		mail, id string
		want     bool
	}{{"ann@x.com", "a", true}, {"bob@x.com", "a", false}, {"bob@x.com", "b", true}, {"ann@x.com", "b", false}, {"gone@x.com", "b", false},
		{"ann@x.com", "linked", false}, {"ann@x.com", "secret", false}, {"bob@x.com", "secret", false}} {
		if got := f.Sees(c.mail, "files", c.id); got != c.want {
			t.Errorf("%s sees %s: %v\n%v", c.mail, c.id, got, f.Row("access", "files", c.id))
		}
	}
	if f.Row("access", "files", "secret")["state"] != appkit.Unknown {
		t.Error("rights that cannot be read are not marked")
	}
	if at := strings.Join(f.Ops(), "\n"); strings.Index(at, "access") > strings.Index(at, "files") {
		t.Error("content came before the rights")
	}

	// Somebody leaves a group inside another group. No file changes, and no feed tells about it.
	g.change(func() { g.gone = map[string]bool{"1": true} })
	f.Run(read, func() bool { return !f.Sees("ann@x.com", "files", "a") })
	g.change(func() { g.gone = nil })

	// The feed names only the folder; what is in it inherits the change. A second file is removed.
	f.Run(read, func() bool {
		g.change(func() {
			if len(g.changes) == 0 {
				g.rights["folder"], g.rights["a"] = []M{user("bob@x.com")}, []M{user("bob@x.com")}
				delete(g.files, "b")
				g.changes = []M{{"changeType": "file", "fileId": "folder", "file": g.files["folder"]}, {"changeType": "file", "fileId": "b", "removed": true}}
			}
		})
		return f.Sees("bob@x.com", "files", "a") && !f.Sees("ann@x.com", "files", "a") && f.Row("files", "b") == nil && f.Row("access", "files", "b") == nil
	})

	// Somebody is taken out of the shared drive. The feed names no file.
	g.change(func() { g.rights["D"], g.rights["linked"] = []M{user("bob@x.com")}, []M{user("bob@x.com")} })
	stop := f.Start(read)
	f.Until(func() bool { return f.Sees("bob@x.com", "files", "linked") })
	time.Sleep(300 * time.Millisecond) // the comparison after the start
	g.change(func() { g.rights["D"], g.rights["linked"] = nil, nil })
	f.Until(func() bool { return !f.Sees("bob@x.com", "files", "linked") })
	stop()

	// Stopped for so long that the feed was cut: what is gone must still be found.
	g.change(func() { delete(g.files, "linked"); g.changes, g.expired = nil, true })
	f.Edit(func(raw string) string { return strings.ReplaceAll(raw, `"token":"2"`, `"token":"0"`) })
	f.Run(read, func() bool {
		return f.Row("files", "linked") == nil && f.Row("access", "files", "linked") == nil && f.Len("files") == 2
	})
}

// With more groups than fit into one reading, a changed number of members goes first and the others
// follow in turns, so that a swap of two people is found too.
func TestManyGroupsInTurns(t *testing.T) {
	apptest.Local(t)
	counts, asked := map[string]int{}, []string{}
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch part := strings.Split(r.URL.Path, "/"); {
		case r.URL.Path == "/token":
			apptest.JSON(w, M{"access_token": "t", "expires_in": 3600})
		case r.URL.Path == "/users":
			apptest.JSON(w, M{})
		case r.URL.Path == "/groups":
			list := []M{}
			for _, id := range []string{"a", "b", "c", "d", "e"} {
				list = append(list, M{"id": id, "email": id + "@x.com", "directMembersCount": string(rune('0' + counts[id]))})
			}
			apptest.JSON(w, M{"groups": list})
		default:
			asked = append(asked, part[2])
			apptest.JSON(w, M{})
		}
	}))
	defer server.Close()
	s, err := newSource(connect.Settings{"service_account": key(t), "directory_admin": "admin@x.com"})
	if err != nil {
		t.Fatal(err)
	}
	s.directory, s.token, s.perRound = server.URL, server.URL+"/token", 2
	round := func() string {
		mu.Lock()
		asked = nil
		mu.Unlock()
		if _, err := s.People(context.Background()); err != nil {
			t.Fatal(err)
		}
		slices.Sort(asked)
		return strings.Join(asked, "")
	}
	before := time.Now()
	if got := round(); got != "abcde" || s.PeopleSince().Before(before) {
		t.Fatalf("first: %s", got)
	}
	counts["e"] = 1
	seen := round()
	if !strings.Contains(seen, "e") || len(seen) != 2 {
		t.Errorf("a group with another number of members was not read at once: %s", seen)
	}
	if since := s.PeopleSince(); since.After(time.Now().Add(-time.Microsecond)) || since.Before(before) {
		t.Error("the reading looks newer than its oldest part")
	}
	seen += round() + round()
	for _, id := range []string{"a", "b", "c", "d"} {
		if !strings.Contains(seen, id) {
			t.Errorf("%s was never read again: %s", id, seen)
		}
	}
}

func TestRightsThatGiveNothing(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	got := access([]right{{Type: "user", EmailAddress: "a@x", View: "metadata"}, {Type: "user", EmailAddress: "b@x", ExpirationTime: &past},
		{Type: "user", EmailAddress: "c@x", Deleted: true}, {Type: "domain", Domain: "X.com"}, {Type: "alien"}}, time.Now())
	if len(got.Readers) != 1 || got.Readers[0] != "google/domain-link/x.com" || got.State != appkit.Partly {
		t.Fatalf("%+v", got)
	}
}
