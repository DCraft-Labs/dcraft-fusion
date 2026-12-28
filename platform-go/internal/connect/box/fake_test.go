package box

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit/apptest"
)

type M = apptest.M

func init() { perSecond = 10_000 }

type node struct {
	kind, name, parent, owner string
	trashed                   bool
	link                      M
}

// enterprise plays the parts of the API of Box that are used, as its reference describes them.
type enterprise struct {
	sync.Mutex
	t       *testing.T
	users   map[string]M // by ID
	groups  map[string][]string
	nodes   map[string]*node // by key, as in item_id
	collabs map[string][]M
	log     []M
	refuse  map[string]int // path to status
	asked   map[string]int // path to calls
	files   *httptest.Server
	old     string // a place in the stream that is refused
}

func (b *enterprise) do(change func()) {
	b.Lock()
	defer b.Unlock()
	change()
}

// tell adds an event. IDs are numbers in some events of Box and texts in others.
func (b *enterprise) tell(kind string, source, details any) {
	b.log = append(b.log, M{"event_id": fmt.Sprint("e", len(b.log)), "event_type": kind, "created_by": M{"type": "user", "id": "1"}, "source": source, "additional_details": details})
}

func aboutItem(kind, id, owner string) M {
	return M{"item_type": kind, "item_id": id, "item_name": "n", "owned_by": M{"type": "user", "id": owner}}
}

func (b *enterprise) up(k string) (out []string) {
	for n := b.nodes[k]; n != nil && n.parent != "0"; n = b.nodes[k] {
		k = "folder:" + n.parent
		out = append([]string{k}, out...)
	}
	return out
}

func (b *enterprise) opens(user, k string) bool {
	n := b.nodes[k]
	if n == nil || n.trashed {
		return false
	}
	may := n.owner == user
	for _, at := range append(b.up(k), k) {
		if b.nodes[at] == nil || b.nodes[at].trashed {
			return false
		}
		for _, c := range b.collabs[at] {
			for_, _ := c["accessible_by"].(M)
			may = may || for_["id"] == user && c["status"] == "accepted"
		}
	}
	return may
}

func (b *enterprise) show(k string) M {
	n := b.nodes[k]
	id := strings.TrimPrefix(k, "folder:")
	path := []M{{"type": "folder", "id": "0"}}
	for _, at := range b.up(k) {
		path = append(path, M{"type": "folder", "id": strings.TrimPrefix(at, "folder:")})
	}
	return M{"type": n.kind, "id": id, "name": n.name, "etag": "1", "size": 5, "owned_by": M{"id": n.owner, "login": "x@x.com"}, "parent": M{"id": n.parent},
		"path_collection": M{"total_count": len(path), "entries": path}, "item_status": "active", "has_collaborations": len(b.collabs[k]) > 0, "shared_link": n.link}
}

func (b *enterprise) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.Lock()
	defer b.Unlock()
	path := r.URL.Path
	b.asked[path]++
	if path == "/token" {
		if r.FormValue("grant_type") != "client_credentials" || r.FormValue("box_subject_type") != "enterprise" || r.FormValue("box_subject_id") != "77" {
			b.t.Error("a wrong sign-in")
		}
		apptest.JSON(w, M{"access_token": "t", "expires_in": 3600})
		return
	}
	if r.Header.Get("Authorization") != "Bearer t" {
		w.WriteHeader(401)
		return
	}
	as := r.Header.Get("As-User")
	if as == "9" {
		b.t.Error("the app named itself in As-User")
	}
	if as == "" {
		as = "9"
	}
	fail := func(status int, code string) {
		w.WriteHeader(status)
		apptest.JSON(w, M{"type": "error", "status": status, "code": code})
	}
	if u := b.users[as]; u == nil || u["status"] == "inactive" {
		fail(401, "unauthorized")
		return
	}
	if status := b.refuse[path]; status != 0 {
		fail(status, "access_denied_insufficient_permissions")
		return
	}
	part := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case path == "/events":
		b.events(w, r, fail)
	case path == "/users/me":
		apptest.JSON(w, b.users["9"])
	case path == "/users":
		var list []M
		for _, u := range b.users {
			list = append(list, u)
		}
		slices.SortFunc(list, func(x, y M) int { return strings.Compare(x["id"].(string), y["id"].(string)) })
		at, _ := strconv.Atoi(r.FormValue("marker")) // two pages
		out := M{"entries": list[at:min(at+2, len(list))]}
		if at+2 < len(list) {
			out["next_marker"] = strconv.Itoa(at + 2)
		}
		apptest.JSON(w, out)
	case part[0] == "users":
		if b.users[part[1]] == nil {
			fail(404, "not_found")
			return
		}
		apptest.JSON(w, b.users[part[1]])
	case path == "/groups":
		list := []M{}
		for id := range b.groups {
			list = append(list, M{"type": "group", "id": id, "name": "G" + id})
		}
		apptest.JSON(w, M{"total_count": len(list), "entries": list})
	case part[0] == "groups":
		at, _ := strconv.Atoi(r.FormValue("offset")) // one member a page
		all := b.groups[part[1]]
		out := []M{}
		if at < len(all) {
			out = append(out, M{"id": "m", "user": M{"type": "user", "id": all[at]}, "role": "member"})
		}
		apptest.JSON(w, M{"total_count": len(all), "entries": out})
	case path == "/folders/0":
		apptest.JSON(w, M{"type": "folder", "id": "0"})
	default:
		k := part[1]
		if part[0] == "folders" {
			k = "folder:" + k
		}
		if k != "folder:0" && !b.opens(as, k) {
			fail(404, "not_found")
			return
		}
		switch {
		case len(part) == 2:
			apptest.JSON(w, b.show(k))
		case part[2] == "collaborations":
			apptest.JSON(w, M{"entries": append([]M{}, b.collabs[k]...), "next_marker": nil})
		case part[2] == "content":
			http.Redirect(w, r, b.files.URL+"/content?sig=1", http.StatusFound)
		case part[2] == "items":
			list := []M{}
			for at, n := range b.nodes {
				if n.parent == part[1] && b.opens(as, at) {
					list = append(list, b.show(at))
				} else if part[1] == "0" && n.owner != as && b.opens(as, at) { // shared items lie in one's own folder too
					list = append(list, b.show(at))
				}
			}
			apptest.JSON(w, M{"entries": list, "next_marker": ""})
		}
	}
}

