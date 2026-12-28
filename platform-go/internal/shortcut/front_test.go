package shortcut

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// world is the service with stand-ins for Trino (three pages per query, as the real one), policyd,
// the catalog, DuckDB and the translator.
type world struct {
	t       *testing.T
	mu      sync.Mutex
	plan    Plan
	planErr error
	events  []Event
	version string
	tables  Tables
	stays   string
	row     string // of Trino
	duck    string // whole answer of DuckDB
	duckErr bool
	careful []any
	onTrino int
	onDuck  int
	front   *Front
	url     string
}

func (w *world) Plan(context.Context, string, string) (Plan, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.plan, w.planErr
}

func (w *world) Tell(e Event) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.events = append(w.events, e)
}

func (w *world) Look(context.Context, []string) (Tables, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.version == "" {
		return nil, errors.New("a view")
	}
	return append(Tables{{Name: "lake.t", Version: w.version}}, w.tables...), nil
}

const oneColumn = `[{"name":"v","type":"bigint","typeSignature":{"rawType":"bigint","arguments":[]}}]`

func newWorld(t *testing.T) *world {
	w := &world{t: t, version: "v1", row: "[7]", duck: `{"meta":[{"name":"v","type":"BIGINT"}],"data":[[7]]}`,
		plan: Plan{Print: "p", Tables: []string{"lake.t"}, Fixed: true, ReuseUSD: 2, MoveUSD: 1, Columns: json.RawMessage(oneColumn)}}
	trino := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		base := "http://" + r.Host + "/v1/statement/executing/q%d/slug/"
		switch {
		case r.Method == http.MethodPost:
			w.onTrino++
			fmt.Fprintf(rw, `{"id":"q%d","nextUri":"`+base+`1","stats":{"state":"QUEUED"}}`, w.onTrino, w.onTrino)
		case strings.HasSuffix(r.URL.Path, "/1"):
			fmt.Fprintf(rw, `{"id":"q%d","nextUri":"`+base+`2","columns":%s,"data":[%s],"stats":{"state":"RUNNING"}}`, w.onTrino, w.onTrino, oneColumn, w.row)
		default:
			fmt.Fprintf(rw, `{"id":"q%d","columns":%s,"stats":{"state":"FINISHED"}}`, w.onTrino, oneColumn)
		}
	}))
	t.Cleanup(trino.Close)
	duck := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		w.mu.Lock()
		defer w.mu.Unlock()
		if r.URL.Path == "/translate" {
			var in map[string]any
			_ = json.Unmarshal(raw, &in)
			w.careful, _ = in["careful"].([]any)
			_ = json.NewEncoder(rw).Encode(map[string]string{"duckdb_sql": "duck", "stays": w.stays})
			return
		}
		w.onDuck++
		if _, pass, _ := r.BasicAuth(); pass != "secret" || w.duckErr {
			http.Error(rw, "Conversion Error: could not convert 'ana@example.com'", http.StatusInternalServerError)
			return
		}
		_, _ = rw.Write([]byte(w.duck))
	}))
	t.Cleanup(duck.Close)
	at, _ := url.Parse(trino.URL)
	w.front = New(at, w, w, &Duck{URL: duck.URL, User: "queryflux", Password: "secret", Translator: duck.URL + "/translate", HTTP: duck.Client()}, 1<<20)
	srv := httptest.NewServer(w.front)
	t.Cleanup(srv.Close)
	w.url = srv.URL
	return w
}

// ask sends a query as QueryFlux does and follows every page.
func (w *world) ask(sql string, headers ...string) string {
	w.t.Helper()
	r, _ := http.NewRequest(http.MethodPost, w.url+"/v1/statement", strings.NewReader(sql))
	r.Header.Set("X-Trino-User", "ana")
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	var rows []string
	for {
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			w.t.Fatal(err)
		}
		var p page
		if err := json.NewDecoder(res.Body).Decode(&p); err != nil {
			w.t.Fatal(err)
		}
		res.Body.Close()
		for _, row := range p.Data {
			rows = append(rows, string(row))
		}
		if p.NextURI == "" {
			return strings.Join(rows, "")
		}
		if !strings.HasPrefix(p.NextURI, w.url) {
			w.t.Fatalf("the next page must come through here: %s", p.NextURI)
		}
		r, _ = http.NewRequest(http.MethodGet, p.NextURI, nil)
	}
}

