package policy

import (
	"slices"
	"testing"
	"time"

	"dcraft/platform/internal/contract"
)

func TestMatch(t *testing.T) {
	for _, c := range []struct {
		pattern, value string
		want           bool
	}{
		{"*", "", true}, {"*", "a.b", true}, {"lake.*", "LAKE.People", true}, {"Lake.People", "lake.people", true},
		{"lake.*", "lakehouse.people", false}, {"lake.people", "lake.people2", false}, {"", "lake.people", false},
		{"*.people", "lake.people", true}, {"*.people", "lake.people_old", false}, {"lake.*_raw", "lake.orders_raw", true},
		{"a*b*c", "a--b--c", true}, {"a*b*c", "a--c--b", false}, {"ab*ba", "aba", false}, {"**", "x", true}, {"*x*", "axb", true},
		{"lake.p?ople", "lake.people", false}, {"lake.[a-z]*", "lake.people", false},
	} {
		if got := Match(c.pattern, c.value); got != c.want {
			t.Errorf("Match(%q, %q) = %v", c.pattern, c.value, got)
		}
	}
}

func TestWhoOwnsAName(t *testing.T) {
	s := NewState(contract.Bundle{
		Users: []contract.User{
			{ID: "u1", Username: "ana", Email: "bot@svc.example"}, // the address of an agent
			{ID: "u2", Username: "eve", Email: "ana"},             // the name of somebody else
			{ID: "u3", Username: "u1", Email: "same@example.com"}, // the id of somebody else
			{ID: "u4", Username: "Max", Email: "same@example.com"},
			{ID: "u5", Username: "max"}, {ID: "u6", Username: "MAX"},
			{ID: "u7", Username: "agent:helper"}, {ID: "u8", Username: "reports"},
		},
		Agents: []contract.Agent{{Subject: "bot@svc.example"}, {Subject: "helper"}, {Subject: "reports"}},
	})
	for who, want := range map[string]string{
		"ana": "user:u1", "ANA": "user:u1", "u1": "user:u1", "user:u1": "user:u1", "bot@svc.example": "agent:bot@svc.example",
		"same@example.com": "", "max": "", "u6": "user:u6", "agent:helper": "agent:helper", "helper": "agent:helper",
		"reports": "user:u8", "agent:reports": "agent:reports", "nobody": "", "": "", "role:admin": "", "*": "",
	} {
		got := s.Resolve(who)
		if got.Known != (want != "") || (want != "" && got.Key != want) {
			t.Errorf("%q is %+v, want %q", who, got, want)
		}
	}
}

func deny(id, mode string, scope contract.Scope) contract.Policy {
	return contract.Policy{ID: id, Version: 1, Module: contract.ModuleAccess, Mode: mode, Scope: scope, Rule: contract.Rule{Effect: "deny"}}
}

func engine(policies ...contract.Policy) *Engine {
	e := NewEngine(time.Hour)
	e.Register(contract.ModuleAccess, func(in Input) *contract.Finding {
		if in.Policy.Name == "broken" {
			panic("a bug")
		}
		return &contract.Finding{Effect: contract.Deny, Reason: "no"}
	})
	e.Load(contract.Bundle{Policies: policies, Users: []contract.User{{ID: "1", Username: "ana", Roles: []string{"analyst"}}},
		Agents: []contract.Agent{{Subject: "bot"}}})
	return e
}

func TestWhoARuleCovers(t *testing.T) {
	for name, c := range map[string]struct {
		subjects        []string
		who, onBehalfOf string
		want            string
	}{
		"everybody":                       {[]string{"*"}, "ana", "", "deny"},
		"the person":                      {[]string{"user:1"}, "ana", "", "deny"},
		"upper case":                      {[]string{"USER:1"}, "Ana", "", "deny"},
		"a role":                          {[]string{"role:Analyst"}, "ana", "", "deny"},
		"another role":                    {[]string{"role:analyst2"}, "ana", "", "allow"},
		"no subjects":                     {nil, "ana", "", "allow"},
		"the person behind an agent":      {[]string{"user:1"}, "agent:bot", "ana", "deny"},
		"the agent of a person":           {[]string{"agent:*"}, "agent:bot", "ana", "deny"},
		"a rule for agents, a person":     {[]string{"agent:*"}, "ana", "", "allow"},
		"unknown, rule for somebody else": {[]string{"user:2"}, "nobody", "", "deny"},
		"unknown person behind an agent":  {[]string{"user:2"}, "agent:bot", "nobody", "deny"},
		"no name at all":                  {[]string{"user:2"}, "", "", "deny"},
		"a name made like a role":         {[]string{"user:2"}, "role:analyst", "", "deny"},
	} {
		e := engine(deny("p", contract.ModeEnforce, contract.Scope{Subjects: c.subjects}))
		if a := e.Decide(contract.Question{Who: c.who, OnBehalfOf: c.onBehalfOf}, contract.ModuleAccess); a.Decision != c.want {
			t.Errorf("%s: %+v", name, a)
		}
	}
}

func TestFailures(t *testing.T) {
	all := contract.Scope{Subjects: []string{"*"}}
	q := contract.Question{Who: "ana"}
	broken := deny("p", contract.ModeEnforce, all)
	broken.Name = "broken"
	if a := engine(broken).Decide(q, contract.ModuleAccess); a.Decision != "deny" {
		t.Errorf("a rule that crashes: %+v", a)
	}
	foreign := deny("p", contract.ModeEnforce, all)
	foreign.Module = contract.ModuleResidency
	if a := engine(foreign).Decide(q, contract.ModuleResidency); a.Decision != "deny" {
		t.Errorf("a module without an evaluator: %+v", a)
	}
	old := engine()
	old.MaxAge = -1
	if a := old.Decide(q, contract.ModuleAccess); a.Decision != "deny" {
		t.Errorf("rules that are too old: %+v", a)
	}
	if a := old.Decide(q, contract.ModuleCost); a.Decision != "allow" {
		t.Errorf("cost without rules: %+v", a)
	}
	if a := NewEngine(time.Hour).Decide(q, contract.ModuleAccess, contract.ModuleCost); a.Decision != "deny" {
		t.Errorf("never loaded: %+v", a)
	}
}

func TestWatchedRulesOnlyWatch(t *testing.T) {
	a := engine(deny("w", contract.ModeWatch, contract.Scope{Subjects: []string{"*"}})).Decide(contract.Question{Who: "nobody"}, contract.ModuleAccess)
	if a.Decision != "allow" || len(a.Watched) != 1 || a.Watched[0].Policy != "w@1" {
		t.Errorf("%+v", a)
	}
}

func TestStrictestWinsAndMasksAdd(t *testing.T) {
	mask := func(c string) contract.Finding {
		return contract.Finding{Effect: contract.Mask, Mode: contract.ModeEnforce, PolicyID: c, Masks: []contract.ColumnMask{{Column: c}}}
	}
	a := combine([]contract.Finding{mask("a"), mask("b")})
	if a.Decision != "mask" || len(a.Masks) != 2 {
		t.Errorf("%+v", a)
	}
	a = combine([]contract.Finding{mask("a"), {Effect: contract.Deny, Mode: contract.ModeEnforce, PolicyID: "d"}, mask("b")})
	if a.Decision != "deny" || a.Masks != nil || a.Policy != "d@0" {
		t.Errorf("%+v", a)
	}
	if !slices.Contains([]string{"allow"}, combine(nil).Decision) {
		t.Error("no rules")
	}
}
