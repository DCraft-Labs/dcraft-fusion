package hubspot

import (
	"context"
	"encoding/json"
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

const token = "canary-token-7f3a"

// fake follows HubSpot's documentation: 100 records per list page and batch read, 200 per search
// page, no search results beyond 10,000, a Bearer token, and 429 with a policy name.
type fake struct {
	t        *testing.T
	mu       sync.Mutex
	modified map[int]int64 // id to the time of its last change, in milliseconds
	name     map[int]string
	busy     int // answer this many requests with 429
}

func (f *fake) set(id int, name string, at int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.name[id], f.modified[id] = name, at
}

func (f *fake) record(id int) M {
	at := time.UnixMilli(f.modified[id]).UTC().Format(time.RFC3339Nano)
	return M{"id": strconv.Itoa(id), "createdAt": at, "updatedAt": at, "archived": false,
		"properties": M{"firstname": f.name[id], "lastmodifieddate": at, "hs_object_id": strconv.Itoa(id)}}
}

func (f *fake) ids() []int {
	var ids []int
	for id := range f.name {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+token {
		w.WriteHeader(401)
		apptest.JSON(w, M{"status": "error", "category": "INVALID_AUTHENTICATION"})
		return
	}
	if f.busy > 0 {
		f.busy--
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(429)
		apptest.JSON(w, M{"status": "error", "errorType": "RATE_LIMIT", "policyName": "SECONDLY"})
		return
	}
	refuse := func() { w.WriteHeader(400); apptest.JSON(w, M{"status": "error", "category": "VALIDATION_ERROR"}) }
	switch {
	case r.URL.Path == "/crm/v3/properties/contacts":
		apptest.JSON(w, M{"results": []M{{"name": "firstname", "type": "string"}, {"name": "lastmodifieddate", "type": "datetime"},
			{"name": "hs_object_id", "type": "number"}}})
	case r.URL.Path == "/crm/v3/objects/contacts":
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		after, _ := strconv.Atoi(r.URL.Query().Get("after"))
		if limit < 1 || limit > 100 {
			refuse()
			return
		}
		var out []M
		answer := M{}
		for _, id := range f.ids() {
			if id < after {
				continue
			}
			if len(out) == limit {
				answer["paging"] = M{"next": M{"after": strconv.Itoa(id)}}
				break
			}
			out = append(out, f.record(id))
		}
		answer["results"] = out
		apptest.JSON(w, answer)
	case r.URL.Path == "/crm/v3/objects/contacts/batch/read":
		var ask struct{ Inputs []struct{ ID string } }
		if json.NewDecoder(r.Body).Decode(&ask) != nil || len(ask.Inputs) > 100 {
			refuse()
			return
		}
		var out []M
		for _, in := range ask.Inputs {
			id, _ := strconv.Atoi(in.ID)
			if _, ok := f.name[id]; ok {
				out = append(out, f.record(id))
			}
		}
		apptest.JSON(w, M{"status": "COMPLETE", "results": out})
	case r.URL.Path == "/crm/v3/objects/contacts/search":
		var ask struct {
			FilterGroups []struct{ Filters []filter }
			Sorts        []struct{ PropertyName string }
			Limit        int
			After        string
		}
		if json.NewDecoder(r.Body).Decode(&ask) != nil || ask.Limit > 200 {
			refuse()
			return
		}
		after, _ := strconv.Atoi(ask.After)
		if after+ask.Limit > 10_000 {
			refuse()
			return
		}
		var found []int
		for _, id := range f.ids() {
			ok := true
			for _, c := range ask.FilterGroups[0].Filters {
				v, _ := strconv.ParseInt(c.Value, 10, 64)
				have := f.modified[id]
				if c.Property == "hs_object_id" {
					have = int64(id)
				}
				ok = ok && (c.Operator == "GTE" && have >= v || c.Operator == "GT" && have > v || c.Operator == "EQ" && have == v)
			}
			if ok {
				found = append(found, id)
			}
		}
		if ask.Sorts[0].PropertyName != "hs_object_id" {
			slices.SortStableFunc(found, func(a, b int) int { return int(f.modified[a] - f.modified[b]) })
		}
		var out []M
		for _, id := range found[min(after, len(found)):min(after+ask.Limit, len(found))] {
			out = append(out, f.record(id))
		}
		answer := M{"total": len(found), "results": out}
		if after+ask.Limit < len(found) {
			answer["paging"] = M{"next": M{"after": strconv.Itoa(after + ask.Limit)}}
		}
		apptest.JSON(w, answer)
	default:
		f.t.Errorf("not a HubSpot address: %s", r.URL.Path)
		w.WriteHeader(404)
	}
}

func start(t *testing.T, f *fake, secret string) *source {
	apptest.Local(t)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	old := base
	base = srv.URL
	t.Cleanup(func() { base = old })
	opened, err := open(context.Background(), connect.Settings{"access_token": secret, "objects": "contacts"})
	if err != nil {
		t.Fatal(err)
	}
	g := opened.(*source)
	// No pacing against a test server.
	sign, search := g.c.Sign, g.search.Sign
	g.c, g.search = appkit.NewClient("HubSpot", 100_000), appkit.NewClient("HubSpot search", 100_000)
	g.c.Sign, g.search.Sign = sign, search
	g.m.Poll, g.m.Compare = 10*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { g.Close() })
	return g
}

func newFake(t *testing.T, records int) *fake {
	f := &fake{t: t, modified: map[int]int64{}, name: map[int]string{}}
	for id := 1; id <= records; id++ {
		f.set(id, "a", time.Now().Add(-time.Hour).UnixMilli())
	}
	return f
}

func TestLoadChangesDeletesAndRestart(t *testing.T) {
	f := newFake(t, 250)
	f.busy = 1
	g := start(t, f, token)
	feed := apptest.New(t, schema, "contacts")
	read := func(ctx context.Context) error { return g.read(ctx, feed) }
	stop := feed.Start(read)
	feed.Until(func() bool { return feed.Len("contacts") == 250 })
	f.set(7, "changed", time.Now().UnixMilli())
	f.set(251, "new", time.Now().UnixMilli())
	feed.Until(func() bool { return feed.Row("contacts", "7")["firstname"] == "changed" && feed.Len("contacts") == 251 })
	f.mu.Lock()
	delete(f.name, 9)
	f.mu.Unlock()
	feed.Until(func() bool { return feed.Row("contacts", "9") == nil })
	stop()
	if n := feed.Len("contacts"); n != 250 {
		t.Fatalf("%d rows", n)
	}
	// Deleted while the source was stopped.
	f.mu.Lock()
	delete(f.name, 10)
	f.mu.Unlock()
	feed.Run(read, func() bool { return feed.Row("contacts", "10") == nil })
}

func TestMoreThanTheSearchAnswers(t *testing.T) {
	f := newFake(t, 0)
	g := start(t, f, token)
	feed := apptest.New(t, schema, "contacts")
	stop := feed.Start(func(ctx context.Context) error { return g.read(ctx, feed) })
	defer stop()
	time.Sleep(300 * time.Millisecond) // the first load is empty
	at := time.Now().UnixMilli()
	for id := 1; id <= 10_450; id++ { // an import gives thousands the same date
		f.set(id, "imported", at)
	}
	feed.Until(func() bool { return feed.Len("contacts") == 10_450 })
}

func TestWrongTokenNeedsAPersonAndStaysSecret(t *testing.T) {
	g := start(t, newFake(t, 1), token+"-wrong")
	err := g.Check(context.Background())
	if err == nil || strings.Contains(err.Error(), token) || !appkit.Lasting(err) {
		t.Fatalf("got %v", err)
	}
}
