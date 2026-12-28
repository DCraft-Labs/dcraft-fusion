package cost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
)

// fakeControlPlane keeps totals as cost.py does.
type fakeControlPlane struct {
	rows map[[4]string]spendRow // day, subject, engine, instance
	down bool
}

func (f *fakeControlPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.down {
		http.Error(w, "away", http.StatusServiceUnavailable)
		return
	}
	var in struct {
		Instance, Day string
		Rows          []spendRow
		Month         bool
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	for _, v := range in.Rows {
		f.rows[[4]string{v.Day, v.Subject, v.Engine, in.Instance}] = v
	}
	out := map[string][]spendRow{"others": {}, "earlier": {}}
	for k, v := range f.rows {
		if k[0] == in.Day && k[3] != in.Instance {
			out["others"] = append(out["others"], v)
		}
		if in.Month && k[0] < in.Day && k[0][:7] == in.Day[:7] {
			out["earlier"] = append(out["earlier"], v)
		}
	}
	_ = json.NewEncoder(w).Encode(out)
}

func TestCopiesShareTheirSpending(t *testing.T) {
	state := newState(t)
	est := estimates.estimate(state, "trino", "SELECT id FROM lake.orders") // $100
	f := &fakeControlPlane{rows: map[[4]string]spendRow{}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	client, ctx := cp.New(srv.URL, "t"), context.Background()
	a, b := newLedger(), newLedger()

	a.add("user:u1", "trino", est, false)
	for range 2 { // sending twice changes nothing
		if err := a.sync(ctx, client, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.sync(ctx, client, nil); err != nil {
		t.Fatal(err)
	}
	if day, month := b.spent("user:u1", contract.Scope{}); day != 100 || month != 100 {
		t.Fatalf("the other copy sees $%v today, $%v this month", day, month)
	}
	if day, _ := b.spent("user:u1", contract.Scope{Engines: []string{"duckdb"}}); day != 0 {
		t.Fatal("a budget for duckdb must not count trino")
	}

	f.down = true
	b.add("user:u1", "trino", est, false)
	if err := b.sync(ctx, client, nil); err == nil {
		t.Fatal("want an error")
	}
	if day, _ := b.spent("user:u1", contract.Scope{}); day != 200 {
		t.Fatalf("while the control plane is away: $%v, want both parts", day)
	}
	f.down = false
	if err := b.sync(ctx, client, nil); err != nil {
		t.Fatal(err)
	}
	if err := a.sync(ctx, client, nil); err != nil {
		t.Fatal(err)
	}
	if day, _ := a.spent("user:u1", contract.Scope{}); day != 200 {
		t.Fatalf("after it is back: $%v", day)
	}
}
