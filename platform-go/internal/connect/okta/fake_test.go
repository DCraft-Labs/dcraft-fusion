package okta

import (
	"context"
	"fmt"
	"maps"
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
	"dcraft/platform/internal/connect/directory"
)

type M = apptest.M

// fake is an organisation in Okta. Its answers follow the OpenAPI file of Okta
// (github.com/okta/okta-management-openapi-spec) and the page about the System Log.
type fake struct {
	t   *testing.T
	url string

	mu      sync.Mutex
	status  map[string]string          // person to status
	groups  map[string]M               // id to the group
	members map[string]map[string]bool // group to people
	touched map[string]bool            // groups that the filter for changes returns
	moved   map[string]bool            // people, the same
	log     []M
	asked   []string                    // every path that was read
	refuse  map[string]int              // path to a status
	body    map[string]string           // path to an odd answer
	gate    func(path string)           // called before an answer, without the lock
	check   func(r *http.Request) error // the login
	extra   http.Handler                // the sign-in
}

func newFake(t *testing.T) *fake {
	apptest.Local(t)
	f := &fake{t: t, status: map[string]string{}, groups: map[string]M{}, members: map[string]map[string]bool{}, touched: map[string]bool{},
		moved: map[string]bool{}, refuse: map[string]int{}, body: map[string]string{}}
	s := httptest.NewServer(f)
	t.Cleanup(s.Close)
	f.url = s.URL
	for _, id := range []string{"ann", "bob", "cat"} {
		f.status[id] = "ACTIVE"
	}
	f.group("all", "BUILT_IN", "Everyone")
	f.group("dev", "OKTA_GROUP", "Developers", "ann", "bob", "cat")
	f.group("ops", "OKTA_GROUP", "Operations", "bob")
	f.group("ad", "APP_GROUP", "Operations", "cat")
	return f
}

func (f *fake) group(id, kind, name string, people ...string) {
	f.groups[id] = M{"id": id, "type": kind, "lastMembershipUpdated": "2026-01-01T00:00:00.000Z", "profile": M{"name": name, "description": "about " + id}}
	f.members[id] = map[string]bool{}
	for _, p := range people {
		f.members[id][p] = true
	}
}

// do changes the organisation.
func (f *fake) do(change func()) { f.mu.Lock(); change(); f.mu.Unlock() }

// say writes an event. Targets are written as "User:ann".
func (f *fake) say(kind string, targets ...string) {
	var list []M
	for _, t := range targets {
		kind, id, _ := strings.Cut(t, ":")
		list = append(list, M{"id": id, "type": kind})
	}
	f.log = append(f.log, M{"eventType": kind, "target": list})
}

