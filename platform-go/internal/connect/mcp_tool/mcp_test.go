package mcptool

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
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/appkit/apptest"
)

type M = apptest.M

const token = "canary-mcp-token"

// fake is an MCP server, in the form of 2026-07-28 or in the older one with initialize, a
// session and answers as server-sent events.
type fake struct {
	t     *testing.T
	old   bool
	mu    sync.Mutex
	items []M
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+token {
		w.WriteHeader(401)
		return
	}
	var ask struct {
		ID     *int
		Method string
		Params struct {
			Name      string
			Cursor    string
			Arguments M
			Meta      M `json:"_meta"`
		}
	}
	if json.NewDecoder(r.Body).Decode(&ask) != nil || !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		w.WriteHeader(400)
		return
	}
	reply := func(result M) {
		out := M{"jsonrpc": "2.0", "id": ask.ID, "result": result}
		if !f.old {
			apptest.JSON(w, out)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		raw, _ := json.Marshal(out)
		fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\nevent: message\ndata: %s\n\n", raw)
	}
	if f.old {
		switch {
		case ask.Method == "initialize":
			w.Header().Set("Mcp-Session-Id", "s1")
			reply(M{"protocolVersion": older, "capabilities": M{}, "serverInfo": M{"name": "x"}})
			return
		case r.Header.Get("Mcp-Session-Id") != "s1":
			w.WriteHeader(400)
			return
		case ask.ID == nil:
			w.WriteHeader(202)
			return
		}
	} else if r.Header.Get("MCP-Protocol-Version") != modern || r.Header.Get("Mcp-Method") != ask.Method ||
		ask.Params.Meta["io.modelcontextprotocol/protocolVersion"] != modern {
		w.WriteHeader(400)
		return
	}
	switch ask.Method {
	case "tools/list":
		reply(M{"tools": []M{
			{"name": "list_orders", "annotations": M{"readOnlyHint": true}},
			{"name": "quiet"},
			{"name": "drop_all", "annotations": M{"destructiveHint": true}},
		}})
	case "tools/call":
		if ask.Params.Name != "list_orders" {
			f.t.Errorf("called %s", ask.Params.Name)
		}
		from, _ := strconv.Atoi(fmt.Sprint(ask.Params.Arguments["cursor"]))
		data := M{"data": f.items[from:min(from+2, len(f.items))], "next": nil}
		if from+2 < len(f.items) {
			data["next"] = strconv.Itoa(from + 2)
		}
		text, _ := json.Marshal(data)
		reply(M{"resultType": "complete", "content": []M{{"type": "text", "text": string(text)}}})
	}
}

const tables = `[{"name":"orders","tool":"list_orders","items":"data","key":"id","complete":true,"page":{"argument":"cursor","next":"next"}}]`

func start(t *testing.T, f *fake, s connect.Settings) *source {
	apptest.Local(t)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	settings := connect.Settings{"url": srv.URL + "/mcp", "token": token, "tables": tables}
	for k, v := range s {
		settings[k] = v
	}
	opened, err := open(context.Background(), settings)
	if err != nil {
		t.Fatal(err)
	}
	g := opened.(*source)
	sign := g.mcp.c.Sign
	g.mcp.c = appkit.NewClient("MCP server", 100_000)
	g.mcp.c.Sign = sign
	g.m.Poll = 10 * time.Millisecond
	t.Cleanup(func() { g.Close() })
	return g
}

func TestBothFormsOfTheProtocol(t *testing.T) {
	for _, old := range []bool{false, true} {
		t.Run(fmt.Sprint("old=", old), func(t *testing.T) {
			f := &fake{t: t, old: old}
			for i := 1; i <= 5; i++ {
				f.items = append(f.items, M{"id": i, "total": 1.5, "lines": []M{{"sku": "a"}}})
			}
			g := start(t, f, nil)
			feed := apptest.New(t, schema, "orders")
			stop := feed.Start(func(ctx context.Context) error { return g.read(ctx, feed) })
			defer stop()
			feed.Until(func() bool { return feed.Len("orders") == 5 })
			if row := feed.Row("orders", "1"); row["lines"] != `[{"sku":"a"}]` {
				t.Fatalf("%v", row)
			}
			f.mu.Lock()
			f.items[0] = M{"id": 1, "total": 9.5}
			f.items = f.items[:4]
			f.mu.Unlock()
			feed.Until(func() bool { return feed.Row("orders", "1")["total"] == 9.5 && feed.Len("orders") == 4 })
		})
	}
}

func TestOnlyToolsThatRead(t *testing.T) {
	for tool, want := range map[string]string{"quiet": "only reads", "drop_all": "destroys", "nothing": "no tool"} {
		g := start(t, &fake{t: t}, connect.Settings{"tables": `[{"name":"a","tool":"` + tool + `","key":"id"}]`})
		if err := g.Check(context.Background()); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", tool, err)
		}
	}
	g := start(t, &fake{t: t}, connect.Settings{"tool_only_reads": true, "tables": `[{"name":"a","tool":"drop_all","key":"id"}]`})
	if err := g.allowed(context.Background()); err == nil {
		t.Fatal("a tool that destroys was accepted")
	}
}
