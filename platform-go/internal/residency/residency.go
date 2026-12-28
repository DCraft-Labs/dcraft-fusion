// Package residency keeps tagged data inside its allowed regions (#9).
package residency

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"
	"sync/atomic"

	"dcraft/platform/internal/access"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

// Register adds this module's evaluator.
func Register(e *policy.Engine) { e.Register(contract.ModuleResidency, Evaluate) }

type engineRegion struct {
	Engine string `json:"engine"`
	Region string `json:"region"`
}

// regions caches the parsed options of the rules in use: they are read on every question.
var regions atomic.Pointer[regionCache]

type regionCache struct {
	of *policy.State
	by map[string]string
}

// RegionOf returns where an engine, a tool server ("mcp:<server>") or an agent
// ("agent:<subject>") runs, from the options of the residency module. Empty means unknown.
// The control plane asks about a place itself, such as where a table is stored, as "region:<name>".
func RegionOf(s *policy.State, name string) string {
	if region, ok := strings.CutPrefix(name, "region:"); ok {
		return region
	}
	c := regions.Load()
	if c == nil || c.of != s {
		c = &regionCache{of: s, by: parseRegions(s.Options[contract.ModuleResidency])}
		regions.Store(c)
	}
	return c.by[strings.ToLower(name)]
}

// parseRegions leaves out what it cannot read: a missing region is refused, never guessed.
func parseRegions(options json.RawMessage) map[string]string {
	var in struct {
		Engines []engineRegion `json:"engines"`
	}
	by := map[string]string{}
	if len(options) == 0 || json.Unmarshal(options, &in) != nil {
		return by
	}
	for _, e := range in.Engines {
		if r := strings.TrimSpace(e.Region); r != "" {
			by[strings.ToLower(strings.TrimSpace(e.Engine))] = r
		}
	}
	return by
}

// Evaluate compares the places a question sends tagged data to with the allowed regions.
// Columns nobody checked count as tagged. A place without a known region is not allowed.
func Evaluate(in policy.Input) *contract.Finding {
	rule := in.Policy.Rule
	if len(rule.AllowedRegions) == 0 {
		return &contract.Finding{Effect: contract.Deny, Reason: "this residency rule allows no region"}
	}
	tags := rule.Tags
	if len(tags) == 0 {
		tags = []string{"personal"}
	}
	engine, destination := outside(in, rule.AllowedRegions)
	if engine == "" && destination == "" {
		return nil
	}
	f := &contract.Finding{}
	var reasons []string
	for _, t := range in.Question.Tables {
		ref := strings.ToLower(t.Ref)
		if !policy.CoversTable(in.Policy.Scope, ref) && !toolCovered(in, ref) {
			continue
		}
		hit := access.Match(in.State, tags, nil, contract.Table{Ref: ref, Columns: t.Columns})
		if hit.Empty() {
			continue
		}
		reasons = append(reasons, ref+": "+hit.Reason())
		// A mask runs inside the engine, after it has read the data. So it helps only when
		// the engine is in an allowed region and the reader is not. What goes to a language model
		// is masked by the gateway, before it leaves.
		if rule.Effect == "mask" && (engine == "" || strings.HasPrefix(in.Question.Engine, "model:")) && !hit.Unlisted {
			f.Effect = max(f.Effect, contract.Mask)
			f.Masks = append(f.Masks, access.Masks(ref, hit.Columns(), rule.MaskType)...)
			continue
		}
		f.Effect = contract.Deny
	}
	if len(reasons) == 0 {
		return nil
	}
	places := slices.DeleteFunc([]string{engine, destination}, func(s string) bool { return s == "" })
	f.Reason = strings.Join(places, " and ") + ", allowed: " + strings.Join(rule.AllowedRegions, ", ") +
		". " + strings.Join(reasons, "; ")
	return f
}

// outside describes the engine and the reader that are not in an allowed region.
func outside(in policy.Input, allowed []string) (engine, destination string) {
	q := in.Question
	if place := cmp.Or(q.Place, q.Engine); place == "" {
		engine = "the engine is not known"
	} else {
		engine = problem("the engine "+place, RegionOf(in.State, place), allowed)
	}
	if q.Region != "" {
		destination = problem("the destination", q.Region, allowed)
	}
	if in.Caller.Agent && destination == "" {
		destination = problem(in.Caller.Key, RegionOf(in.State, in.Caller.Key), allowed)
	}
	return engine, destination
}

func problem(what, region string, allowed []string) string {
	if region == "" {
		return "the region of " + what + " is not set"
	}
	if Allows(allowed, region) {
		return ""
	}
	return what + " runs in " + region
}

func toolCovered(in policy.Input, ref string) bool {
	return strings.HasPrefix(ref, "tool:") && policy.CoversTool(in.Policy.Scope, in.Question.Tool)
}
