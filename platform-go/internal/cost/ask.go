package cost

import (
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

// Caller is a person, or an agent and the person behind it.
type Caller struct{ Who, OnBehalfOf string }

// Decide charges the query once, to the first caller and the person behind it. The other
// agents of a chain are asked first: one that is over its limit stops the query, uncharged.
func Decide(e *policy.Engine, engine, sql string, callers []Caller) contract.Answer {
	q := contract.Question{Action: "query", Engine: engineName(engine), SQL: sql}
	for i := len(callers) - 1; i > 0; i-- {
		q.Who, q.OnBehalfOf = callers[i].Who, callers[i].OnBehalfOf
		if e.Check(q, contract.ModuleCost).Decision == contract.Deny.String() {
			return e.Decide(q, contract.ModuleCost) // again, to record who was stopped
		}
	}
	q.Who, q.OnBehalfOf = callers[0].Who, callers[0].OnBehalfOf
	return e.Decide(q, contract.ModuleCost)
}

// Refusal says why a cost rule stops this query, or "" when none does. It is for a gateway
// that sees the SQL before QueryFlux does, because QueryFlux hides the reason from Trino
// clients. A refusal is recorded here, since the query then never reaches QueryFlux. A query
// that may run is neither recorded nor charged: QueryFlux asks about it again.
func Refusal(e *policy.Engine, engine, sql string, callers []Caller) string {
	q := contract.Question{Action: "query", Engine: engineName(engine), SQL: sql}
	for _, c := range callers {
		q.Who, q.OnBehalfOf = c.Who, c.OnBehalfOf
		if a := e.Check(q, contract.ModuleCost); a.Decision == contract.Deny.String() {
			return "Cost rule: " + e.Decide(q, contract.ModuleCost).Reason
		}
	}
	return ""
}

// Tables lists the tables a query reads that we know, as schema.table.
func Tables(state *policy.State, engine, sql string) (out []string) {
	for _, r := range estimates.estimate(state, engineName(engine), sql).Reads {
		if _, known := state.TableRegions[r.Table]; known {
			out = append(out, r.Table)
		}
	}
	return out
}
