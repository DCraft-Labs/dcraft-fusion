package cost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/policy"
	"dcraft/platform/internal/shortcut"
)

func newStoreForTest() *shortcutStore {
	return &shortcutStore{rows: map[string]*moveRow{}, compared: map[string]time.Time{}, turn: map[string]int{}}
}

func shortcutState(t *testing.T, settings string) *policy.State {
	t.Helper()
	b := newState(t).Bundle
	b.Options = map[string]json.RawMessage{contract.ModuleCost: json.RawMessage(`{"engines":{"trino":{"usd_per_tb":2000000000000},
		"duckdb":{"usd_per_tb":1000000000000}},"shortcuts":` + settings + `}`)}
	return policy.NewState(b)
}

func fine(*policy.State, []string) string { return "" }

func TestPlanIsEmptyWhileOff(t *testing.T) {
	s := newStoreForTest()
	for _, settings := range []string{`{}`, `{"reuse":{"on":false},"move":{"mode":"off"}}`, `"broken"`} {
		if p := s.plan(shortcutState(t, settings), "SELECT id FROM lake.orders", "iceberg", fine, time.Now()); p.ReuseSeconds != 0 || p.Move != "" || len(s.rows) != 0 {
			t.Errorf("%s: %+v", settings, p)
		}
	}
}

func TestPlanForReuse(t *testing.T) {
	s, state := newStoreForTest(), shortcutState(t, `{"reuse":{"on":true,"minutes":600}}`)
	p := s.plan(state, "SELECT id FROM iceberg.lake.orders o JOIN lake.small s ON o.id = s.id", "iceberg", fine, time.Now())
	if p.ReuseSeconds != 3600 || !p.Fixed || len(p.Tables) != 2 || p.Move != "" || p.ReuseUSD == 0 {
		t.Fatalf("%+v", p)
	}
	for _, sql := range []string{
		"SELECT id FROM lake.orders WHERE day < current_date", "SELECT id, now() AS n FROM lake.orders", "SELECT random() AS r FROM lake.orders",
		"SELECT id FROM lake.orders TABLESAMPLE BERNOULLI (10)", "SELECT id FROM lake.orders FOR TIMESTAMP AS OF TIMESTAMP '2026-12-01 00:00:00'",
		"SELECT id FROM lake.orders WHERE owner = current_user", "SELECT * FROM TABLE(iceberg.system.table_changes('lake', 'orders', 1, 2))",
		"SELECT id FROM orders", "SELECT id FROM postgres.lake.orders", `SELECT * FROM lake."orders$files"`, "SELECT * FROM information_schema.tables",
		"SELECT id FROM lake.orders o, postgres.x.y z", "SELECT 1", "not sql",
	} {
		if p := s.plan(state, sql, "iceberg", fine, time.Now()); p.ReuseSeconds != 0 {
			t.Errorf("must not be reused: %s", sql)
		}
	}
}

func TestTheCatalogOfTheClientCounts(t *testing.T) {
	s, state := newStoreForTest(), shortcutState(t, `{"reuse":{"on":true}}`)
	for catalog, want := range map[string]int{"iceberg": 60, "Iceberg": 60, "postgres": 0, "": 0} {
		if p := s.plan(state, "SELECT id FROM lake.orders", catalog, fine, time.Now()); p.ReuseSeconds != want {
			t.Errorf("lake.orders in %q: %+v", catalog, p)
		}
	}
	if p := s.plan(state, "SELECT id FROM iceberg.lake.orders", "postgres", fine, time.Now()); p.ReuseSeconds != 60 {
		t.Error("the query names the catalog itself")
	}
}

