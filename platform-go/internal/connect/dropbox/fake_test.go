package dropbox

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit/apptest"
)

type M = apptest.M

func init() { perSecond = 10_000 }

// room is one space of the fake team.
type room struct {
	kind, name, owner, parent string
	inherit                   string
	users                     map[string]string // account to level
	groups                    map[string]string
	files                     map[string]M // by path
	log                       []M          // entries of the feed
	gone                      bool
}

// team plays the parts of the API of Dropbox that are used, as its official description has them.
type team struct {
	sync.Mutex
	t       *testing.T
	people  map[string]M // by team member ID
	rooms   map[string]*room
	shared  map[string][]M // users of a single file
	events  []M
	closed  map[string]string // team folder to status
	refuse  map[string]int    // route, or route and space, to status
	asked   map[string]int
	expired bool // cursors of listings are no longer known
}

func (b *team) do(change func()) {
	b.Lock()
	defer b.Unlock()
	change()
}

func (b *team) put(space, path, id string) {
	e := M{".tag": "file", "id": id, "name": path[strings.LastIndex(path, "/")+1:], "path_lower": path, "rev": "1", "size": 5,
		"server_modified": "2026-01-02T03:04:05Z", "client_modified": "2026-01-02T03:04:05Z", "has_explicit_shared_members": len(b.shared[id]) > 0}
	if b.rooms[space].owner == "" {
		e["sharing_info"] = M{"read_only": false, "parent_shared_folder_id": space, "modified_by": "a-ann"}
	}
	b.rooms[space].files[path] = e
	b.rooms[space].log = append(b.rooms[space].log, e)
}

func (b *team) cut(space, path string) {
	for p := range b.rooms[space].files {
		if p == path || strings.HasPrefix(p, path+"/") {
			delete(b.rooms[space].files, p)
		}
	}
	b.rooms[space].log = append(b.rooms[space].log, M{".tag": "deleted", "name": "x", "path_lower": path})
}

func (b *team) tell(kind string, assets ...M) {
	b.events = append(b.events, M{"timestamp": "2026-01-02T03:04:05Z", "event_type": M{".tag": kind, "description": "d"}, "assets": assets})
}

func asset(sort, space, path, id string) M {
	return M{".tag": sort, "file_id": id, "path": M{"namespace_relative": M{"ns_id": space, "relative_path": path, "is_shared_namespace": true}}}
}