func (w *world) kinds() string {
	time.Sleep(50 * time.Millisecond) // comparisons run behind the answer
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, e := range w.events {
		out = append(out, e.Kind)
	}
	w.events = nil
	return strings.Join(out, " ")
}

func (w *world) set(f func()) { w.mu.Lock(); f(); w.mu.Unlock() }

func TestReuse(t *testing.T) {
	const sql = "SELECT v FROM lake.t"
	w := newWorld(t)
	w.plan.ReuseSeconds = 60
	if got := w.ask(sql) + w.ask(sql); got != "[7][7]" || w.onTrino != 1 {
		t.Fatalf("%s after %d runs", got, w.onTrino)
	}
	for name, again := range map[string]func() string{
		"another user":            func() string { return w.ask(sql, "X-Trino-User", "ben") },
		"another text":            func() string { return w.ask(sql + " ") }, // a mask or a row filter is text too
		"another schema":          func() string { return w.ask(sql, "X-Trino-Schema", "other") },
		"another time zone":       func() string { return w.ask(sql, "X-Trino-Time-Zone", "Asia/Kolkata") },
		"another role":            func() string { return w.ask(sql, "X-Trino-Role", "system=ROLE{x}") },
		"in a transaction":        func() string { return w.ask(sql, "X-Trino-Transaction-Id", "t1") },
		"another table version":   func() string { w.set(func() { w.version = "v2" }); return w.ask(sql) },
		"a view":                  func() string { w.set(func() { w.version = "" }); return w.ask(sql) },
		"an answer that can vary": func() string { w.set(func() { w.version, w.plan.Fixed = "v1", false }); return w.ask(sql) },
		"policyd away":            func() string { w.set(func() { w.planErr = errors.New("away") }); return w.ask(sql) },
	} {
		w.set(func() { w.version, w.plan.Fixed, w.planErr = "v1", true, nil })
		before := w.onTrino
		if got := again(); got != "[7]" || w.onTrino != before+1 {
			t.Errorf("%s must run on Trino: %s", name, got)
		}
	}
	w.set(func() { w.version, w.plan.Fixed, w.planErr = "v1", true, nil })
	before := w.onTrino
	w.ask(sql, "X-Trino-Source", "a dashboard", "X-Trino-Trace-Token", "x")
	if w.onTrino != before {
		t.Error("who asks and why changes no result")
	}
	w.plan.ReuseShared = true
	w.ask("SELECT 2 FROM lake.t")
	before = w.onTrino
	if w.ask("SELECT 2 FROM lake.t", "X-Trino-User", "ben"); w.onTrino != before {
		t.Error("shared results are for every user")
	}
}

func TestLargeAndOldResultsAreNotKept(t *testing.T) {
	w := newWorld(t)
	w.plan.ReuseSeconds = 60
	w.row = `["` + strings.Repeat("x", 1<<19) + `"]` // more than a quarter of the memory
	w.ask("SELECT v FROM lake.t")
	if w.ask("SELECT v FROM lake.t"); w.onTrino != 2 {
		t.Error("kept a result that is too large")
	}
	s := newStore(1000)
	for i := range 50 {
		s.put(fmt.Sprint(i), &Result{Columns: json.RawMessage(oneColumn)}, time.Hour*24)
	}
	if s.size > 1000 || s.get("49") == nil || s.get("0") != nil {
		t.Error("the oldest results must make room")
	}
	s.sweep(time.Now().Add(MaxKept + time.Second))
	if len(s.by) != 0 || s.size != 0 {
		t.Error("nothing may stay longer than MaxKept")
	}
}

func TestMove(t *testing.T) {
	const sql = "SELECT v FROM lake.t"
	w := newWorld(t)
	w.plan.Move = "move"
	if got := w.ask(sql); got != "[7]" || w.onTrino != 0 || w.kinds() != "could moved" {
		t.Fatalf("%s, %d on Trino", got, w.onTrino)
	}
	for name, c := range map[string]struct {
		set    func()
		events string
	}{
		"DuckDB fails":                  {func() { w.duckErr = true }, "could fell_back"},
		"another type":                  {func() { w.duck = `{"meta":[{"name":"v","type":"VARCHAR"}],"data":[["7"]]}` }, "could fell_back"},
		"a sum too large for a bigint":  {func() { w.duck = `{"meta":[{"name":"v","type":"HUGEINT"}],"data":[["99999999999999999999"]]}` }, "could fell_back"},
		"no JSON":                       {func() { w.duck = "oops" }, "could fell_back"},
		"the text means something else": {func() { w.stays = "round may give something else on DuckDB" }, "stays"},
		"no columns known":              {func() { w.plan.Columns = nil }, "could fell_back"},
		"DuckDB is known to be away":    {func() { w.front.sick.Store(true) }, ""},
	} {
		w.set(func() {
			w.duckErr, w.stays, w.duck, w.plan.Columns = false, "", `{"meta":[{"name":"v","type":"BIGINT"}],"data":[[7]]}`, json.RawMessage(oneColumn)
			w.front.sick.Store(false)
			c.set()
		})
		before := w.onTrino
		if got, kinds := w.ask(sql), w.kinds(); got != "[7]" || w.onTrino != before+1 || kinds != c.events {
			t.Errorf("%s: %s with %q", name, got, kinds)
		}
	}
}