func TestPlanForMoving(t *testing.T) {
	const sql = "SELECT id FROM lake.orders WHERE cust = 'ana@example.com'"
	now := time.Now()
	s, state := newStoreForTest(), shortcutState(t, `{"move":{"mode":"watch","max_bytes":5000}}`)
	p := s.plan(state, sql, "iceberg", fine, now)
	if p.Move != "compare" || p.MoveUSD != 900 { // id 100 and cust 800 bytes, one dollar less for each
		t.Fatalf("%+v", p)
	}
	if again := s.plan(state, sql, "iceberg", fine, now.Add(time.Minute)); again.Move != "watch" {
		t.Fatalf("one comparison an hour is enough, not %s", again.Move)
	}
	if later := s.plan(state, sql, "iceberg", fine, now.Add(2*time.Hour)); later.Move != "compare" {
		t.Fatal("then the next one")
	}
	s.approved = map[string]json.RawMessage{p.Print: json.RawMessage(`[]`)}
	if got := s.plan(state, sql, "iceberg", fine, now.Add(4*time.Hour)); got.Move == "move" {
		t.Fatal("watching never moves a query")
	}

	on := shortcutState(t, `{"move":{"mode":"on","max_bytes":5000}}`)
	moved := 0
	for range 40 {
		if s.plan(on, sql, "iceberg", fine, now).Move == "move" {
			moved++
		}
	}
	if moved != 38 {
		t.Fatalf("two of 40 stay to be compared, not %d", 40-moved)
	}
	s.tell([]shortcut.Event{{Kind: "different", Print: p.Print, Why: "column 1 has other values"}})
	if got := s.plan(on, sql, "iceberg", fine, now); got.Move == "move" {
		t.Fatal("a difference ends it at once")
	}

	for name, c := range map[string]struct {
		settings, sql, why string
		same               SameRules
	}{
		"too large":     {`{"move":{"mode":"watch","max_bytes":50}}`, sql, "it reads more than the limit for DuckDB", fine},
		"unknown table": {`{"move":{"mode":"watch"}}`, "SELECT a FROM lake.nobody", "its size is not known", fine},
		"changing":      {`{"move":{"mode":"watch"}}`, "SELECT id FROM lake.orders WHERE day = current_date", "its answer depends on more than its tables, such as the time", fine},
		"other rules":   {`{"move":{"mode":"watch"}}`, sql, "a rule", func(*policy.State, []string) string { return "a rule" }},
	} {
		s := newStoreForTest()
		if p := s.plan(shortcutState(t, c.settings), c.sql, "iceberg", c.same, now); p.Move != "" || s.rows[p.Print].Why != c.why {
			t.Errorf("%s: %+v %+v", name, p, s.rows[p.Print])
		}
	}
	if s.rows[p.Print].Shape != "select id from lake.orders where cust = ?" {
		t.Fatal("no value may leave: " + s.rows[p.Print].Shape)
	}
}

func TestShortcutsAreReported(t *testing.T) {
	s, state := newStoreForTest(), shortcutState(t, `{"reuse":{"on":true},"move":{"mode":"on"}}`)
	client := cp.New("http://127.0.0.1:1", "t")
	if err := s.sync(context.Background(), client, nil); err != nil {
		t.Fatal("nobody uses it, so nothing is sent")
	}
	p := s.plan(state, "SELECT id FROM lake.orders", "iceberg", fine, time.Now())
	s.tell([]shortcut.Event{{Kind: "could", Print: p.Print, USD: 3}, {Kind: "same", Print: p.Print, Columns: json.RawMessage(`[1]`)},
		{Kind: "reused", Print: p.Print, USD: 5}, {Kind: "problem", Why: "DuckDB does not answer"}})
	if s.sync(context.Background(), client, nil) == nil {
		t.Fatal("a failure must be told")
	}
	s.tell([]shortcut.Event{{Kind: "reused", Print: p.Print, USD: 5}})
	var got struct {
		Rows    []moveRow
		Problem *string
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"approved":{"` + p.Print + `":[{"name":"id"}]}}`))
	}))
	defer srv.Close()
	if err := s.sync(context.Background(), cp.New(srv.URL, "t"), nil); err != nil {
		t.Fatal(err)
	}
	if r := got.Rows[0]; len(got.Rows) != 1 || r.Runs != 1 || r.Could != 1 || r.Same != 1 || r.Reused != 2 || r.SavedUSD != 10 || r.CouldUSD != 3 ||
		string(r.Columns) != "[1]" || r.Shape == "" || got.Problem == nil || *got.Problem != "DuckDB does not answer" {
		t.Fatalf("%+v", got)
	}
	if string(s.approved[p.Print]) != `[{"name":"id"}]` || len(s.rows) != 0 {
		t.Fatal("the approvals must be taken over")
	}
}
