package stripe

import (
	"context"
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

const key = "rk_test_canary9c1d"

// fake follows Stripe's documentation: lists of at most 100, newest first, has_more and
// starting_after; events with a type filter that allows a wildcard; errors as {"error": {...}}.
type fake struct {
	t       *testing.T
	mu      sync.Mutex
	objects map[string][]M // by path, newest first
	events  []M            // newest first
}

func (f *fake) event(kind string, object M) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = slices.Insert(f.events, 0, M{"id": fmt.Sprint("evt_", len(f.events)), "object": "event", "type": kind,
		"created": time.Now().Unix(), "data": M{"object": object}})
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fail := func(status int, code string) {
		w.WriteHeader(status)
		apptest.JSON(w, M{"error": M{"type": "invalid_request_error", "code": code}})
	}
	if r.Header.Get("Authorization") != "Bearer "+key {
		fail(401, "api_key_invalid")
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit < 1 || limit > 100 {
		fail(400, "parameter_invalid_integer")
		return
	}
	var list []M
	if r.URL.Path == "/v1/events" {
		since, _ := strconv.ParseInt(q.Get("created[gte]"), 10, 64)
		kind := strings.TrimSuffix(q.Get("type"), "*")
		for _, e := range f.events {
			if e["created"].(int64) >= since && strings.HasPrefix(e["type"].(string), kind) {
				list = append(list, e)
			}
		}
	} else {
		all, ok := f.objects[r.URL.Path]
		if !ok {
			fail(404, "resource_missing")
			return
		}
		for _, o := range all {
			if o["status"] != "canceled" || q.Get("status") == "all" {
				list = append(list, o)
			}
		}
	}
	if after := q.Get("starting_after"); after != "" {
		at := slices.IndexFunc(list, func(o M) bool { return o["id"] == after })
		list = list[at+1:]
	}
	more := len(list) > limit
	apptest.JSON(w, M{"object": "list", "data": list[:min(limit, len(list))], "has_more": more})
}

func customer(i int, name string) M {
	return M{"id": fmt.Sprintf("cus_%03d", i), "object": "customer", "created": 1700000000 + i, "name": name, "metadata": M{"a": "b"}}
}

func start(t *testing.T, f *fake) *source {
	apptest.Local(t)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	old := base
	base = srv.URL
	t.Cleanup(func() { base = old })
	opened, err := open(context.Background(), connect.Settings{"api_key": key, "objects": "customers, subscriptions"})
	if err != nil {
		t.Fatal(err)
	}
	g := opened.(*source)
	g.m.Poll = 10 * time.Millisecond
	t.Cleanup(func() { g.Close() })
	return g
}

func TestLoadEventsAndATooOldMark(t *testing.T) {
	f := &fake{t: t, objects: map[string][]M{"/v1/customers": {}, "/v1/subscriptions": {
		{"id": "sub_1", "object": "subscription", "created": 1, "status": "canceled"}}}}
	for i := range 130 {
		f.objects["/v1/customers"] = append(f.objects["/v1/customers"], customer(i, "a"))
	}
	g := start(t, f)
	feed := apptest.New(t, schema, "customers", "subscriptions")
	read := func(ctx context.Context) error { return g.m.Read(ctx, feed) }
	stop := feed.Start(read)
	feed.Until(func() bool { return feed.Len("customers") == 130 && feed.Len("subscriptions") == 1 })
	f.event("customer.updated", customer(1, "older"))
	f.event("customer.updated", customer(1, "newest"))
	f.event("customer.deleted", customer(2, "a"))
	f.event("customer.subscription.deleted", M{"id": "sub_1", "object": "subscription", "created": 1, "status": "canceled"})
	feed.Until(func() bool {
		return feed.Row("customers", "cus_001")["name"] == "newest" && feed.Row("customers", "cus_002") == nil
	})
	stop()
	if feed.Row("subscriptions", "sub_1") == nil {
		t.Fatal("an ended subscription is still a record")
	}
	// Stopped for longer than Stripe keeps events: the table is emptied and read again.
	f.objects["/v1/customers"] = f.objects["/v1/customers"][:100]
	feed.Edit(func(s string) string {
		at := strings.Index(s, `"mark":"`) + len(`"mark":"`)
		end := at + strings.IndexByte(s[at:], '"')
		return s[:at] + "1000" + s[end:]
	})
	feed.Run(read, func() bool { return feed.Len("customers") == 100 })
	if !slices.Contains(feed.Ops(), "customers TRUNCATE") {
		t.Fatal("the table was not emptied")
	}
}

func TestOnlyRestrictedKeys(t *testing.T) {
	_, err := open(context.Background(), connect.Settings{"api_key": "sk_live_canary"})
	if err == nil || strings.Contains(err.Error(), "canary") {
		t.Fatalf("got %v", err)
	}
}

func TestCheckReadsTablesAndEvents(t *testing.T) {
	g := start(t, &fake{t: t, objects: map[string][]M{"/v1/customers": {customer(1, "a")}, "/v1/subscriptions": {}}})
	if err := g.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
}
