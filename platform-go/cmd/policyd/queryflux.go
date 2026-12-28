package main

import (
	"cmp"
	"net/http"
	"slices"
	"strings"

	"dcraft/platform/internal/access"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cost"
	"dcraft/platform/internal/policy"
	"dcraft/platform/internal/residency"
)

// Adapters for QueryFlux 0.4.0, written from its source (commit 7f588e6).

// verified is the part of a QueryFlux message that comes from the checked login. The "user"
// field next to it is whatever the client wrote in X-Trino-User, so it is never read.
type verified struct {
	Groups     []string       `json:"groups"`
	Attributes map[string]any `json:"attributes"` // claims listed in auth.oidc.attributeClaims
}

// callers names everyone who must be allowed: the person, or each agent acting for them. It
// is empty when the login does not say.
func (v verified) callers(s *policy.State) []access.Caller {
	if len(v.Attributes) > 0 {
		return access.Person(s, access.ClaimsFrom(v.Attributes))
	}
	// Password logins of QueryFlux have no claims; its config gives each a group of its own.
	for _, g := range v.Groups {
		if name, found := strings.CutPrefix(g, "user:"); found && name != "" {
			return []access.Caller{{Who: name}}
		}
	}
	return nil
}

// engineOf gives our name of a QueryFlux engine. "cache" is a trial question before the
// result cache is used, not an engine.
func engineOf(name string) (engine string, trial bool) {
	switch name = strings.ToLower(name); name {
	case "duckdbhttp":
		return "duckdb", false
	case "cache":
		return "", true
	}
	return name, false
}

type guardRequest struct {
	verified
	SQL           string `json:"sql"`            // as the client wrote it
	TranslatedSQL string `json:"translated_sql"` // as the engine will get it, masks and filters included
	EngineType    string `json:"engine_type"`
}

type guardAnswer struct {
	Action   string            `json:"action"` // allow | warn | deny
	Reason   string            `json:"reason,omitempty"`
	Code     string            `json:"code,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"` // any other value type voids the answer
}

// queryfluxGuard is the http_webhook guardrail: it sees the SQL text and decides on cost.
func queryfluxGuard(e *policy.Engine, w http.ResponseWriter, r *http.Request) {
	var in guardRequest
	if !read(w, r, &in) {
		return
	}
	engine, trial := engineOf(in.EngineType)
	state := e.State()
	if trial || state == nil {
		write(w, guardAnswer{Action: "allow"})
		return
	}
	// What the client wrote shows SELECT * and missing filters as they are; rewriting for
	// masks hides them. Where the client or the engine quotes differently from Trino, only the
	// text for the engine can be read.
	sql := in.SQL
	client := cmp.Or(r.URL.Query().Get("client"), "trino")
	if sql == "" || (in.TranslatedSQL != "" && !(cost.ReadsLikeTrino(client) && cost.ReadsLikeTrino(engine))) {
		sql = in.TranslatedSQL
	}
	var callers []cost.Caller
	for _, c := range in.callers(state) {
		callers = append(callers, cost.Caller(c))
	}
	if len(callers) == 0 {
		callers = []cost.Caller{{Who: "unverified"}} // one shared account, so a new name gives no new budget
	}
	a := cost.Decide(e, engine, sql, callers)
	out := guardAnswer{Action: "allow"}
	switch {
	case a.Decision == contract.Deny.String():
		out = guardAnswer{"deny", "Cost rule: " + a.Reason, "COST_POLICY", map[string]string{"policy": a.Policy}}
	case len(a.Watched) > 0:
		first := a.Watched[0]
		out = guardAnswer{"warn", first.Reason, "COST_POLICY_WATCH", map[string]string{"policy": first.Policy}}
	default:
		if why := cost.Doubt(state, engine, sql); why != "" {
			out = guardAnswer{Action: "warn", Reason: why, Code: "COST_NOT_CERTAIN"}
		}
	}
	write(w, out)
}

type accessRequest struct {
	Input struct {
		Identity verified `json:"identity"`
		Action   struct {
			Operation string           `json:"operation"`
			Resources []accessResource `json:"resources"`
		} `json:"action"`
		Context struct {
			Engine       string `json:"engine"`
			ClusterGroup string `json:"clusterGroup"`
		} `json:"context"`
	} `json:"input"`
}

