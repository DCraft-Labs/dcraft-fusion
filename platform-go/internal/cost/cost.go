// Package cost estimates what a query will read and spend, and applies the cost rules.
//
// # Why our own SQL scanner
//
// Checked on 2026-12-24 with 35 queries in the Trino, Snowflake, Databricks and DuckDB dialects:
//
//   - GoSQLX v1.18 read 25 of 35. It has no Trino or Databricks dialect.
//   - bytebase/omni reads Trino and Snowflake, but gives only table names for Databricks,
//     has no tagged release and needs a newer Go than this module.
//   - The Go bindings of sqlglot-like libraries need a native library, which our static
//     image does not have.
//
// An estimate needs little: tables, columns, stars, filters, joins. The scanner finds those
// in every dialect the same way, and checks each name against the columns we have measured.
// It also removes literals from SQL, which must work on text no parser accepts.
//
// # What an estimate is
//
// Size of the columns read, times the share of partitions the filters leave, from the
// measured sizes of the lake files. It is "high" when nothing had to be guessed, and rules
// block only then. What it does not see: files and row groups an engine skips by their
// min/max values, data already cached, and views (they have no statistics, so "low").
package cost

import (
	"encoding/json"
	"net/http"
	"strings"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

const (
	maxRequest = 16 << 20
	maxBatch   = 1000
)

var (
	estimates  = &estimator{}
	spending   = newLedger()
	partitions = newPartitionStore()
)

func Register(e *policy.Engine) { e.Register(contract.ModuleCost, evaluate) }

// Routes adds the two questions the control plane asks. Neither is recorded or charged.
func Routes(mux *http.ServeMux, e *policy.Engine) {
	mux.HandleFunc("POST /v1/cost/estimate", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			customer
			SQL    string `json:"sql"`
			Engine string `json:"engine"`
		}
		if state := ready(w, r, e, &in); state != nil && in.owns(w, state) {
			reply(w, estimates.estimate(state, engineName(in.Engine), in.SQL))
		}
	})
	mux.HandleFunc("POST /v1/cost/analyze", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			customer
			Engine  string   `json:"engine"`
			Queries []string `json:"queries"`
		}
		state := ready(w, r, e, &in)
		if state == nil || !in.owns(w, state) {
			return
		}
		if len(in.Queries) > maxBatch {
			http.Error(w, "too many queries in one request", http.StatusRequestEntityTooLarge)
			return
		}
		out := make([]Described, len(in.Queries))
		for i, sql := range in.Queries {
			out[i] = describe(state, engineName(in.Engine), sql)
		}
		reply(w, map[string]any{"queries": out})
	})
}

// Described is a query from the history without its literals.
type Described struct {
	Shape       string      `json:"shape"`
	Fingerprint string      `json:"fingerprint"`
	Exact       string      `json:"exact"` // fingerprint with the literals: same text, same value
	Readable    bool        `json:"readable"`
	Tables      []TableRead `json:"tables"`
}

func describe(state *policy.State, engine, sql string) Described {
	tokens, _ := tokenize(sql, syntaxOf(engine))
	shape, print := shapeOf(tokens)
	est := estimates.estimate(state, engine, sql)
	return Described{Shape: shape, Fingerprint: print, Exact: exactPrint(tokens), Readable: est.clear, Tables: est.Reads}
}

func engineName(s string) string {
	s = strings.ToLower(s)
	if s == "duckdbhttp" {
		return "duckdb"
	}
	return s
}

func ready(w http.ResponseWriter, r *http.Request, e *policy.Engine, into any) *policy.State {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequest)).Decode(into); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return nil
	}
	state := e.State()
	if state == nil {
		http.Error(w, "no rules or table statistics are loaded", http.StatusServiceUnavailable)
	}
	return state
}

// customer is part of each request, because one policyd holds the tables of one customer.
type customer struct {
	BankID string `json:"bank_id"`
}

func (c customer) owns(w http.ResponseWriter, state *policy.State) bool {
	own := ""
	if state.BankID != nil {
		own = *state.BankID
	}
	if c.BankID != own {
		http.Error(w, "this policy service belongs to another customer", http.StatusConflict)
		return false
	}
	return true
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// ReadsLikeTrino reports whether an engine quotes text and names as Trino does.
func ReadsLikeTrino(engine string) bool { return syntaxOf(engine) == syntax{} }

// Doubt says why a query could not be estimated with confidence, or "".
func Doubt(state *policy.State, engine, sql string) string {
	est := estimates.estimate(state, engineName(engine), sql)
	if est.sure() {
		return ""
	}
	return "its size is not sure, so a cost limit may not have been applied: " + strings.Join(est.Reasons, "; ")
}
