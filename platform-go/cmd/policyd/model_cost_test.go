package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/access"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cost"
	"dcraft/platform/internal/policy"
)

// testdata/model-usage.otlp is what agentgateway 1.8.1 sent with our models.yaml for one call by "ana" of the
// model gpt-x: 1000 tokens in, 400 of them cached, and 50 out.
func TestModelBudgetEndToEnd(t *testing.T) {
	limit := 0.001
	e := policy.NewEngine(time.Hour)
	cost.Register(e)
	access.Register(e)
	e.Load(contract.Bundle{
		Policies: []contract.Policy{{ID: "b", Version: 1, Module: "cost", Mode: "enforce", Rule: contract.Rule{DailyUSDBudget: &limit},
			Scope: contract.Scope{Subjects: []string{"*"}, Tables: []string{"*"}}}},
		Options: map[string]json.RawMessage{"cost": json.RawMessage(`{"engines":{"model:gpt-x":{"usd_per_million_input":1,"usd_per_million_output":8}}}`)},
		Users:   []contract.User{{ID: "u-model", Username: "ana"}},
	})
	h := routes(e, "secret")
	ask := func() (int, string) {
		body, _ := json.Marshal(map[string]any{"who": map[string]any{"sub": "ana"}, "method": "POST", "path": "/v1/chat/completions",
			"body": `{"model":"gpt-x","messages":[{"role":"user","content":"hi"}]}`})
		r := httptest.NewRequest(http.MethodPost, "/v1/models/request", bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if code, body := ask(); code != http.StatusOK {
		t.Fatal(code, body)
	}
	raw, err := os.ReadFile("testdata/model-usage.otlp")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("secret prompt")) {
		t.Fatal("the gateway must not send prompts here")
	}
	send := func(raw []byte, token string) int {
		r := httptest.NewRequest(http.MethodPost, "/v1/models/usage", bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if send(raw, "wrong") != http.StatusUnauthorized || send([]byte("nonsense"), "secret") != http.StatusBadRequest {
		t.Fatal("must be refused")
	}
	if code, _ := ask(); code != http.StatusOK {
		t.Fatal("what was refused must not count")
	}
	if code := send(raw, "secret"); code != http.StatusOK { // $0.0014
		t.Fatal(code)
	}
	if code, body := ask(); code != http.StatusForbidden || !strings.Contains(body, "daily budget") {
		t.Fatal(code, body)
	}
}