func (b *team) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.Lock()
	defer b.Unlock()
	if r.URL.Path == "/token" {
		if r.FormValue("grant_type") != "refresh_token" || r.FormValue("refresh_token") != "r" || r.FormValue("client_id") != "k" || r.FormValue("client_secret") != "s" {
			b.t.Error("a wrong sign-in")
		}
		apptest.JSON(w, M{"access_token": "t", "expires_in": 14400})
		return
	}
	route := strings.TrimPrefix(r.URL.Path, "/2/")
	fail := func(status int, tag string) {
		w.WriteHeader(status)
		apptest.JSON(w, M{"error_summary": tag + "/..", "error": M{".tag": tag}})
	}
	if r.Header.Get("Authorization") != "Bearer t" {
		fail(401, "invalid_access_token")
		return
	}
	raw, _ := io.ReadAll(r.Body)
	if arg := r.Header.Get("Dropbox-API-Arg"); arg != "" {
		raw = []byte(arg)
	}
	var in map[string]any
	if json.Unmarshal(raw, &in) != nil {
		b.t.Errorf("%s: a question that is not JSON", route)
	}
	var root struct {
		Space string `json:"namespace_id"`
	}
	_ = json.Unmarshal([]byte(r.Header.Get("Dropbox-API-Path-Root")), &root)
	b.asked[route]++
	if status := b.refuse[route] + b.refuse[route+" "+root.Space]; status != 0 {
		fail(status, "path")
		return
	}
	user, admin := r.Header.Get("Dropbox-API-Select-User"), r.Header.Get("Dropbox-API-Select-Admin")
	if strings.HasPrefix(route, "team") {
		if user+admin != "" {
			b.t.Errorf("%s was asked in the name of a person", route)
		}
		b.team(w, route, in, fail)
		return
	}
	if admin != "" && admin != "m-ann" || admin+user == "" {
		b.t.Errorf("%s: in whose name?", route)
	}
	if user != "" && b.people[user]["status"].(M)[".tag"] != "active" {
		fail(401, "user_suspended")
		return
	}
	if strings.HasPrefix(route, "sharing/") {
		b.sharing(w, route, in, fail)
		return
	}
	at := b.rooms[root.Space]
	if at == nil || at.gone || at.owner != user {
		fail(422, "no_permission")
		return
	}
	switch route {
	case "files/list_folder", "files/list_folder/get_latest_cursor":
		if in["path"] != "" || in["recursive"] != true || in["include_mounted_folders"] != false || in["include_has_explicit_shared_members"] != true {
			b.t.Errorf("a wrong question: %v", in)
		}
		end := fmt.Sprintf("%s %d", root.Space, len(at.log))
		if strings.HasSuffix(route, "cursor") {
			apptest.JSON(w, M{"cursor": end})
			return
		}
		list := []M{}
		for _, f := range at.files {
			list = append(list, f)
		}
		apptest.JSON(w, M{"entries": list, "cursor": end, "has_more": len(list) > 1}) // what comes next is empty or newer
	case "files/list_folder/continue":
		var space string
		var from int
		_, _ = fmt.Sscan(in["cursor"].(string), &space, &from)
		if b.expired || space != root.Space {
			fail(409, "reset")
			return
		}
		end := min(from+1, len(at.log)) // one a page
		apptest.JSON(w, M{"entries": append([]M{}, at.log[from:end]...), "cursor": fmt.Sprintf("%s %d", space, end), "has_more": end < len(at.log)})
	case "files/get_metadata":
		for _, sp := range b.rooms { // an ID opens a file wherever it is now
			for _, f := range sp.files {
				if f["id"] == in["path"] {
					apptest.JSON(w, f)
					return
				}
			}
		}
		fail(409, "path")
	case "files/download":
		_, _ = w.Write([]byte("hello"))
	case "files/export":
		_, _ = w.Write([]byte("# " + in["export_format"].(string)))
	default:
		b.t.Errorf("an unknown route: %s", route)
	}
}

func (b *team) sharing(w http.ResponseWriter, route string, in map[string]any, fail func(int, string)) {
	id, _ := in["shared_folder_id"].(string)
	if at := b.rooms[id]; id != "" && (at == nil || at.gone) || b.refuse[route+" "+id] != 0 {
		fail(409, "access_error")
		return
	}
	switch route {
	case "sharing/get_folder_metadata":
		at := b.rooms[id]
		out := M{"name": at.name, "shared_folder_id": id, "folder_id": "id:f" + id, "access_inheritance": M{".tag": at.inherit}}
		if at.parent != "" {
			out["parent_shared_folder_id"] = at.parent
		}
		apptest.JSON(w, out)
	case "sharing/list_folder_members": // the groups come on a second page
		apptest.JSON(w, M{"users": people(b.rooms[id].users), "groups": []M{}, "invitees": []M{{"access_type": M{".tag": "editor"}, "user": M{"account_id": "a-cat"}}}, "cursor": id})
	case "sharing/list_folder_members/continue":
		groups := []M{}
		for g, level := range b.rooms[in["cursor"].(string)].groups {
			groups = append(groups, M{"access_type": M{".tag": level}, "group": M{"group_id": g, "same_team": g != "g-far"}})
		}
		apptest.JSON(w, M{"users": []M{}, "groups": groups, "invitees": []M{}})
	case "sharing/list_file_members":
		if in["include_inherited"] != false {
			b.t.Error("inherited members were asked for")
		}
		apptest.JSON(w, M{"users": append([]M{}, b.shared[in["file"].(string)]...), "groups": []M{}, "invitees": []M{}})
	default:
		b.t.Errorf("an unknown route: %s", route)
	}
}

func people(in map[string]string) []M {
	out := []M{}
	for account, level := range in {
		out = append(out, M{"access_type": M{".tag": level}, "user": M{"account_id": account, "same_team": true}})
	}
	return out
}

