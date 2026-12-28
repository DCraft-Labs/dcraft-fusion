package notion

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

const token = "ntn_canary55"

type doc struct {
	id, title, text string
	edited          time.Time
	trash, gone     bool
	row             bool // lives in the data source, and the search does not name it
}

// fake follows Notion's documentation: the version header, at most 100 per page with next_cursor,
// a search that leaves out trashed pages unless asked and need not be complete, 404 for what the
// integration cannot see, and 429 with Retry-After.
type fake struct {
	t    *testing.T
	mu   sync.Mutex
	docs []*doc
	busy int
}

func (f *fake) find(id string) *doc {
	for _, d := range f.docs {
		if d.id == id {
			return d
		}
	}
	return nil
}

func (f *fake) change(id string, do func(*doc)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := f.find(id)
	if d == nil {
		d = &doc{id: id}
		f.docs = append(f.docs, d)
	}
	do(d)
	d.edited = time.Now()
}

func sheet(d *doc) M {
	return M{"object": "page", "id": d.id, "url": "https://notion.so/" + d.id, "in_trash": d.trash,
		"created_time": "2026-01-01T00:00:00.000Z", "last_edited_time": d.edited.UTC().Truncate(time.Minute).Format(time.RFC3339),
		"created_by": M{"object": "user", "id": "u1"}, "parent": M{"type": "workspace", "workspace": true},
		"properties": M{"Name": M{"type": "title", "title": []M{{"plain_text": d.title}}},
			"Tags": M{"type": "multi_select", "multi_select": []M{{"name": "a"}, {"name": "b"}}}}}
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fail := func(status int, code string) {
		w.WriteHeader(status)
		apptest.JSON(w, M{"object": "error", "status": status, "code": code})
	}
	if r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("Notion-Version") == "" {
		fail(401, "unauthorized")
		return
	}
	if f.busy > 0 {
		f.busy--
		w.Header().Set("Retry-After", "0")
		fail(429, "rate_limited")
		return
	}
	var ask struct {
		Filter   M
		PageSize int    `json:"page_size"`
		Start    string `json:"start_cursor"`
	}
	if r.Method == http.MethodPost && (json.NewDecoder(r.Body).Decode(&ask) != nil || ask.PageSize > 100) {
		fail(400, "validation_error")
		return
	}
	list := func(all []M, start string, size int) {
		at, _ := strconv.Atoi(start)
		end := min(at+size, len(all))
		apptest.JSON(w, M{"object": "list", "results": all[at:end], "has_more": end < len(all), "next_cursor": strconv.Itoa(end)})
	}
	newest := slices.Clone(f.docs)
	slices.SortStableFunc(newest, func(a, b *doc) int { return b.edited.Compare(a.edited) })
	switch {
	case r.URL.Path == "/v1/search":
		var out []M
		if ask.Filter["value"] == "data_source" {
			out = []M{{"object": "data_source", "id": "ds1"}}
		} else {
			trashed := ask.Filter["in_trash"] == true
			for _, d := range newest {
				if d.trash == trashed && !d.gone && !d.row {
					out = append(out, sheet(d))
				}
			}
		}
		list(out, ask.Start, ask.PageSize)
	case r.URL.Path == "/v1/data_sources/ds1/query":
		var out []M
		for _, d := range f.docs {
			if d.row && !d.trash && !d.gone {
				out = append(out, sheet(d))
			}
		}
		list(out, ask.Start, ask.PageSize)
	case strings.HasPrefix(r.URL.Path, "/v1/pages/"):
		d := f.find(strings.TrimPrefix(r.URL.Path, "/v1/pages/"))
		if d == nil || d.gone {
			fail(404, "object_not_found")
			return
		}
		apptest.JSON(w, sheet(d))
	case strings.HasPrefix(r.URL.Path, "/v1/blocks/"):
		id := strings.Split(r.URL.Path, "/")[3]
		text := func(id, s string, more bool) M {
			return M{"object": "block", "id": id, "type": "paragraph", "has_children": more,
				"paragraph": M{"rich_text": []M{{"plain_text": s}}}}
		}
		if page, inner, nested := strings.Cut(id, "-in-"); nested {
			list([]M{text("x", "inside "+inner+page, false)}, "", 100)
			return
		}
		d := f.find(id)
		if d == nil {
			fail(404, "object_not_found")
			return
		}
		list([]M{text(id+"-in-b", d.text, true)}, "", 100)
	default:
		f.t.Errorf("not a Notion address: %s %s", r.Method, r.URL.Path)
		fail(404, "object_not_found")
	}
}

func start(t *testing.T, f *fake, secret string) *source {
	apptest.Local(t)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	old := base
	base = srv.URL
	t.Cleanup(func() { base = old })
	opened, err := open(context.Background(), connect.Settings{"token": secret})
	if err != nil {
		t.Fatal(err)
	}
	g := opened.(*source)
	sign := g.c.Sign
	g.c = appkit.NewClient("Notion", 100_000)
	g.c.Sign = sign
	g.m.Poll, g.m.Compare = 10*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { g.Close() })
	return g
}

func TestPagesRowsChangesTrashAndRemovedSharing(t *testing.T) {
	f := &fake{t: t, busy: 1}
	for i := range 120 {
		f.change("p"+strconv.Itoa(i), func(d *doc) { d.title, d.text, d.row = "t", "body", i%2 == 0 })
	}
	g := start(t, f, token)
	feed := apptest.New(t, schema, "pages")
	stop := feed.Start(func(ctx context.Context) error { return g.m.Read(ctx, feed) })
	defer stop()
	feed.Until(func() bool { return feed.Len("pages") == 120 })
	row := feed.Row("pages", "p1")
	if row["title"] != "t" || row["text"] != "body\ninside bp1\n" || row["properties"] != `{"Name":"t","Tags":["a","b"]}` {
		t.Fatalf("%v", row)
	}
	f.change("p1", func(d *doc) { d.title = "new title" })
	f.change("p3", func(d *doc) { d.trash = true })
	feed.Until(func() bool { return feed.Row("pages", "p1")["title"] == "new title" && feed.Row("pages", "p3") == nil })
	// No longer shared, which no list tells: the comparison asks for the page.
	f.mu.Lock()
	f.find("p5").gone = true
	f.mu.Unlock()
	feed.Until(func() bool { return feed.Row("pages", "p5") == nil })
	if feed.Len("pages") != 118 {
		t.Fatalf("%d pages", feed.Len("pages"))
	}
}

func TestWrongTokenStaysSecret(t *testing.T) {
	g := start(t, &fake{t: t}, token+"x")
	err := g.Check(context.Background())
	if err == nil || strings.Contains(err.Error(), "canary") || !appkit.Lasting(err) {
		t.Fatalf("got %v", err)
	}
}
