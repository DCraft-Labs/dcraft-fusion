package access

import (
	"slices"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

func load(policies ...contract.Policy) *policy.Engine {
	e := policy.NewEngine(time.Hour)
	Register(e)
	for i := range policies {
		p := &policies[i]
		p.ID, p.Version, p.Module = string(rune('a'+i)), 1, contract.ModuleAccess
		if p.Mode == "" {
			p.Mode = contract.ModeEnforce
		}
		if p.Scope.Subjects == nil {
			p.Scope.Subjects = []string{"*"}
		}
	}
	e.Load(contract.Bundle{Policies: policies,
		Users:  []contract.User{{ID: "1", Username: "ana"}},
		Agents: []contract.Agent{{Subject: "bot"}, {Subject: "free"}},
		Tables: map[string]contract.TableInfo{
			"lake.people": {Tags: map[string][]string{"mail": {"personal"}, "id": {"none"}, "card": {"financial"}},
				Stats: &contract.TableStats{ColumnBytes: map[string]int64{"mail": 1, "id": 1, "card": 1, "new": 1}}},
			"lake.orders": {Tags: map[string][]string{"id": {"none"}, "sum": {"none"}},
				Stats: &contract.TableStats{ColumnBytes: map[string]int64{"id": 1, "sum": 1}}},
			"lake.partly": {Tags: map[string][]string{"id": {"none"}}}}})
	return e
}

func rule(effect string, tables []string, r contract.Rule) contract.Policy {
	r.Effect = effect
	return contract.Policy{Scope: contract.Scope{Tables: tables}, Rule: r}
}

func query(ref string, columns ...string) contract.Question {
	q := contract.Question{Who: "ana", Engine: "trino", Action: "query", Tables: []contract.Table{{Ref: ref, Columns: columns}}}
	if len(columns) == 0 {
		q.Tables[0].Columns = nil
	}
	return q
}

func masked(a contract.Answer) string {
	var out []string
	for _, m := range a.Masks {
		out = append(out, m.Column+"="+m.Type)
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

func TestRulesOnTables(t *testing.T) {
	personal := contract.Rule{Tags: []string{"personal"}}
	every, people := []string{"*"}, []string{"Lake.People"}
	for name, c := range map[string]struct {
		rule     contract.Policy
		q        contract.Question
		decision string
		masks    string
	}{
		"whole table":                                {rule("deny", people, contract.Rule{}), query("lake.people", "id"), "deny", ""},
		"upper case":                                 {rule("deny", people, contract.Rule{}), query("LAKE.PEOPLE", "ID"), "deny", ""},
		"another table":                              {rule("deny", people, contract.Rule{}), query("lake.orders"), "allow", ""},
		"a view of the table":                        {rule("deny", people, contract.Rule{}), query("lake.people_view", "id"), "deny", ""},
		"a metadata table":                           {rule("deny", people, contract.Rule{}), query("lake.people$files"), "deny", ""},
		"a view, masked by column name":              {rule("mask", people, contract.Rule{Columns: []string{"mail"}}), query("lake.v", "m"), "deny", ""},
		"a view covered by the name pattern":         {rule("mask", []string{"lake.*"}, contract.Rule{Columns: []string{"mail"}}), query("lake.v", "m"), "deny", ""},
		"a view, denied by column name":              {rule("deny", []string{"lake.*"}, contract.Rule{Columns: []string{"mail"}}), query("lake.v", "m"), "deny", ""},
		"a view, masked by tag":                      {rule("mask", every, personal), query("lake.v", "m"), "mask", "m=REDACT"},
		"a view with unknown columns":                {rule("mask", every, personal), query("lake.v"), "deny", ""},
		"lists of tables for BI tools":               {rule("deny", people, contract.Rule{}), query("information_schema.columns"), "allow", ""},
		"a rule about tools only":                    {rule("deny", nil, contract.Rule{}), query("lake.v"), "allow", ""},
		"by tag":                                     {rule("deny", every, personal), query("lake.people", "Mail"), "deny", ""},
		"by tag, harmless column":                    {rule("deny", every, personal), query("lake.people", "id"), "allow", ""},
		"by tag, a column nobody checked":            {rule("deny", every, personal), query("lake.people", "new"), "deny", ""},
		"by tag, a column that is not there":         {rule("deny", every, personal), query("lake.people", "id", "ghost"), "deny", ""},
		"by tag, every column":                       {rule("mask", every, personal), query("lake.people"), "mask", "mail=REDACT new=REDACT"},
		"by tag, clean table":                        {rule("deny", every, personal), query("lake.orders"), "allow", ""},
		"by tag, table only partly tagged":           {rule("deny", every, personal), query("lake.partly"), "deny", ""},
		"by name and tag":                            {rule("mask", every, contract.Rule{Tags: []string{"financial"}, Columns: []string{"M*"}, MaskType: "HASH"}), query("lake.people", "id", "mail", "card"), "mask", "card=HASH mail=HASH"},
		"a star in the middle of a name":             {rule("deny", []string{"*.peo*le"}, contract.Rule{}), query("lake.people"), "deny", ""},
		"rows":                                       {rule("filter", people, contract.Rule{RowFilter: "x = 1"}), query("lake.people"), "filter", ""},
		"a filter without its text":                  {rule("filter", people, contract.Rule{}), query("lake.people"), "deny", ""},
		"an effect that an old version wrote":        {rule("hide", people, contract.Rule{}), query("lake.people"), "deny", ""},
		"an allow rule changes nothing for a person": {rule("allow", people, contract.Rule{}), query("lake.orders"), "allow", ""},
	} {
		a := load(c.rule).Decide(c.q, contract.ModuleAccess)
		if a.Decision != c.decision || masked(a) != c.masks || (a.Decision == "deny" && a.Reason == "") {
			t.Errorf("%s: %+v", name, a)
		}
	}
}

func TestAllowLists(t *testing.T) {
	bot := func(r contract.Policy) contract.Policy { r.Scope.Subjects = []string{"agent:bot"}; return r }
	tools := func(tools ...string) contract.Policy {
		return bot(contract.Policy{Scope: contract.Scope{Tools: tools}, Rule: contract.Rule{Effect: "allow"}})
	}
	ask := func(who, behalf, tool, ref string, columns ...string) contract.Question {
		q := contract.Question{Who: who, OnBehalfOf: behalf, Tool: tool, Engine: "mcp:lake"}
		if ref != "" {
			q.Tables = query(ref, columns...).Tables
		}
		return q
	}
	onEngine := tools("lake/*")
	onEngine.Scope.Engines = []string{"mcp:other"}
	for name, c := range map[string]struct {
		rules []contract.Policy
		q     contract.Question
		want  string
	}{
		"listed tool":                       {[]contract.Policy{tools("lake/query")}, ask("agent:bot", "", "lake/query", ""), "allow"},
		"other tool":                        {[]contract.Policy{tools("lake/query")}, ask("agent:bot", "", "lake/drop", ""), "deny"},
		"other tool, acting for a person":   {[]contract.Policy{tools("lake/query")}, ask("agent:bot", "ana", "lake/drop", ""), "deny"},
		"an agent without a list":           {[]contract.Policy{tools("lake/query")}, ask("agent:free", "", "lake/drop", ""), "allow"},
		"a table outside the list":          {[]contract.Policy{tools("lake/query")}, ask("agent:bot", "", "lake/query", "lake.people"), "deny"},
		"a list for another server":         {[]contract.Policy{onEngine}, ask("agent:bot", "", "lake/query", ""), "deny"},
		"two rules together":                {[]contract.Policy{tools("lake/query"), bot(rule("allow", []string{"lake.orders"}, contract.Rule{}))}, ask("agent:bot", "", "lake/query", "lake.orders"), "allow"},
		"columns by tag":                    {[]contract.Policy{bot(rule("allow", []string{"lake.*"}, contract.Rule{Tags: []string{"none"}}))}, ask("agent:bot", "", "", "lake.people", "id"), "allow"},
		"columns by tag, not checked":       {[]contract.Policy{bot(rule("allow", []string{"lake.*"}, contract.Rule{Tags: []string{"none"}}))}, ask("agent:bot", "", "", "lake.people", "new"), "deny"},
		"every column of an unlisted table": {[]contract.Policy{bot(rule("allow", []string{"lake.*"}, contract.Rule{Tags: []string{"none"}}))}, ask("agent:bot", "", "", "lake.v"), "deny"},
		"a denial beats the list":           {[]contract.Policy{tools("*"), {Scope: contract.Scope{Tools: []string{"lake/drop"}}, Rule: contract.Rule{Effect: "deny"}}}, ask("agent:bot", "", "lake/drop", ""), "deny"},
	} {
		if a := load(c.rules...).Decide(c.q, contract.ModuleAccess); a.Decision != c.want {
			t.Errorf("%s: %+v", name, a)
		}
	}
	watched := tools("*")
	watched.Mode = contract.ModeWatch
	if a := load(tools("lake/query"), watched).Decide(ask("agent:bot", "", "lake/drop", ""), contract.ModuleAccess); a.Decision != "deny" {
		t.Errorf("a watched rule made an enforced list wider: %+v", a)
	}
}

func TestClaims(t *testing.T) {
	e := load(rule("deny", nil, contract.Rule{}))
	s := e.State()
	for name, c := range map[string]struct {
		claims map[string]any
		want   []Caller
	}{
		"nobody":                    {map[string]any{}, nil},
		"sub is not a text":         {map[string]any{"sub": 1.0}, nil},
		"an agent alone":            {map[string]any{"sub": "bot", "azp": "bot"}, []Caller{{Who: "agent:bot"}}},
		"through an agent":          {map[string]any{"sub": "ana", "azp": "bot"}, []Caller{{"agent:bot", "user:1"}}},
		"a chain":                   {map[string]any{"sub": "ana", "act": map[string]any{"sub": "bot", "act": map[string]any{"sub": "free"}}}, []Caller{{"agent:bot", "user:1"}, {"agent:free", "user:1"}}},
		"an actor without a name":   {map[string]any{"sub": "ana", "act": map[string]any{}}, []Caller{{"agent:", "user:1"}}},
		"an actor that is a text":   {map[string]any{"sub": "ana", "act": "bot"}, []Caller{{"agent:", "user:1"}}},
		"an actor that is a person": {map[string]any{"sub": "ana", "act": map[string]any{"sub": "ana"}}, []Caller{{"agent:ana", "user:1"}}},
	} {
		if got := Callers(s, ClaimsFrom(c.claims)); !slices.Equal(got, c.want) {
			t.Errorf("%s: %+v", name, got)
		}
	}
	for _, bad := range []string{"agent:", "agent:ana"} {
		if a := DecideAll(e.Decide, contract.Question{}, []Caller{{bad, "user:1"}}, contract.ModuleAccess); a.Decision != "deny" {
			t.Errorf("%q: %+v", bad, a)
		}
	}
	if a := DecideAll(e.Decide, contract.Question{}, nil, contract.ModuleAccess); a.Decision != "deny" {
		t.Errorf("no caller: %+v", a)
	}
}

// A disabled agent is refused at every door, with or without rules. It is not an unknown
// application, which at the SQL gateway stands for the person who uses it.
func TestDisabledAgents(t *testing.T) {
	b := contract.Bundle{Users: []contract.User{{ID: "1", Username: "ana", Email: "old@x.example"}},
		Agents: []contract.Agent{{Subject: "bot"}}, DisabledAgents: []string{"Old"},
		Tables: map[string]contract.TableInfo{"lake.orders": {}}}
	allowAna := rule("deny", []string{"lake.other"}, contract.Rule{})
	allowAna.ID, allowAna.Module, allowAna.Mode, allowAna.Scope.Subjects = "a", contract.ModuleAccess, contract.ModeEnforce, []string{"*"}
	for rules, policies := range map[string][]contract.Policy{"no rules": nil, "a rule": {allowAna}} {
		b.Policies = policies
		e := policy.NewEngine(time.Hour)
		Register(e)
		e.Load(b)
		for name, c := range map[string]struct {
			claims Claims
			deny   bool
		}{
			"the person":                             {Claims{Subject: "ana"}, false},
			"an active agent":                        {Claims{Subject: "ana", Client: "bot"}, false},
			"an application":                         {Claims{Subject: "ana", Client: "dbeaver"}, false},
			"disabled, for a person":                 {Claims{Subject: "ana", Client: "old"}, true},
			"disabled, in other letters":             {Claims{Subject: "ana", Client: "OLD"}, true},
			"disabled, as actor":                     {Claims{Subject: "ana", Actors: []string{"old"}}, true},
			"disabled, behind an agent":              {Claims{Subject: "ana", Actors: []string{"bot", "old"}}, true},
			"disabled, on its own":                   {Claims{Subject: "old", Client: "old"}, true},
			"disabled, with the address of a person": {Claims{Subject: "old", Email: "old@x.example", EmailVerified: true}, true},
		} {
			got := DecideAll(e.Decide, query("lake.orders"), Person(e.State(), c.claims), contract.ModuleAccess)
			if (got.Decision == "deny") != c.deny {
				t.Errorf("%s, %s: got %s (%s)", rules, name, got.Decision, got.Reason)
			}
		}
		if _, ok := PrincipalsOf(e.State(), Claims{}, []Caller{{Who: "agent:old", OnBehalfOf: "ana"}}); ok {
			t.Error("search lets a disabled agent in")
		}
	}
}

func TestStrictestMasks(t *testing.T) {
	m := func(types ...string) (out []contract.ColumnMask) {
		for i, x := range types {
			out = append(out, contract.ColumnMask{Table: []string{"a.b", "A.B"}[i%2], Column: []string{"C", "c"}[i%2], Type: x})
		}
		return out
	}
	for want, in := range map[string][]string{"HASH": {"HASH", "HASH"}, "REDACT": {"SHOW_LAST_4", "SHOW_FIRST_4"}, "NULL": {"HASH", "NULL", "REDACT"}} {
		if got := StrictestMasks(m(in...)); len(got) != 1 || got[0].Type != want {
			t.Errorf("%v: %+v", in, got)
		}
	}
	if got := StrictestMasks(m("HASH", "MADE_UP")); len(got) != 1 || got[0].Type != "REDACT" {
		t.Errorf("an unknown mask: %+v", got)
	}
}