// accessResource: catalog and schema are missing when the query did not write them. Columns
// is null when QueryFlux does not know them, which includes every query with a star.
type accessResource struct {
	Catalog string   `json:"catalog"`
	Schema  string   `json:"schema"`
	Table   string   `json:"table"`
	Columns []string `json:"columns"`
}

// accessDecision names its table in full. QueryFlux matches a bare name only when it is
// unique in the query, and then refuses the rest, so "name" is not sent.
type accessDecision struct {
	Table       string           `json:"table"`
	Allow       bool             `json:"allow"`
	Reason      string           `json:"reason,omitempty"`
	RowFilters  []map[string]any `json:"rowFilters,omitempty"`
	ColumnMasks []map[string]any `json:"columnMasks,omitempty"`
}

// queryfluxAccess speaks the OPA shape: tables and columns, no SQL. It decides on access
// and residency, one table at a time, because each needs its own masks and filters. Every
// table gets an answer: QueryFlux refuses the ones that are missing.
func queryfluxAccess(e *policy.Engine, w http.ResponseWriter, r *http.Request) {
	var in accessRequest
	if !read(w, r, &in) {
		return
	}
	state := e.State()
	var callers []access.Caller
	if state != nil {
		callers = in.Input.Identity.callers(state)
	}
	decisions := make([]accessDecision, 0, len(in.Input.Action.Resources))
	for _, res := range in.Input.Action.Resources {
		d := accessDecision{Table: res.fullName()}
		switch {
		case state == nil:
			d.Reason = "access rules are not available"
		case in.Input.Action.Operation != "table.select":
			d.Reason = "only reading is allowed through this gateway"
		case len(callers) == 0:
			d.Reason = "the login does not say who is asking"
		case res.Table == "" || res.Schema == "":
			d.Reason = "write the table as schema.table, so that its rules can be checked"
		default:
			a := decideTable(e.Decide, state, in.Input.Context.Engine, in.Input.Context.ClusterGroup, res, callers)
			d.Allow, d.Reason = a.Decision != contract.Deny.String(), a.Reason
			if d.Allow {
				d.RowFilters, d.ColumnMasks = rowFilters(a.Filters), columnMasks(a.Masks)
			}
		}
		decisions = append(decisions, d)
	}
	write(w, map[string]any{"result": map[string]any{"resources": decisions}})
}

// decideTable asks the rules about one table, and whether this engine may read it from where it is.
func decideTable(decide access.Decide, state *policy.State, engineType, group string, res accessResource, callers []access.Caller) contract.Answer {
	engine, _ := engineOf(engineType)
	place := residency.PlaceOf(state, engine, group)
	t := contract.Table{Ref: strings.ToLower(res.Schema + "." + res.Table), Columns: res.Columns}
	a := access.DecideAll(decide, contract.Question{Action: "query", Engine: engine, Place: place, Tables: []contract.Table{t}},
		callers, contract.ModuleAccess, contract.ModuleResidency)
	deny := contract.Deny.String()
	switch why, enforced := residency.Across(state, place, t); {
	case why == "" || a.Decision == deny:
	case enforced:
		return contract.Answer{Decision: deny, Reason: why}
	default:
		a.Watched = append(a.Watched, contract.Watched{Decision: deny, Reason: why})
	}
	return a
}

func (r accessResource) fullName() string {
	parts := slices.DeleteFunc([]string{r.Catalog, r.Schema, r.Table}, func(s string) bool { return s == "" })
	return strings.Join(parts, ".")
}

// rowFilters: QueryFlux joins them with AND.
func rowFilters(in []contract.RowFilter) (out []map[string]any) {
	for _, f := range in {
		out = append(out, map[string]any{"expression": f.Expression})
	}
	return out
}

// columnMasks expects one mask for each column, as access.DecideAll returns them: QueryFlux
// applies only one.
func columnMasks(in []contract.ColumnMask) (out []map[string]any) {
	for _, m := range in {
		out = append(out, map[string]any{"column": m.Column, "type": m.Type})
	}
	return out
}