func (b *enterprise) events(w http.ResponseWriter, r *http.Request, fail func(int, string)) {
	if r.FormValue("stream_type") != "admin_logs_streaming" {
		b.t.Error("a wrong stream")
	}
	pos := r.FormValue("stream_position")
	if pos == "now" {
		apptest.JSON(w, M{"next_stream_position": len(b.log), "entries": []M{}})
		return
	}
	if strings.Contains(r.FormValue("event_type"), "BARRIER") || pos == b.old { // the reference does not list the barriers for this filter
		fail(400, "bad_request")
		return
	}
	at, err := strconv.Atoi(pos)
	if err != nil {
		b.t.Errorf("a wrong place: %q", pos)
	}
	end := min(at+2, len(b.log)) // two a page
	apptest.JSON(w, M{"next_stream_position": strconv.Itoa(end), "entries": append([]M{}, b.log[at:end]...)})
}

func invite(kind, id, role string) M {
	return M{"type": "collaboration", "role": role, "status": "accepted", "expires_at": nil, "accessible_by": M{"type": kind, "id": id}}
}

// start plays an enterprise: Ann owns folder 10 with folder 11 and file 100 in it, and file 101 at
// the top. Bob is invited to folder 10, the group 5 with Cat to folder 11. Bob owns file 200.
func start(t *testing.T) (*enterprise, func(connect.Settings) *source) {
	apptest.Local(t)
	b := &enterprise{t: t, users: map[string]M{}, groups: map[string][]string{"5": {"3", "4"}}, refuse: map[string]int{}, asked: map[string]int{},
		nodes: map[string]*node{
			"folder:10": {kind: "folder", name: "Ten", parent: "0", owner: "1"}, "folder:11": {kind: "folder", name: "Eleven", parent: "10", owner: "1"},
			"100": {kind: "file", name: "a.txt", parent: "11", owner: "1"}, "101": {kind: "file", name: "b.txt", parent: "0", owner: "1", link: M{"access": "company", "effective_access": "company", "effective_permission": "can_download"}},
			"200": {kind: "file", name: "c.txt", parent: "0", owner: "2"}},
		collabs: map[string][]M{"folder:10": {invite("user", "2", "viewer")}, "folder:11": {invite("group", "5", "editor")}}}
	for id, name := range map[string]string{"1": "ann", "2": "bob", "3": "cat", "4": "left", "9": "app"} {
		b.users[id] = M{"type": "user", "id": id, "name": name, "login": name + "@x.com", "status": "active"}
	}
	b.users["4"]["status"] = "inactive"
	b.files = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("As-User") != "" {
			t.Error("the login was sent to another host")
		}
		_, _ = w.Write([]byte("hello"))
	}))
	t.Cleanup(b.files.Close)
	web := httptest.NewServer(b)
	t.Cleanup(web.Close)
	return b, func(more connect.Settings) *source {
		set := connect.Settings{"client_id": "c", "client_secret": "s", "enterprise_id": "77"}
		for k, v := range more {
			set[k] = v
		}
		s, err := newSource(set)
		if err != nil {
			t.Fatal(err)
		}
		s.api, s.login, s.Poll, s.Reader.People = web.URL, web.URL+"/token", 20*time.Millisecond, 20*time.Millisecond
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
}
