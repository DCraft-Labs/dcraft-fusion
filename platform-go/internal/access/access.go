// Package access applies who-may-see-what rules to queries and agent tools (#5).
package access

import (
	"strings"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

// Register adds this module's evaluator.
func Register(e *policy.Engine) { e.Register(contract.ModuleAccess, Evaluate) }

var effects = map[string]contract.Effect{
	"allow": contract.Allow, "mask": contract.Mask, "filter": contract.Filter, "deny": contract.Deny,
}

// Evaluate applies one access policy. The engine calls it when the policy covers the caller
// or the person behind it, so a rule on either one limits both.
func Evaluate(in policy.Input) *contract.Finding {
	effect, ok := effects[in.Policy.Rule.Effect]
	if !ok {
		return &contract.Finding{Effect: contract.Deny, Reason: "this access rule has an unknown effect"}
	}
	if effect == contract.Allow {
		return allowList(in)
	}
	var out *contract.Finding
	if f := toolRule(in, effect); f != nil {
		out = f
	}
	for _, t := range in.Question.Tables {
		if f := tableRule(in, effect, t); f != nil {
			out = join(out, f)
		}
	}
	return out
}

// toolRule applies a rule without tags or columns to the tool itself.
func toolRule(in policy.Input, effect contract.Effect) *contract.Finding {
	q := in.Question
	if q.Tool == "" || limitsColumns(in.Policy.Rule) || !policy.CoversTool(in.Policy.Scope, q.Tool) {
		return nil
	}
	if effect == contract.Deny {
		return &contract.Finding{Effect: contract.Deny, Reason: "the tool " + q.Tool + " is not allowed"}
	}
	return &contract.Finding{Effect: contract.Deny,
		Reason: "rows of the tool " + q.Tool + " cannot be filtered, so it is not allowed"}
}

func tableRule(in policy.Input, effect contract.Effect, t contract.Table) *contract.Finding {
	rule, ref := in.Policy.Rule, strings.ToLower(t.Ref)
	if !coversTable(in.Policy.Scope, ref, in.Question.Tool) {
		if IsKnown(in.State, ref) || len(in.Policy.Scope.Tables) == 0 {
			return nil
		}
		return &contract.Finding{Effect: contract.Deny, Reason: ref +
			" is not known here, so it could be a view of a table that this rule limits. Scan it or tag its columns first"}
	}
	f := &contract.Finding{Effect: effect}
	hit := Match(in.State, rule.Tags, rule.Columns, contract.Table{Ref: ref, Columns: t.Columns})
	if limitsColumns(rule) {
		if hit.Empty() {
			return nil
		}
		f.Reason = ref + ": " + hit.Reason()
	} else {
		f.Reason = ref + " is limited by this rule"
	}
	switch effect {
	case contract.Mask:
		if hit.Unlisted {
			f.Effect = contract.Deny
			f.Reason += ". They cannot be masked without knowing their names"
			return f
		}
		f.Masks = Masks(ref, hit.Columns(), rule.MaskType)
	case contract.Filter:
		if rule.RowFilter == "" {
			f.Effect, f.Reason = contract.Deny, "this filter rule has no filter"
			return f
		}
		f.Filters = []contract.RowFilter{{Table: ref, Expression: rule.RowFilter}}
	}
	return f
}

// Masks hides columns of one table. An empty kind means REDACT.
func Masks(ref string, columns []string, kind string) []contract.ColumnMask {
	if kind == "" {
		kind = "REDACT"
	}
	out := make([]contract.ColumnMask, 0, len(columns))
	for _, c := range columns {
		out = append(out, contract.ColumnMask{Table: ref, Column: c, Type: kind})
	}
	return out
}

func limitsColumns(r contract.Rule) bool { return len(r.Tags) > 0 || len(r.Columns) > 0 }

func coversTable(sc contract.Scope, ref, tool string) bool {
	return policy.CoversTable(sc, ref) || (isToolResult(ref) && policy.CoversTool(sc, tool))
}

func join(a, b *contract.Finding) *contract.Finding {
	if a == nil {
		return b
	}
	if b.Effect > a.Effect {
		a.Effect = b.Effect
		a.Reason = b.Reason + "; " + a.Reason
	} else {
		a.Reason += "; " + b.Reason
	}
	a.Masks = append(a.Masks, b.Masks...)
	a.Filters = append(a.Filters, b.Filters...)
	return a
}
