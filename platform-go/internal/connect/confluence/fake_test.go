package confluence

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/appkit/apptest"
)

type M = apptest.M

// doc is anything in the tree of the wiki.
type doc struct {
	id, kind, space, parent, up string // up is the kind of the parent
	title, body, status         string
	version                     int
	only                        []string // "user:ann", "group:g". nil is open, empty is restricted for all
	shut                        bool     // its restrictions may not be read
	mute                        bool     // the search does not show its restrictions
}

// wiki answers like Confluence Cloud.
type wiki struct {
	sync.Mutex
	t        *testing.T
	docs     map[string]*doc
	spaces   map[string]string // ID to status
	perms    map[string][]M    // space to principals that may read
	assigned map[string][]M
	mode     string
	public   bool
	groups   map[string][]string
	uses     []string // groups with the product
	people   map[string]M
	shut     []string // mail addresses without access to the site
	stranger bool     // the login is not known any more
	actions  []M
	events   []M
	asked    map[string]int
	leaked   bool // the login reached the store of files
	files    *httptest.Server
}

func newWiki(t *testing.T) *wiki {
	w := &wiki{t: t, docs: map[string]*doc{}, spaces: map[string]string{"1": "current"}, asked: map[string]int{}, mode: "PRE_ROLES",
		perms: map[string][]M{"1": {{"type": "group", "id": "staff"}}}, assigned: map[string][]M{}, uses: []string{"staff"},
		groups: map[string][]string{"staff": {"ann", "bob", "cat"}, "devs": {"ann", "bob"}, "ops": {"bob", "cat"}}, people: map[string]M{}}
	for _, p := range []string{"ann", "bob", "cat"} {
		w.people[p] = M{"accountId": p, "accountType": "atlassian", "accountStatus": "active", "email": p + "@x.com", "displayName": p}
	}
	w.files = httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		w.with(func() { w.leaked = w.leaked || r.Header.Get("Authorization") != "" })
		_, _ = io.WriteString(out, "file of "+r.URL.Query().Get("id"))
	}))
	t.Cleanup(w.files.Close)
	return w
}

func (w *wiki) with(f func()) { w.Lock(); defer w.Unlock(); f() }

func (w *wiki) put(kind, id, parent string, only ...string) *doc {
	d := &doc{id: id, kind: kind, space: "1", parent: parent, up: "page", title: "t" + id, body: "<p>body " + id + "</p>", status: "current", version: 1}
	if up := w.docs[parent]; up != nil {
		d.up = up.kind
	}
	if len(only) > 0 {
		d.only = only
	}
	w.docs[id] = d
	return d
}

func (w *wiki) edit(f func()) func() { return func() { w.with(f) } }

func (w *wiki) show(d *doc, body bool) M {
	at := time.Date(2026, 1, 1, 0, 0, d.version, 0, time.UTC).Format("2006-01-02T15:04:05.000Z")
	m := M{"id": d.id, "status": d.status, "title": d.title, "spaceId": d.space, "createdAt": at, "parentId": nil,
		"version": M{"number": d.version, "createdAt": at, "authorId": "ann"}, "_links": M{"webui": "/spaces/S/pages/" + d.id}}
	if d.parent != "" {
		m["parentId"], m["parentType"] = d.parent, d.up
	}
	if body {
		m["body"] = M{"storage": M{"representation": "storage", "value": d.body}}
	}
	switch d.kind {
	case "attachment":
		m["pageId"], m["mediaType"], m["fileSize"], m["webuiLink"] = d.parent, "text/plain", 5, "/a/"+d.id
	case "footer-comment":
		if m["pageId"] = d.parent; d.up == d.kind {
			m["pageId"], m["parentCommentId"] = nil, d.parent
		}
	}
	return m
}

func (w *wiki) all(kind string, in func(*doc) bool) (out []*doc) {
	for _, d := range w.docs {
		if d.kind == kind && in(d) {
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b *doc) int { return strings.Compare(a.id, b.id) })
	return out
}