func TestZonesAndTypesGoToTheTranslator(t *testing.T) {
	w := newWorld(t)
	w.plan.Move = "watch"
	w.tables = Tables{{Name: "lake.u", Version: "v1", Zoned: true, Careful: []string{"price"}}}
	if w.ask("SELECT v FROM lake.t"); w.kinds() != "could" || len(w.careful) != 1 || w.onDuck != 0 {
		t.Errorf("%v", w.careful)
	}
	if w.ask("SELECT v FROM lake.t", "X-Trino-Time-Zone", "Asia/Kolkata"); w.kinds() != "stays" {
		t.Error("times with a zone mean something else in another zone")
	}
	w.tables = nil
	if w.ask("SELECT v FROM lake.t", "X-Trino-Time-Zone", "Asia/Kolkata"); w.kinds() != "could" {
		t.Error("without such times the zone does not matter")
	}
}

func TestCompare(t *testing.T) {
	w := newWorld(t)
	w.plan.Move = "compare"
	w.plan.Columns = nil // the ones of Trino are used
	for name, c := range map[string]struct {
		sql, duck, kind string
	}{
		"same":           {"SELECT v FROM lake.t", `{"meta":[{"name":"v","type":"BIGINT"}],"data":[[7]]}`, "same"},
		"another value":  {"SELECT v FROM lake.t", `{"meta":[{"name":"v","type":"BIGINT"}],"data":[[8]]}`, "different"},
		"null":           {"SELECT v FROM lake.t", `{"meta":[{"name":"v","type":"BIGINT"}],"data":[[null]]}`, "different"},
		"more rows":      {"SELECT v FROM lake.t", `{"meta":[{"name":"v","type":"BIGINT"}],"data":[[7],[7]]}`, "different"},
		"another type":   {"SELECT v FROM lake.t", `{"meta":[{"name":"v","type":"DOUBLE"}],"data":[[7.0]]}`, "different"},
		"LIMIT may vary": {"SELECT v FROM lake.t LIMIT 1", `{"meta":[{"name":"v","type":"BIGINT"}],"data":[[8]]}`, "unclear"},
		"DuckDB is busy": {"SELECT v FROM lake.t", `nothing`, "unclear"},
	} {
		w.set(func() { w.duck = c.duck })
		if got := w.ask(c.sql); got != "[7]" {
			t.Fatalf("%s: the client gets what Trino says, not %s", name, got)
		}
		if kinds := w.kinds(); kinds != "could "+c.kind {
			t.Errorf("%s: %q, want %q", name, kinds, c.kind)
		}
	}
}

func TestNoValueLeavesThroughAReason(t *testing.T) {
	w := newWorld(t)
	w.plan.Move, w.duckErr = "move", true
	w.ask("SELECT v FROM lake.t")
	for _, e := range w.events {
		if strings.Contains(e.Why, "ana@") {
			t.Fatal(e.Why)
		}
	}
	if e := w.events[len(w.events)-1]; e.Why != "DuckDB refused the query (conversion error)" {
		t.Fatal(e.Why)
	}
}

func TestOtherStatementsPass(t *testing.T) {
	w := newWorld(t)
	w.plan.ReuseSeconds, w.plan.Move = 60, "move"
	for _, sql := range []string{"INSERT INTO lake.t VALUES (1)", "SHOW TABLES", "SELECT " + strings.Repeat("1,", longestQuery/2) + "1"} {
		before := w.onTrino
		if w.ask(sql); w.onTrino != before+1 || w.kinds() != "" {
			t.Errorf("%.20s must only pass", sql)
		}
	}
}
