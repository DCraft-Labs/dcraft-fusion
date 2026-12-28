package cost

import (
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/contract"
)

func TestLimits(t *testing.T) {
	for _, c := range []struct {
		name string
		rule contract.Rule
		sql  string
		want string // part of the reason; "" = runs
	}{
		{"bytes over", contract.Rule{MaxBytesPerQuery: ptr[int64](5000)}, "SELECT * FROM lake.orders", "reads about 10.0 KB; the limit is 5.0 KB. Most of it is lake.orders (10.0 KB): filter on day to read less"},
		{"bytes under", contract.Rule{MaxBytesPerQuery: ptr[int64](5000)}, "SELECT id FROM lake.orders", ""},
		{"cost over", contract.Rule{MaxUSDPerQuery: ptr(50.0)}, "SELECT id FROM lake.orders", "costs about $100.00; the limit is $50.00"},
		{"star hint", contract.Rule{MaxBytesPerQuery: ptr[int64](5)}, "SELECT * FROM lake.small", "name the columns you need instead of SELECT *"},
		{"filter missing", contract.Rule{RequireFilterOverBytes: ptr[int64](50)}, "SELECT id FROM lake.orders", "filter on day"},
		{"filter on another column", contract.Rule{RequireFilterOverBytes: ptr[int64](50)}, "SELECT id FROM lake.orders WHERE cust = 3", "filter on day"},
		{"filter there", contract.Rule{RequireFilterOverBytes: ptr[int64](50)}, "SELECT price FROM lake.orders WHERE day = DATE '2026-12-02'", ""},
		{"filter that keeps every day", contract.Rule{RequireFilterOverBytes: ptr[int64](50)}, "SELECT id FROM lake.orders WHERE day >= DATE '1900-01-01'", "filter on day"},
		{"star", contract.Rule{BlockSelectStarOverBytes: ptr[int64](50)}, "SELECT * FROM lake.orders", "SELECT * reads 10.0 KB"},
		{"star over few bytes", contract.Rule{BlockSelectStarOverBytes: ptr[int64](50)}, "SELECT * FROM lake.small", ""},
		{"unsure runs", contract.Rule{MaxBytesPerQuery: ptr[int64](50)}, "SELECT * FROM lake.orders LIMIT 999999999", ""},
		{"unsure judged by the most", contract.Rule{MaxBytesPerQuery: ptr[int64](50), BlockUnsure: true}, "SELECT * FROM lake.orders LIMIT 999999999", "reads up to 10.0 KB"},
		{"unsure but small", contract.Rule{MaxBytesPerQuery: ptr[int64](50), BlockUnsure: true}, "SELECT * FROM lake.small LIMIT 5", ""},
		{"unsure star", contract.Rule{BlockSelectStarOverBytes: ptr[int64](50), BlockUnsure: true}, "SELECT * FROM lake.orders LIMIT 5", "SELECT * reads"},
		{"unknown table refused", contract.Rule{MaxBytesPerQuery: ptr[int64](50), BlockUnsure: true}, "SELECT * FROM lake.nope", "its size cannot be told"},
		{"unreadable refused", contract.Rule{MaxBytesPerQuery: ptr[int64](50), BlockUnsure: true}, "SELECT 'open FROM lake.orders", "its size cannot be told"},
		{"no table", contract.Rule{MaxBytesPerQuery: ptr[int64](50), BlockUnsure: true}, "SELECT 1", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, _ := newEngine(t, costRule("p", c.rule))
			a := ask(e, "ann", c.sql)
			if denied := a.Decision == "deny"; denied != (c.want != "") || !strings.Contains(a.Reason, c.want) {
				t.Errorf("got %s %q, want %q", a.Decision, a.Reason, c.want)
			}
		})
	}
}

func TestRuleCoversOnlyItsTablesAndEngines(t *testing.T) {
	p := costRule("p", contract.Rule{MaxBytesPerQuery: ptr[int64](1)})
	p.Scope.Tables, p.Scope.Engines = []string{"lake.orders"}, []string{"duckdb"}
	e, _ := newEngine(t, p)
	if a := ask(e, "ann", "SELECT * FROM lake.orders"); a.Decision == "deny" {
		t.Error("the rule is for duckdb only")
	}
	if a := Decide(e, "duckdbHttp", "SELECT * FROM lake.small", []Caller{{Who: "ann"}}); a.Decision == "deny" {
		t.Error("the rule is for lake.orders only")
	}
	if a := Decide(e, "duckdbHttp", "SELECT * FROM lake.orders", []Caller{{Who: "ann"}}); a.Decision != "deny" {
		t.Error("the rule must stop this one")
	}
}