func (w *wiki) ServeHTTP(out http.ResponseWriter, r *http.Request) {
	w.Lock()
	defer w.Unlock()
	q, path := r.URL.Query(), strings.Trim(strings.TrimPrefix(r.URL.Path, "/wiki"), "/")
	parts := strings.Split(strings.TrimPrefix(strings.TrimPrefix(path, "api/v2/"), "rest/api/"), "/")
	at := func(i int) string {
		if i < len(parts) {
			return parts[i]
		}
		return ""
	}
	w.asked[path]++
	deny := func(status int) { out.WriteHeader(status) }
	pages := func(all []M) { // three on each page, and the address of the next has another path
		from, _ := strconv.Atoi(q.Get("cursor"))
		answer := M{"results": append([]M{}, all[min(from, len(all)):min(from+3, len(all))]...), "_links": M{}}
		if from+3 < len(all) {
			answer["_links"] = M{"next": "/elsewhere?cursor=" + strconv.Itoa(from+3)}
		}
		apptest.JSON(out, answer)
	}
	show := func(ds []*doc) (all []M) {
		if q.Get("sort") == "-modified-date" {
			slices.SortStableFunc(ds, func(a, b *doc) int { return b.version - a.version })
		}
		for _, d := range ds {
			all = append(all, w.show(d, q.Get("body-format") == "storage"))
		}
		return all
	}
	if _, pass, _ := r.BasicAuth(); pass != "token" {
		w.t.Errorf("a request without the login: %s", path)
	}
	kind := map[string]string{"pages": "page", "blogposts": "blogpost", "folders": "folder", "whiteboards": "whiteboard", "databases": "database",
		"embeds": "embed", "attachments": "attachment", "footer-comments": "footer-comment", "inline-comments": "inline-comment"}[at(0)]
	live := func(d *doc) bool { return d.status == "current" && !w.stranger && w.spaces[d.space] == "current" }
	switch d := w.docs[at(1)]; {
	case path == "rest/api/user/current":
		if w.stranger {
			apptest.JSON(out, M{"type": "anonymous"})
			return
		}
		apptest.JSON(out, M{"type": "known", "accountId": "me"})
	case path == "rest/api/user/anonymous":
		ops := []M{}
		if w.public {
			ops = append(ops, M{"operation": "use", "targetType": "application"})
		}
		apptest.JSON(out, M{"type": "anonymous", "operations": ops})
	case at(0) == "spaces" && len(parts) == 1:
		var all []M
		for _, id := range []string{"1", "2"} {
			if w.spaces[id] == "current" {
				all = append(all, M{"id": id, "key": "S" + id, "name": "Space " + id, "type": "global", "status": "current"})
			}
		}
		pages(all)
	case at(0) == "spaces" && len(parts) == 2:
		if w.spaces[at(1)] == "" {
			deny(404)
			return
		}
		apptest.JSON(out, M{"id": at(1), "key": "S" + at(1), "status": w.spaces[at(1)]})
	case at(0) == "spaces" && at(2) == "permissions":
		if w.perms[at(1)] == nil {
			deny(403)
			return
		}
		all := []M{{"principal": M{"type": "user", "id": "eve"}, "operation": M{"key": "create", "targetType": "page"}}}
		for _, p := range w.perms[at(1)] {
			all = append(all, M{"principal": p, "operation": M{"key": "read", "targetType": "space"}})
		}
		pages(all)
	case at(0) == "spaces" && at(2) == "role-assignments":
		pages(w.assigned[at(1)])
	case path == "api/v2/space-role-mode":
		apptest.JSON(out, M{"mode": w.mode})
	case path == "api/v2/space-roles":
		pages([]M{{"id": "viewer", "spacePermissions": []string{"read/space"}}, {"id": "blind", "spacePermissions": []string{"create/page"}}})
	case path == "rest/api/group":
		var all []M
		for id := range w.groups {
			if t := q.Get("accessType"); t == "" || t == "user" && slices.Contains(w.uses, id) {
				all = append(all, M{"id": id, "name": id})
			}
		}
		apptest.JSON(out, M{"results": append([]M{}, all...), "_links": M{}})
	case at(0) == "group" && at(2) == "membersByGroupId":
		all := []M{}
		for _, id := range w.groups[at(1)] {
			all = append(all, M{"accountId": id, "accountType": "atlassian"})
		}
		from, _ := strconv.Atoi(q.Get("start"))
		answer := M{"results": all[min(from, len(all)):min(from+2, len(all))], "_links": M{}}
		if from+2 < len(all) {
			answer["_links"] = M{"next": "x"}
		}
		apptest.JSON(out, answer)
	case path == "api/v2/users-bulk":
		var in struct{ AccountIDs []string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		all := []M{}
		for _, id := range in.AccountIDs {
			if w.people[id] != nil {
				all = append(all, w.people[id])
			}
		}
		apptest.JSON(out, M{"results": all})
	case path == "api/v2/user/access/check-access-by-email":
		apptest.JSON(out, M{"emailsWithoutAccess": w.shut})
	case path == "rest/api/content/search":
		all := []M{}
		for _, id := range strings.Split(strings.TrimSuffix(strings.TrimPrefix(q.Get("cql"), "id in ("), ")"), ",") {
			if d := w.docs[id]; d != nil && live(d) && !d.mute && d.kind != "folder" {
				who := map[string][]M{"user": {}, "group": {}}
				for _, one := range d.only {
					k, v, _ := strings.Cut(one, ":")
					who[k] = append(who[k], M{map[string]string{"user": "accountId", "group": "id"}[k]: v})
				}
				all = append(all, M{"id": id, "restrictions": M{"read": M{"restrictions": M{"user": M{"results": who["user"], "limit": 200}, "group": M{"results": who["group"], "limit": 200}}}}})
			}
		}
		apptest.JSON(out, M{"results": all})
	case at(0) == "content" && strings.HasSuffix(path, "/download"):
		http.Redirect(out, r, w.files.URL+"/?id="+at(4), http.StatusFound)
	case path == "_edge/tenant_info":
		apptest.JSON(out, M{"cloudId": "11111111-1111-1111-1111-111111111111"})
	case strings.HasSuffix(path, "/event-actions"):
		if w.actions == nil {
			deny(403)
			return
		}
		apptest.JSON(out, M{"data": w.actions})
	case strings.HasSuffix(path, "/events"):
		apptest.JSON(out, M{"data": w.events, "links": M{}})
	case kind != "" && len(parts) == 1:
		pages(show(w.all(kind, func(d *doc) bool {
			return live(d) && (q.Get("space-id") == "" || slices.Contains(strings.Split(q.Get("space-id"), ","), d.space)) &&
				(q.Get("id") == "" || slices.Contains(strings.Split(q.Get("id"), ","), d.id))
		})))
	case d == nil || d.kind != kind || w.stranger || w.spaces[d.space] != "current":
		deny(404)
	case len(parts) == 2:
		apptest.JSON(out, w.show(d, q.Get("body-format") == "storage"))
	case at(2) == "restriction-state":
		switch {
		case d.shut:
			deny(403)
		case d.only == nil:
			apptest.JSON(out, M{"state": "OPEN"})
		default:
			apptest.JSON(out, M{"state": "VIEW_RESTRICTED"})
		}
	case at(2) == "permissions":
		var all []M
		for _, one := range d.only {
			k, v, _ := strings.Cut(one, ":")
			all = append(all, M{"operation": "read", "principal": M{"principalType": k, "principalId": v}})
		}
		pages(all)
	case at(2) == "footer-comments" || at(2) == "children":
		pages(show(w.all("footer-comment", func(c *doc) bool { return live(c) && c.parent == d.id })))
	case at(2) == "inline-comments":
		pages(nil)
	default:
		w.t.Errorf("an unexpected request: %s", path)
		deny(400)
	}
}

// start returns a way to run the source against the wiki, and where its rows arrive.
func (w *wiki) start(t *testing.T, more ...any) (func(context.Context) error, *apptest.Feed, string) {
	apptest.Local(t)
	srv := httptest.NewServer(w)
	t.Cleanup(srv.Close)
	f := apptest.New(t, schema, "files", "access", "principals")
	settings := connect.Settings{"url": srv.URL, "email": "me@x.com", "api_token": "token"}
	for i := 0; i+1 < len(more); i += 2 {
		settings[more[i].(string)] = more[i+1]
	}
	return func(ctx context.Context) error {
		g, err := newSource(settings)
		if err != nil {
			return err
		}
		g.poll, g.people = 40*time.Millisecond, 40*time.Millisecond
		for _, c := range []**appkit.Client{&g.c, &g.log} { // not so slowly
			quick := appkit.NewClient("Confluence", 5000)
			quick.Sign = (*c).Sign
			*c = quick
		}
		defer g.Close()
		return g.read(ctx, f)
	}, f, strings.TrimPrefix(srv.URL, "http://")
}

// who lists the people who may see an item, like "ann bob".
func who(f *apptest.Feed, id string) string {
	var out []string
	for _, p := range []string{"ann", "bob", "cat", "dan", "eve"} {
		if f.Sees(p+"@x.com", "files", id) {
			out = append(out, p)
		}
	}
	return strings.Join(out, " ")
}

// sees waits until exactly these people see each item: "10=ann bob".
func sees(f *apptest.Feed, want ...string) func() bool {
	return func() bool {
		for _, one := range want {
			id, people, _ := strings.Cut(one, "=")
			if f.Row("access", "files", id) == nil || who(f, id) != people {
				return false
			}
		}
		return true
	}
}

// then runs a change once the first condition holds, and waits for the second.
func then(first func() bool, more ...func() bool) func() bool {
	steps, at := append([]func() bool{first}, more...), 0
	return func() bool {
		for at < len(steps) && steps[at]() {
			at++
		}
		return at == len(steps)
	}
}

func do(f func()) func() bool { return func() bool { f(); return true } }

func text(f *apptest.Feed, id string) string {
	row := f.Row("files", id)
	if row == nil {
		return "no row"
	}
	return fmt.Sprint(row["text"])
}
