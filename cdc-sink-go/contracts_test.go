package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// agreedPlane plays the contracts of the control plane for the table s.t with the columns id and val.
type agreedPlane struct {
	mu      sync.Mutex
	rules   []ruleSpec
	schemas map[string]bool
	reports []string
	onWait  func()
}

func (a *agreedPlane) call(_ context.Context, method, path string, in, out any) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if method == http.MethodGet {
		raw, _ := json.Marshal(map[string]any{"digest": "x", "tables": map[string]any{"s.t": map[string]any{"contract_id": "k", "number": 1, "rules": a.rules, "schemas": a.schemas}}})
		return json.Unmarshal(raw, out)
	}
	raw, _ := json.Marshal(in)
	if a.reports = append(a.reports, string(raw)); !strings.Contains(string(raw), `"waiting":[]`) && a.onWait != nil {
		a.onWait()
	}
	return nil
}

func allowed(action string, values ...string) []ruleSpec {
	return []ruleSpec{{ID: "allowed:val", Column: "val", Check: "allowed", Action: action, Values: values}}
}

func agreedRun(t *testing.T, a *agreedPlane) *sinkRun {
	r := newSinkRun(t, 3)
	r.agreed = newContractList("c", a.call)
	r.agreed.wait = time.Millisecond
	if err := r.agreed.first(context.Background()); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestContractSetsRowsAside(t *testing.T) {
	r := agreedRun(t, &agreedPlane{rules: allowed("aside", "new", "paid")})
	r.live(change{"INSERT", 1, "new"}, change{"INSERT", 2, "new"}, change{"INSERT", 5, "new"})
	j, ack := r.try(message(t, []change{{"UPDATE", 1, "bad"}, {"UPDATE", 2, "bad"}, {"UPDATE", 2, "paid"}, {"INSERT", 3, "bad"}, {"INSERT", 4, "new"}, {"UPDATE", 4, "bad"},
		{"UPDATE", 5, "bad"}, {"DELETE", 5, ""}}))
	letters := j.deadLetters()
	ack()
	r.want("without the bad ones", map[string]string{"1": "new", "2": "paid", "4": "new"})
	if len(letters) != 1 || letters[0].table != "s.t" || !letters[0].ordered || letters[0].reason != "its data contract does not allow it: val has a value that is not allowed" {
		t.Fatalf("%+v", letters)
	}
	var m struct {
		Events []struct{ After struct{ Val string } }
	}
	if err := json.Unmarshal([]byte(letters[0].message), &m); err != nil || len(m.Events) != 3 { // 1, 3 and 4; row 2 was repaired, row 5 is gone
		t.Fatal(err, letters[0].message)
	}
	if n := r.agreed.counts[contractCount{"k", 1}]; n.rows != 10 || n.broken["allowed:val"] != 5 {
		t.Fatalf("%+v", n)
	}
	again := newBatch()
	again.replay = &replay{letter: "1-0", ordered: true, order: 1 << 60}
	if err := again.Add("1-0", letters[0].message); err != nil {
		t.Fatal(err)
	}
	r.agreed.filter(context.Background(), again, nil)
	if len(again.Tables["s.t"].Events) != 3 {
		t.Fatal("what a person sends again is not checked")
	}
}

// Without a control plane there are no contracts, and a table without one is left alone.
func TestNoContract(t *testing.T) {
	var none *contractList
	b := newBatch()
	if err := b.Add("1-0", message(t, []change{{"INSERT", 1, "bad"}})); err != nil {
		t.Fatal(err)
	}
	none.filter(context.Background(), b, nil)
	other := newContractList("c", (&agreedPlane{rules: allowed("aside", "x")}).call)
	_ = other.first(context.Background())
	tb := b.Tables["s.t"]
	b.Tables = map[string]*TableBatch{"s.other": tb}
	other.filter(context.Background(), b, nil)
	if len(tb.Events) != 1 || len(b.aside) != 0 || len(other.counts) != 0 {
		t.Fatal(tb.Events, b.aside, other.counts)
	}
}

func TestContractHoldsUntilSomebodyDecides(t *testing.T) {
	a := &agreedPlane{rules: allowed("hold", "new"), schemas: map[string]bool{}}
	r := agreedRun(t, a)
	a.onWait = func() { a.rules = allowed("warn", "new") }
	r.live(change{"INSERT", 1, "new"}, change{"INSERT", 2, "bad"})
	r.want("after the decision", map[string]string{"1": "new", "2": "bad"})
	if len(a.reports) != 2 || !strings.Contains(a.reports[0], `"waiting":[{"contract_id":"k","rule_id":"allowed:val","rows":1}]`) {
		t.Fatal(a.reports)
	}
}

// The whole pipeline, see live_test.go.
func TestLiveContracts(t *testing.T) {
	at := os.Getenv("LAKE_TEST_REDIS")
	if at == "" {
		t.Skip("LAKE_TEST_REDIS is not set")
	}
	conn := fmt.Sprintf("agreed%d", time.Now().UnixNano())
	a := &agreedPlane{rules: allowed("hold", "new")}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/destination"):
			_, _ = w.Write([]byte(os.Getenv("LAKE_TEST_SETTINGS")))
		case strings.Contains(r.URL.Path, "/contracts/"):
			var in, out any
			_ = json.NewDecoder(r.Body).Decode(&in)
			_ = a.call(r.Context(), r.Method, r.URL.Path, in, &out)
			raw, _ := json.Marshal(out)
			_, _ = w.Write([]byte(strings.Replace(string(raw), `"s.t"`, `"`+conn+`.t"`, 1)))
		default:
			_, _ = w.Write([]byte(`{"valid_for_seconds":300,"tables":{}}`))
		}
	}))
	defer srv.Close()
	t.Setenv("CONTROL_PLANE_URL", srv.URL)
	opt, err := redis.ParseURL(at)
	if err != nil {
		t.Fatal(err)
	}
	ctx, rdb := t.Context(), redis.NewClient(opt)
	cfg := loadConfig()
	cfg.StreamPrefix, cfg.MaxWait, cfg.Buckets = "test:stream:", 100*time.Millisecond, 2
	key := cfg.StreamPrefix + conn
	add := func(raw string) {
		t.Helper()
		if err := rdb.XAdd(ctx, &redis.XAddArgs{Stream: key, Values: []any{"task", strings.ReplaceAll(raw, `"dest_schema":"s"`, `"dest_schema":"`+conn+`"`)}}).Err(); err != nil {
			t.Fatal(err)
		}
	}
	left := func() int64 { return rdb.XLen(ctx, key).Val() }
	decided := time.Now()
	a.onWait = func() {
		if left() != 1 {
			t.Error("the message must still be in Redis")
		}
		decided = time.Now()
		a.rules, a.onWait = allowed("aside", "new"), nil
	}
	add(message(t, []change{{"INSERT", 1, "new"}, {"INSERT", 2, "bad"}}))
	go runConnection(ctx, rdb, cfg, newControlPlane(), "sink-1", conn)
	wait := func(most time.Duration) {
		t.Helper()
		for end := time.Now().Add(most); left() > 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("the sink did not finish")
			}
		}
	}
	wait(40 * time.Second)
	if took := time.Since(decided); took > contractsWait+5*time.Second {
		t.Fatal("too long after the decision: ", took)
	}
	letters := rdb.XRange(ctx, "fusion:sink:dead:"+conn, "-", "+").Val()
	if len(letters) != 1 || !strings.Contains(fmt.Sprint(letters[0].Values["reason"]), "val has a value that is not allowed") {
		t.Fatal(letters)
	}
	settings, err := loadSettings(ctx, cfg, newControlPlane(), conn)
	if err != nil {
		t.Fatal(err)
	}
	cat, err := OpenCatalog(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := contentsOf(t, &Writer{cat: cat}, conn); len(got) != 1 || got["1"] != "new" {
		t.Fatal(got)
	}
	if !slices.ContainsFunc(a.reports, func(r string) bool { return strings.Contains(r, `"rule_id":"allowed:val"`) }) {
		t.Fatal(a.reports)
	}
}
