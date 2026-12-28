package rest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit/apptest"
)

type M = apptest.M

func source_(t *testing.T, s connect.Settings) *source {
	g, err := newSource(s)
	if err != nil {
		t.Fatal(err)
	}
	g.poll = 20 * time.Millisecond
	return g
}

func TestPagingChangesAndDeletes(t *testing.T) {
	apptest.Local(t)
	var mu sync.Mutex
	rows, broken := []M{}, false
	for i := range 5 {
		rows = append(rows, M{"id": i, "name": fmt.Sprint("n", i), "tags": []string{"x"}})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("X-Key") != "Token k1" {
			w.WriteHeader(401)
			return
		}
		if broken { // an answer that looks fine but has no list
			apptest.JSON(w, M{"message": "maintenance"})
			return
		}
		at, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		apptest.JSON(w, M{"data": M{"rows": append([]M{}, rows[min(at, len(rows)):min(at+2, len(rows))]...)}})
	}))
	defer server.Close()
	f := apptest.New(t, schema, "things")
	s := connect.Settings{"url": server.URL + "/api", "auth": "header", "key": "k1", "key_name": "X-Key", "key_prefix": "Token",
		"tables": `[{"name":"things","path":"/v1","items":"data.rows","key":"id","complete":true,"paging":{"type":"offset","param":"offset","size":2,"size_param":"limit"}}]`}
	read := func(ctx context.Context) error { return source_(t, s).read(ctx, f) }
	f.Run(read, func() bool { return f.Len("things") == 5 && f.Tables()[0].Loaded })
	if f.Row("things", "0")["tags"] != `["x"]` {
		t.Errorf("a nested value: %v", f.Row("things", "0"))
	}
	n := len(f.Ops())
	mu.Lock()
	rows[1]["name"] = "new"
	rows = append(rows[:3], rows[4])
	mu.Unlock()
	f.Run(read, func() bool { return f.Row("things", "1")["name"] == "new" && f.Row("things", "3") == nil })
	if got := strings.Join(f.Ops()[n:], ";"); got != "things UPDATE [1];things DELETE [3]" {
		t.Errorf("more was sent than what changed: %s", got)
	}
	mu.Lock()
	broken = true
	mu.Unlock()
	if err := read(context.Background()); err == nil || f.Len("things") != 4 {
		t.Errorf("an answer without a list: %v, %d rows left", err, f.Len("things"))
	}
}

func TestCursor(t *testing.T) {
	apptest.Local(t)
	var mu sync.Mutex
	rows := []M{{"id": "a", "at": "2026-01-01T10:00:00Z"}, {"id": "b", "at": "2026-01-01T12:00:00Z"}}
	asked := []string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		since := r.URL.Query().Get("since")
		asked = append(asked, since)
		out := []M{}
		for _, row := range rows {
			if row["at"].(string) >= since {
				out = append(out, row)
			}
		}
		apptest.JSON(w, out)
	}))
	defer server.Close()
	f := apptest.New(t, schema, "t")
	read := func(ctx context.Context) error {
		return source_(t, connect.Settings{"url": server.URL, "tables": `[{"name":"t","path":"x","key":"id","cursor":{"field":"at","param":"since","overlap_seconds":60}}]`}).read(ctx, f)
	}
	f.Run(read, func() bool { return f.Len("t") == 2 && f.Tables()[0].Loaded })
	mu.Lock()
	rows, asked = append(rows, M{"id": "c", "at": "2026-01-01T12:00:00Z"}), nil // became visible late
	mu.Unlock()
	f.Run(read, func() bool { return f.Row("t", "c") != nil })
	if asked[0] != "2026-01-01T11:59:00Z" {
		t.Errorf("asked from %q", asked[0])
	}
}

func TestNextPageStaysWithTheApi(t *testing.T) {
	apptest.Local(t)
	stolen := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { stolen = true }))
	defer other.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Link", `<`+other.URL+`/next>; rel="next"`)
		apptest.JSON(w, []M{{"id": 1}})
	}))
	defer server.Close()
	g := source_(t, connect.Settings{"url": server.URL, "auth": "query", "key_name": "k", "key": "hunter2", "tables": `[{"name":"t","path":"","key":"id","paging":{"type":"link"}}]`})
	err := g.list(context.Background(), &g.tables[0], "", "", func([]map[string]any, string) error { return nil })
	if err == nil || stolen || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("err %v, stolen %v", err, stolen)
	}
	h := http.Header{"Link": {`<https://a/?p=1>; rel="prev", <https://a/?p=3&k=hunter2>; rel="next"; title="x"`}}
	if next, _ := g.next(&g.tables[0], "", 1, nil, h); next != "https://a/?p=3" {
		t.Errorf("next page: %q", next)
	}
	if _, err := newSource(connect.Settings{"url": "https://169.254.169.254", "tables": "[]"}); err == nil {
		t.Error("an internal address was accepted")
	}
}

func TestBadDescriptions(t *testing.T) {
	for _, bad := range []string{`{`, `[]`, `[{"name":"a b","path":"x","key":"id"}]`, `[{"name":"a","path":"x"}]`, `[{"name":"a","path":"https://evil/x","key":"id"}]`,
		`[{"name":"a","path":"//evil/x","key":"id"}]`, `[{"name":"a","path":"../x","key":"id"}]`, `[{"name":"a","path":"x","key":"id","pagin":{}}]`,
		`[{"name":"a","path":"x","key":"id","paging":{"type":"cursor"}}]`} {
		if _, err := parse(bad); err == nil {
			t.Errorf("accepted: %s", bad)
		}
	}
	var ts tableState
	ts.learn(&Table{Key: words{"id"}}, []map[string]any{{"id": json.Number("1"), "n": json.Number("1")}, {"id": json.Number("2"), "n": json.Number("1.5"), "x": nil}})
	if ts.Columns["id"] != connect.Long || ts.Columns["n"] != connect.Double || ts.Columns["x"] != "" {
		t.Errorf("types: %v", ts.Columns)
	}
}