func (f *fake) user(id string) M {
	return M{"id": id, "status": f.status[id], "profile": M{"firstName": id, "lastName": "X", "email": id + "@x.com", "login": id + "@x.com", "secondEmail": "private@y.com"}}
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/oauth2/v1/token" {
		f.extra.ServeHTTP(w, r)
		return
	}
	if f.gate != nil {
		f.gate(r.URL.Path)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	fail := func(status int, code string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"errorCode":%q,"errorSummary":"secret text"}`, code)
	}
	if err := f.check(r); err != nil {
		f.t.Error(err)
		fail(401, "E0000011")
		return
	}
	f.asked = append(f.asked, r.URL.Path)
	if s := f.refuse[r.URL.Path]; s != 0 {
		fail(s, "E0000006")
		return
	}
	if b := f.body[r.URL.Path]; b != "" {
		fmt.Fprint(w, b)
		return
	}
	q, parts := r.URL.Query(), strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/"), "/")
	var list []M
	add := func(ids []string, one func(string) M) {
		slices.Sort(ids)
		for _, id := range ids {
			list = append(list, one(id))
		}
	}
	switch {
	case parts[0] == "logs":
		f.logs(w, r)
		return
	case parts[0] == "users" && len(parts) == 1:
		ids := slices.Collect(maps.Keys(f.status))
		if q.Get("filter") != "" {
			ids = slices.Collect(maps.Keys(f.moved))
		} else {
			ids = slices.DeleteFunc(ids, func(id string) bool { return f.status[id] == "DEPROVISIONED" })
		}
		add(ids, f.user)
	case parts[0] == "users" && len(parts) == 2:
		if f.status[parts[1]] == "" {
			fail(404, "E0000007")
			return
		}
		apptest.JSON(w, f.user(parts[1]))
		return
	case parts[0] == "users" && parts[2] == "groups":
		if f.status[parts[1]] == "" {
			fail(404, "E0000007")
			return
		}
		ids := slices.Collect(maps.Keys(f.groups))
		ids = slices.DeleteFunc(ids, func(id string) bool { return id != "all" && !f.members[id][parts[1]] })
		add(ids, func(id string) M { return f.groups[id] })
	case parts[0] == "groups" && len(parts) == 1:
		filter := q.Get("filter")
		add(slices.Collect(maps.Keys(f.groups)), func(id string) M { return f.groups[id] })
		list = slices.DeleteFunc(list, func(g M) bool {
			return strings.Contains(filter, "BUILT_IN") && g["type"] != "BUILT_IN" || strings.Contains(filter, "lastMembershipUpdated") && !f.touched[g["id"].(string)]
		})
	case f.groups[parts[1]] == nil:
		fail(404, "E0000007")
		return
	case len(parts) == 2:
		apptest.JSON(w, f.groups[parts[1]])
		return
	default:
		add(slices.Collect(maps.Keys(f.members[parts[1]])), f.user)
	}
	// Pages of two, so that every list has several.
	from, _ := strconv.Atoi(q.Get("after"))
	if from+2 < len(list) {
		q.Set("after", strconv.Itoa(from+2))
		w.Header().Add("Link", fmt.Sprintf(`<%s%s>; rel="self"`, f.url, r.URL.RequestURI()))
		w.Header().Add("Link", fmt.Sprintf(`<%s%s?%s>; rel="next"`, f.url, r.URL.Path, q.Encode()))
		list = list[from : from+2]
	} else {
		list = list[min(from, len(list)):]
	}
	apptest.JSON(w, append([]M{}, list...))
}

func (f *fake) logs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Has("until") || q.Get("sortOrder") != "ASCENDING" || q.Has("since") == q.Has("after") {
		f.t.Errorf("this is not a polling request: %s", r.URL)
	}
	from, _ := strconv.Atoi(q.Get("after"))
	if from < 0 || q.Get("after") == "lost" {
		w.WriteHeader(400)
		return
	}
	q.Del("since")
	q.Set("after", strconv.Itoa(len(f.log)))
	w.Header().Add("Link", fmt.Sprintf(`<%s/api/v1/logs?%s>; rel="self", <%s/api/v1/logs?%s>; rel="next"`, f.url, r.URL.RawQuery, f.url, q.Encode()))
	apptest.JSON(w, append([]M{}, f.log[from:]...))
}

// open makes a system for the fake organisation.
func (f *fake) open(more connect.Settings) *system {
	f.t.Helper()
	s := connect.Settings{"url": f.url, "auth": "api token", "api_token": "tok"}
	maps.Copy(s, more)
	if f.check == nil {
		f.check = func(r *http.Request) error {
			if r.Header.Get("Authorization") != "SSWS tok" {
				return fmt.Errorf("the login is %q", r.Header.Get("Authorization"))
			}
			return nil
		}
	}
	g, err := newSystem(s)
	if err != nil {
		f.t.Fatal(err)
	}
	c := appkit.NewClient("Okta", 5000)
	c.Sign, c.Refused = g.api.c.Sign, g.api.c.Refused
	g.api.c = c
	f.t.Cleanup(func() { g.Close() })
	return g
}

func look1(t *testing.T, g *system) *directory.Roster {
	t.Helper()
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	r, err := g.Roster(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func active(r *directory.Roster) (out []string) {
	for _, p := range r.People {
		if p.Active {
			out = append(out, p.ID)
		}
	}
	return out
}

func same(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s: %v, want %v", what, got, want)
	}
}
