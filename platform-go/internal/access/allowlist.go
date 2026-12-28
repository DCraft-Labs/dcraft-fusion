package access

import (
	"strings"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

// allowList limits an agent with at least one "allow" policy to what those policies cover
// together. For people, "allow" changes nothing.
//
// The engine asks about one policy at a time, so one policy speaks for the whole list: the
// first of its mode. The others report only that they were used.
func allowList(in policy.Input) *contract.Finding {
	var out *contract.Finding
	ids := []policy.Identity{in.Caller}
	if in.OnBehalf != nil {
		ids = append(ids, *in.OnBehalf)
	}
	for _, id := range ids {
		if !id.Agent || !policy.CoversSubject(in.Policy.Scope, id) {
			continue
		}
		grants, first := grantsOf(in, id)
		if missing := uncovered(in, grants); missing != "" {
			if first {
				return &contract.Finding{Effect: contract.Deny,
					Reason: missing + " is not in the allow list of " + id.Key}
			}
			continue
		}
		if uses(in) {
			out = &contract.Finding{Effect: contract.Allow, Reason: "in the allow list of " + id.Key}
		}
	}
	return out
}

// grantsOf returns the agent's allow policies. A policy that is only watched never widens
// what an enforced one allows; the other way round, watching shows the final result.
func grantsOf(in policy.Input, id policy.Identity) (grants []contract.Policy, first bool) {
	seenMode := false
	for _, p := range in.State.Policies {
		if p.Module != contract.ModuleAccess || p.Rule.Effect != "allow" || !policy.CoversSubject(p.Scope, id) {
			continue
		}
		if p.Mode == in.Policy.Mode && !seenMode {
			seenMode, first = true, p.ID == in.Policy.ID
		}
		if p.Mode == contract.ModeEnforce || p.Mode == in.Policy.Mode {
			grants = append(grants, p)
		}
	}
	return grants, first
}

// uncovered names the first thing the question needs that no grant covers.
func uncovered(in policy.Input, grants []contract.Policy) string {
	q := in.Question
	usable := make([]contract.Policy, 0, len(grants))
	for _, g := range grants {
		if grantsEngine(g.Scope, q.Engine) {
			usable = append(usable, g)
		}
	}
	if q.Tool != "" && !anyGrant(usable, func(g contract.Policy) bool { return policy.CoversTool(g.Scope, q.Tool) }) {
		return "the tool " + q.Tool
	}
	for _, t := range q.Tables {
		ref := strings.ToLower(t.Ref)
		if missing := uncoveredTable(in.State, usable, contract.Table{Ref: ref, Columns: t.Columns}, q.Tool); missing != "" {
			return missing
		}
	}
	return ""
}

func uncoveredTable(s *policy.State, grants []contract.Policy, t contract.Table, tool string) string {
	var limited []contract.Policy
	for _, g := range grants {
		if !coversTable(g.Scope, t.Ref, tool) {
			continue
		}
		if !limitsColumns(g.Rule) || isToolResult(t.Ref) {
			return ""
		}
		limited = append(limited, g)
	}
	if len(limited) == 0 {
		return t.Ref
	}
	columns := t.Columns
	if columns == nil {
		var measured bool
		if columns, measured = KnownColumns(s, t.Ref); !measured {
			return "every column of " + t.Ref
		}
	}
	for _, c := range columns {
		c = strings.ToLower(c)
		if !anyGrant(limited, func(g contract.Policy) bool { return grantsColumn(s, g.Rule, t.Ref, c) }) {
			return t.Ref + "." + c
		}
	}
	return ""
}

// grantsColumn is false for a tag rule on a column nobody checked: it cannot be shown to match.
func grantsColumn(s *policy.State, r contract.Rule, ref, column string) bool {
	h := Match(s, r.Tags, r.Columns, contract.Table{Ref: ref, Columns: []string{column}})
	return len(h.Matched) > 0
}

// grantsEngine is stricter than policy.CoversEngine: a grant for some engines does not cover
// a question that names none.
func grantsEngine(sc contract.Scope, engine string) bool {
	return len(sc.Engines) == 0 || (engine != "" && policy.CoversEngine(sc, engine))
}

// uses reports whether this policy itself covers part of the question.
func uses(in policy.Input) bool {
	q, sc := in.Question, in.Policy.Scope
	if !grantsEngine(sc, q.Engine) {
		return false
	}
	if q.Tool != "" && policy.CoversTool(sc, q.Tool) {
		return true
	}
	for _, t := range q.Tables {
		if coversTable(sc, strings.ToLower(t.Ref), q.Tool) {
			return true
		}
	}
	return false
}

func anyGrant(grants []contract.Policy, ok func(contract.Policy) bool) bool {
	for _, g := range grants {
		if ok(g) {
			return true
		}
	}
	return false
}