func TestBudgets(t *testing.T) {
	const sql = "SELECT id FROM lake.orders" // $100
	budget := contract.Rule{DailyUSDBudget: ptr(150.0)}

	t.Run("each caller has their own", func(t *testing.T) {
		e, _ := newEngine(t, costRule("p", budget))
		if a := ask(e, "ann", sql); a.Decision == "deny" {
			t.Fatal(a.Reason)
		}
		if a := ask(e, "ann", sql); a.Decision != "deny" || !strings.Contains(a.Reason, "$100.00 of the daily budget of $150.00") {
			t.Fatalf("%s %q", a.Decision, a.Reason)
		}
		if a := ask(e, "ben", sql); a.Decision == "deny" {
			t.Fatal("ben has spent nothing")
		}
	})
	t.Run("shared by a team", func(t *testing.T) {
		rule := budget
		rule.BudgetShared = true
		e, _ := newEngine(t, costRule("p", rule, "user:*"))
		ask(e, "ann", sql)
		if a := ask(e, "ben", sql); a.Decision != "deny" || !strings.Contains(a.Reason, "budget shared by everyone under this rule, $150.00") || strings.Contains(a.Reason, "already used") {
			t.Fatalf("%s %q", a.Decision, a.Reason)
		}
		if a := ask(e, "agent:bot", sql); a.Decision == "deny" {
			t.Fatal("agents are not in this team")
		}
	})
	t.Run("many agents share the budget of their person", func(t *testing.T) {
		e, _ := newEngine(t, costRule("p", budget))
		Decide(e, "trino", sql, []Caller{{"agent:bot", "ann"}})
		if a := Decide(e, "trino", sql, []Caller{{"agent:bot2", "ann"}}); a.Decision != "deny" || strings.Contains(a.Reason, "already used") {
			t.Fatalf("a second agent gives no second budget and is not told what the person spent: %q", a.Reason)
		}
	})
	t.Run("month", func(t *testing.T) {
		e, _ := newEngine(t, costRule("p", contract.Rule{MonthlyUSDBudget: ptr(1000.0)}))
		spending.day = today()
		spending.earlier = map[account]float64{{"user:u1", "trino"}: 950}
		if a := ask(e, "ann", sql); a.Decision != "deny" || !strings.Contains(a.Reason, "monthly") {
			t.Fatalf("%s %q", a.Decision, a.Reason)
		}
	})
	t.Run("a LIMIT is not free when unsure queries are judged", func(t *testing.T) {
		rule := budget
		rule.BlockUnsure = true
		e, _ := newEngine(t, costRule("p", rule))
		ask(e, "ann", sql+" LIMIT 5")
		if a := ask(e, "ann", sql+" LIMIT 5"); a.Decision != "deny" {
			t.Fatal("the first query must have been charged")
		}
	})
	t.Run("a refused or trial query costs nothing", func(t *testing.T) {
		e, _ := newEngine(t, costRule("p", contract.Rule{MaxUSDPerQuery: ptr(1.0)}))
		ask(e, "ann", sql)
		if why := Refusal(e, "trino", "SELECT 1", []Caller{{Who: "ann"}}); why != "" {
			t.Fatal(why)
		}
		if day, _ := spending.spent("user:u1", contract.Scope{}); day != 0 {
			t.Fatalf("charged %v", day)
		}
	})
}

func TestLoops(t *testing.T) {
	e, _ := newEngine(t, costRule("p", contract.Rule{MaxRepeats: ptr(3), RepeatMinutes: 10}))
	run := func(who, id string) contract.Answer { return ask(e, who, "SELECT x FROM lake.small WHERE id = "+id) }
	for _, id := range []string{"1", "2", "3"} {
		if a := run("agent:bot", id); a.Decision == "deny" {
			t.Fatal(a.Reason)
		}
	}
	a := run("agent:bot", "4")
	if a.Decision != "deny" || !strings.Contains(a.Reason, "ran 3 times in the last 10 minutes; the limit is 3") {
		t.Fatalf("%s %q", a.Decision, a.Reason)
	}
	if a := run("ann", "4"); a.Decision == "deny" {
		t.Error("another caller is not in the loop")
	}
	if a := ask(e, "agent:bot", "SELECT id FROM lake.small"); a.Decision == "deny" {
		t.Error("another query is not in the loop")
	}
	for range 5 {
		if a := ask(e, "agent:bot", "SELECT 1"); a.Decision == "deny" {
			t.Error("a query without a table is what connection pools send")
		}
	}
}

func TestLoopWindow(t *testing.T) {
	l := &loopStore{seen: map[loopKey]*loopCount{}}
	start := time.Unix(1_800_000_000, 0)
	at := func(m int) time.Time { return start.Add(time.Duration(m) * time.Minute) }
	l.add("a", "q", at(0))
	l.add("a", "q", at(0))
	l.add("a", "q", at(5))
	for _, c := range []struct{ minute, n, free int }{{5, 3, 5}, {9, 3, 1}, {10, 1, 5}, {15, 0, 0}, {500, 0, 0}} {
		if n, free := l.runs("a", "q", 10, at(c.minute)); n != c.n || free != c.free {
			t.Errorf("minute %d: %d runs, free in %d; want %d and %d", c.minute, n, free, c.n, c.free)
		}
	}
	for i := range maxLoops + 10 {
		l.add("a", string(rune(i))+"q", at(600))
	}
	if len(l.seen) > maxLoops {
		t.Errorf("%d entries kept", len(l.seen))
	}
}

func TestSavingIsCountedOnceADay(t *testing.T) {
	e, recorded := newEngine(t, costRule("p", contract.Rule{MaxUSDPerQuery: ptr(1.0)}))
	for range 3 {
		ask(e, "ann", "SELECT id FROM lake.orders")
	}
	ask(e, "ben", "SELECT id FROM lake.orders")
	var usd float64
	for _, f := range *recorded {
		usd += f.USD
	}
	if len(*recorded) != 4 || usd != 200 {
		t.Fatalf("%d refusals, $%v; want 4 and $200 (once for each person)", len(*recorded), usd)
	}
}

func TestRefusalIsRecordedAndReadable(t *testing.T) {
	e, recorded := newEngine(t, costRule("p", contract.Rule{MaxUSDPerQuery: ptr(1.0)}))
	why := Refusal(e, "trino", "SELECT * FROM lake.orders", []Caller{{Who: "agent:bot"}})
	if !strings.HasPrefix(why, "Cost rule: costs about") || len(*recorded) != 1 {
		t.Fatalf("%q, %d recorded", why, len(*recorded))
	}
}