func (b *team) team(w http.ResponseWriter, route string, in map[string]any, fail func(int, string)) {
	switch route {
	case "team/token/get_authenticated_admin":
		apptest.JSON(w, M{"admin_profile": b.people["m-ann"]})
	case "team/members/list_v2", "team/members/list/continue_v2": // one a page
		var ids []string
		for id := range b.people {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		n := 0
		if in["cursor"] != nil {
			_, _ = fmt.Sscan(in["cursor"].(string), &n)
		}
		apptest.JSON(w, M{"members": []M{{"profile": b.people[ids[n]]}}, "cursor": fmt.Sprint(n + 1), "has_more": n+1 < len(ids)})
	case "team/groups/list":
		apptest.JSON(w, M{"groups": []M{{"group_id": "g-1", "group_name": "One"}}, "cursor": "c", "has_more": false})
	case "team/team_folder/list":
		list := []M{}
		for id, status := range b.closed {
			list = append(list, M{"team_folder_id": id, "status": M{".tag": status}})
		}
		apptest.JSON(w, M{"team_folders": list, "cursor": "c", "has_more": false})
	case "team/namespaces/list":
		list := []M{{"namespace_id": "root", "name": "Root", "namespace_type": M{".tag": "team_member_root"}, "team_member_id": "m-ann"}}
		for id, at := range b.rooms {
			if !at.gone {
				one := M{"namespace_id": id, "name": at.name, "namespace_type": M{".tag": at.kind}}
				if at.owner != "" {
					one["team_member_id"] = at.owner
				}
				list = append(list, one, one) // duplicates may occur
			}
		}
		apptest.JSON(w, M{"namespaces": list, "cursor": "c", "has_more": false})
	case "team_log/get_events", "team_log/get_events/continue":
		from := len(b.events)
		if in["cursor"] != nil {
			_, _ = fmt.Sscan(in["cursor"].(string), &from)
		} else if _, err := time.Parse(time.RFC3339, in["time"].(map[string]any)["start_time"].(string)); err != nil {
			b.t.Error(err)
		}
		end := min(from+1, len(b.events))
		apptest.JSON(w, M{"events": append([]M{}, b.events[from:end]...), "cursor": fmt.Sprint(end), "has_more": end < len(b.events)})
	default:
		b.t.Errorf("an unknown route: %s", route)
	}
}

// start plays a team. The team folder 1 has Ann, and a folder 2 in it that Bob and the group g-1
// with Cat were added to. Every member has a private folder. Dan is suspended.
func start(t *testing.T) (*team, func(connect.Settings) *source) {
	apptest.Local(t)
	b := &team{t: t, people: map[string]M{}, shared: map[string][]M{}, closed: map[string]string{"1": "active"}, refuse: map[string]int{}, asked: map[string]int{},
		rooms: map[string]*room{
			"1": {kind: "team_folder", name: "Work, all", inherit: "inherit", users: map[string]string{"a-ann": "owner"}},
			"2": {kind: "shared_folder", name: "Inner", inherit: "inherit", parent: "1", users: map[string]string{"a-bob": "viewer"}, groups: map[string]string{"g-1": "editor"}}}}
	for _, name := range []string{"ann", "bob", "cat", "dan"} {
		b.people["m-"+name] = M{"team_member_id": "m-" + name, "account_id": "a-" + name, "email": strings.ToUpper(name[:1]) + name[1:] + "@x.com", "email_verified": true, "status": M{".tag": "active"},
			"name": M{"display_name": name}, "groups": []string{}, "member_folder_id": "h-" + name, "root_folder_id": "root"}
		b.rooms["h-"+name] = &room{kind: "team_member_folder", name: name, owner: "m-" + name}
	}
	b.people["m-cat"]["groups"] = []string{"g-1"}
	b.people["m-dan"]["status"] = M{".tag": "suspended"}
	b.people["m-dan"]["groups"] = []string{"g-1"}
	for _, at := range b.rooms {
		at.files = map[string]M{}
	}
	b.put("1", "/a.txt", "id:a")
	b.put("2", "/deep/er/b.txt", "id:b")
	b.put("2", "/c.txt", "id:c")
	b.put("h-bob", "/p.txt", "id:p")
	web := httptest.NewServer(b)
	t.Cleanup(web.Close)
	return b, func(more connect.Settings) *source {
		set := connect.Settings{"app_key": "k", "app_secret": "s", "refresh_token": "r"}
		for k, v := range more {
			set[k] = v
		}
		s, err := newSource(set)
		if err != nil {
			t.Fatal(err)
		}
		s.api, s.content, s.login = web.URL+"/2/", web.URL+"/2/", web.URL+"/token"
		s.Poll, s.Reader.People = 20*time.Millisecond, 20*time.Millisecond
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
}
