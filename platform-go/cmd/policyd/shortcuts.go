package main

import (
	"strings"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
	"dcraft/platform/internal/residency"
)

// sameOnBoth: QueryFlux asked the rules about Trino. A query may run on DuckDB instead only when
// no rule and no place would have made a difference.
func sameOnBoth(state *policy.State, tables []string) string {
	for _, p := range state.Policies {
		if p.Module != contract.ModuleCost && p.Mode != contract.ModeOff &&
			policy.CoversEngine(p.Scope, "trino") != policy.CoversEngine(p.Scope, "duckdb") {
			return "a rule names only one of the two engines"
		}
	}
	if !strings.EqualFold(residency.RegionOf(state, "trino"), residency.RegionOf(state, "duckdb")) {
		return "the two engines are in different regions"
	}
	return ""
}
