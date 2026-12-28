package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/access"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cost"
	"dcraft/platform/internal/policy"
)

func fluxServer(t *testing.T, mode string) (*policy.Engine, http.Handler) {
	t.Helper()
	size, limit := int64(1000), int64(100)
	e := policy.NewEngine(time.Hour)
	cost.Register(e)
	access.Register(e)
	e.Load(contract.Bundle{
		Policies: []contract.Policy{
			{ID: "size", Version: 2, Module: "cost", Mode: mode, Rule: contract.Rule{MaxBytesPerQuery: &limit},
				Scope: contract.Scope{Subjects: []string{"*"}, Tables: []string{"*"}}},
			{ID: "mail", Version: 1, Module: "access", Mode: mode,
				Rule:  contract.Rule{Effect: "mask", Columns: []string{"email"}, MaskType: "REDACT"},
				Scope: contract.Scope{Subjects: []string{"*"}, Tables: []string{"lake.t"}}},
		},
		Tables: map[string]contract.TableInfo{"lake.t": {Stats: &contract.TableStats{Bytes: &size,
			MeasuredAt: time.Now(), ColumnBytes: map[string]int64{"id": 10, "email": 990}}}},
		Users: []contract.User{{ID: "u1", Username: "ann", Email: "ann@example.com"}},
	})
	return e, routes(e, "secret")
}

func call(t *testing.T, h http.Handler, path, body string, out any) int {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}
	return w.Code
}

const annSays = `"groups":[],"attributes":{"sub":"u1"}`

func TestGuardAnswers(t *testing.T) {
	for _, c := range []struct{ name, mode, body, action, code string }{
		{"over", "enforce", `{` + annSays + `,"sql":"SELECT * FROM iceberg.lake.t","engine_type":"trino"}`, "deny", "COST_POLICY"},
		{"under", "enforce", `{` + annSays + `,"sql":"SELECT id FROM lake.t","engine_type":"trino"}`, "allow", ""},
		{"watched", "watch", `{` + annSays + `,"sql":"SELECT * FROM lake.t","engine_type":"trino"}`, "warn", "COST_POLICY_WATCH"},
		{"nobody known", "enforce", `{"user":"ann","sql":"SELECT * FROM lake.t","engine_type":"trino"}`, "deny", "COST_POLICY"},
		{"not certain", "enforce", `{` + annSays + `,"sql":"SELECT * FROM lake.nope","engine_type":"trino"}`, "warn", "COST_NOT_CERTAIN"},
		{"cache trial", "enforce", `{` + annSays + `,"sql":"SELECT * FROM lake.t","engine_type":"cache"}`, "allow", ""},
		{"only translated", "enforce", `{` + annSays + `,"translated_sql":"SELECT * FROM lake.t","engine_type":"duckdbHttp"}`, "deny", "COST_POLICY"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, h := fluxServer(t, c.mode)
			var a guardAnswer
			if code := call(t, h, "/v1/queryflux/guard", c.body, &a); code != http.StatusOK {
				t.Fatal(code)
			}
			if a.Action != c.action || a.Code != c.code {
				t.Fatalf("got %+v", a)
			}
			if c.action == "deny" && (!strings.HasPrefix(a.Reason, "Cost rule: ") || a.Metadata["policy"] != "size@2") {
				t.Fatalf("got %+v", a)
			}
		})
	}
}

func TestGuardLetsQueriesRunWithoutRules(t *testing.T) {
	h := routes(policy.NewEngine(time.Hour), "secret")
	var a guardAnswer
	if call(t, h, "/v1/queryflux/guard", `{"sql":"SELECT * FROM lake.t","engine_type":"trino"}`, &a); a.Action != "allow" {
		t.Fatalf("cost must fail open, got %+v", a)
	}
	var out struct {
		Result struct{ Resources []accessDecision }
	}
	call(t, h, "/v1/data/queryflux/access", `{"input":{"action":{"operation":"table.select","resources":[{"schema":"lake","table":"t"}]}}}`, &out)
	if len(out.Result.Resources) != 1 || out.Result.Resources[0].Allow {
		t.Fatalf("access must fail closed, got %+v", out)
	}
}

func TestGuardRefusesBadRequests(t *testing.T) {
	_, h := fluxServer(t, "enforce")
	if code := call(t, h, "/v1/queryflux/guard", `{"sql":`, nil); code != http.StatusBadRequest {
		t.Error(code)
	}
	if code := call(t, h, "/v1/queryflux/guard", `{"sql":"`+strings.Repeat("x", maxBody)+`"}`, nil); code != http.StatusBadRequest {
		t.Error("a body that is too large must be refused, got", code)
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/queryflux/guard", strings.NewReader(`{}`))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Error("no token must be refused, got", w.Code)
	}
}

func TestAccessAnswersEveryTable(t *testing.T) {
	_, h := fluxServer(t, "enforce")
	var out struct {
		Result struct{ Resources []accessDecision }
	}
	ask := func(identity, operation string) []accessDecision {
		call(t, h, "/v1/data/queryflux/access", `{"input":{"identity":{`+identity+`},"action":{"operation":"`+operation+`","resources":[
			{"catalog":"iceberg","schema":"lake","table":"t","columns":["id","email"]},{"table":"t"}]},"context":{"engine":"trino"}}}`, &out)
		return out.Result.Resources
	}
	got := ask(annSays, "table.select")
	if len(got) != 2 || !got[0].Allow || got[0].Table != "iceberg.lake.t" || len(got[0].ColumnMasks) != 1 {
		t.Fatalf("got %+v", got)
	}
	if got[1].Allow {
		t.Error("a table without its schema cannot be checked, so it must be refused")
	}
	for _, d := range ask(`"user":"ann"`, "table.select") {
		if d.Allow {
			t.Error("the user field is what the client wrote, it proves nothing")
		}
	}
	for _, d := range ask(annSays, "table.insert") {
		if d.Allow {
			t.Error("only reading is allowed")
		}
	}
}
