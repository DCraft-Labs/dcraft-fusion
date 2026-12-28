package cost

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
)

var bot = []Caller{{Who: "agent:bot", OnBehalfOf: "ann"}}

func TestPriceOfTokens(t *testing.T) {
	full := engineOptions{USDPerMillionInput: ptr(10.0), USDPerMillionCached: ptr(1.0), USDPerMillionOutput: ptr(40.0)}
	for name, c := range map[string]struct {
		used Tokens
		o    engineOptions
		want float64 // below 0: not known
	}{
		"all kinds":              {Tokens{1_000_000, 400_000, 100_000}, full, 6 + 0.4 + 4},
		"cached has no price":    {Tokens{1_000_000, 400_000, 0}, engineOptions{USDPerMillionInput: ptr(10.0)}, 10},
		"more cached than input": {Tokens{100, 200, 0}, full, 0.0001},
		"no price for output":    {Tokens{1, 0, 1}, engineOptions{USDPerMillionInput: ptr(10.0)}, -1},
		"no price":               {Tokens{1, 0, 0}, engineOptions{}, -1},
	} {
		got := c.used.price(c.o)
		if (got == nil) != (c.want < 0) || (got != nil && math.Abs(*got-c.want) > 1e-9) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// One budget covers queries and models.
func TestOneBudgetForQueriesAndModels(t *testing.T) {
	e, _ := newEngine(t, costRule("p", contract.Rule{DailyUSDBudget: ptr(150.0)}))
	if a := ask(e, "ann", "SELECT id FROM lake.orders"); a.Decision == "deny" { // $100
		t.Fatal(a.Reason)
	}
	if why := ModelRefusal(e, "big", bot); why != "" {
		t.Fatal(why)
	}
	ChargeModel(e, "BIG", bot, Tokens{Input: 5_000_000}) // $50, for the agent and for ann
	why := ModelRefusal(e, "big", []Caller{{Who: "ann"}})
	if why != "Cost rule: the daily budget of $150.00 is used up. It starts again at midnight UTC" {
		t.Fatal(why)
	}
	if why := ModelRefusal(e, "big", bot); !strings.Contains(why, "budget of the person you work for") {
		t.Fatalf("an agent must not pass the budget of its person: %q", why)
	}
	if a := ask(e, "ann", "SELECT id FROM lake.small"); a.Decision != "deny" {
		t.Fatal("tokens must count for queries too")
	}
	if why := ModelRefusal(e, "big", []Caller{{Who: "ben"}}); why != "" {
		t.Fatal(why)
	}
}

func TestSharedBudgetAndScope(t *testing.T) {
	shared := costRule("s", contract.Rule{MonthlyUSDBudget: ptr(1.0), BudgetShared: true})
	shared.Scope.Engines = []string{"model:*"}
	oneTable := costRule("t", contract.Rule{DailyUSDBudget: ptr(0.0)})
	oneTable.Scope.Tables = []string{"lake.orders"} // no model reads a table
	e, _ := newEngine(t, shared, oneTable)
	ChargeModel(e, "big", bot, Tokens{Input: 100_000})
	if why := ModelRefusal(e, "big", []Caller{{Who: "ben"}}); !strings.Contains(why, "shared by everyone") {
		t.Fatalf("%q", why)
	}
	if a := ask(e, "ben", "SELECT id FROM lake.small"); a.Decision == "deny" {
		t.Fatal("this budget is for models only: " + a.Reason)
	}
}

func TestTokensAreSentOnceAndCountedPerCall(t *testing.T) {
	e, _ := newEngine(t)
	var got []tokenRow
	down := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down {
			http.Error(w, "away", http.StatusServiceUnavailable)
			return
		}
		var in struct{ Rows []tokenRow }
		_ = json.NewDecoder(r.Body).Decode(&in)
		got = append(got, in.Rows...)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	client := cp.New(srv.URL, "t")
	ChargeModel(e, "big", bot, Tokens{Input: 1000, Cached: 400, Output: 50})
	ChargeModel(e, "unknown", bot, Tokens{Input: 7})
	if calls.sync(context.Background(), client, nil, "a") == nil {
		t.Fatal("a failure must be told")
	}
	down = false
	for range 2 {
		if err := calls.sync(context.Background(), client, nil, "a"); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 2 {
		t.Fatalf("%+v", got)
	}
	for _, r := range got {
		if r.Caller != "agent:bot" || r.Person != "user:u1" || r.Calls != 1 || (r.Model == "unknown") != (r.Unpriced == 1) {
			t.Errorf("%+v", r)
		}
	}
}

func TestNothingIsCountedWhileTheModuleIsOff(t *testing.T) {
	e, _ := newEngine(t)
	b := e.State().Bundle
	b.Options = nil
	e.Load(b)
	ChargeModel(e, "big", bot, Tokens{Input: 1000})
	if len(calls.days) != 0 || len(spending.mine) != 0 {
		t.Fatal("counted")
	}
}

func FuzzReadLog(f *testing.F) {
	f.Add([]byte{10, 2, 18, 0})
	f.Fuzz(func(_ *testing.T, raw []byte) { _, _ = ReadLog(raw) })
}
