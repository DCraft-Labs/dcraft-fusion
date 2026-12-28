package residency

import (
	"encoding/json"
	"strings"
	"testing"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

func TestAllows(t *testing.T) {
	for _, c := range []struct {
		pattern, region string
		want            bool
	}{
		{"eu-central-1", "EU-Central-1", true}, {"eu-*", "eu-west-1", true}, {"eu-*", "us-east-1", false},
		{"country:de", "eu-central-1", true}, {"country:DE", "germanywestcentral", true}, {"country:de", "de", true},
		{"country:de", "eu-west-1", false}, {"country:in", "ap-south-1", true}, {"country:in", "centralindia", true},
		{"country:", "nowhere", false}, {"country:eu", "eu", false},
		{"area:eea", "europe-west3", true}, {"area:eea", "norwayeast", true}, {"area:eu", "norwayeast", false},
		{"area:eea", "eu", true}, {"area:eea", "AWS_EU_CENTRAL_1", true}, {"area:eea", "west-europe", true},
		{"area:eea", "eu-west-2", false}, {"area:adequate", "eu-west-2", true}, {"area:adequate", "us-east-1", false},
		{"area:eea", "eu-central-2", false}, // AWS in Zurich: the name says eu, the country is not in it
		{"area:eea", "eu-made-up-9", false}, {"area:nowhere", "eu", false}, {"area:", "eu-central-1", false},
		{"*", "anything", true}, {"*", "", false}, {"*", "  ", false},
	} {
		if got := Allows([]string{c.pattern}, c.region); got != c.want {
			t.Errorf("%q covers %q: %v", c.pattern, c.region, got)
		}
	}
	for region, country := range countryOf {
		if len(country) != 2 || strings.ToLower(region) != region {
			t.Errorf("%s: %s", region, country)
		}
	}
}

func state(rules ...contract.Policy) *policy.State {
	options, _ := json.Marshal(map[string]any{"engines": []map[string]string{{"engine": "Trino", "region": "eu-central-1"},
		{"engine": "duckdb", "region": "us-east-1"}, {"engine": "agent:bot", "region": "us-east-1"}, {"engine": "empty", "region": " "}}})
	return policy.NewState(contract.Bundle{
		Policies: rules, Options: map[string]json.RawMessage{contract.ModuleResidency: options},
		Users: []contract.User{{ID: "u1", Username: "ana"}}, Agents: []contract.Agent{{ID: "a", Subject: "bot"}},
		Tables: map[string]contract.TableInfo{
			"lake.people": {Tags: map[string][]string{"mail": {"personal"}, "id": {"none"}}, Stats: &contract.TableStats{ColumnBytes: map[string]int64{"mail": 1, "id": 1}}},
			"lake.prices": {Tags: map[string][]string{"amount": {"none"}}, Stats: &contract.TableStats{ColumnBytes: map[string]int64{"amount": 1}}},
			"lake.partly": {Tags: map[string][]string{"id": {"none"}}}}})
}

func rule(id string, r contract.Rule) contract.Policy {
	return contract.Policy{ID: id, Version: 1, Module: contract.ModuleResidency, Mode: contract.ModeEnforce,
		Scope: contract.Scope{Subjects: []string{"*"}, Tables: []string{"*"}}, Rule: r}
}

func TestReading(t *testing.T) {
	deny := rule("p", contract.Rule{AllowedRegions: []string{"area:eea"}})
	mask := rule("p", contract.Rule{AllowedRegions: []string{"area:eea"}, Effect: "mask", MaskType: "HASH"})
	people := []contract.Table{{Ref: "LAKE.People", Columns: []string{"ID", "Mail"}}}
	for name, c := range map[string]struct {
		rule contract.Policy
		q    contract.Question
		want string
	}{
		"inside":                              {deny, contract.Question{Who: "u1", Engine: "trino", Tables: people}, "allow"},
		"engine outside":                      {deny, contract.Question{Who: "u1", Engine: "duckdb", Tables: people}, "deny"},
		"engine nobody described":             {deny, contract.Question{Who: "u1", Engine: "spark", Tables: people}, "deny"},
		"engine with an empty region":         {deny, contract.Question{Who: "u1", Engine: "empty", Tables: people}, "deny"},
		"no engine":                           {deny, contract.Question{Who: "u1", Tables: people}, "deny"},
		"reader outside":                      {deny, contract.Question{Who: "agent:bot", Engine: "trino", Tables: people}, "deny"},
		"reader outside, masked":              {mask, contract.Question{Who: "agent:bot", Engine: "trino", Tables: people}, "mask"},
		"engine outside, masks do not help":   {mask, contract.Question{Who: "u1", Engine: "duckdb", Tables: people}, "deny"},
		"nothing personal":                    {deny, contract.Question{Who: "u1", Engine: "duckdb", Tables: []contract.Table{{Ref: "lake.prices"}}}, "allow"},
		"only the harmless column":            {deny, contract.Question{Who: "u1", Engine: "duckdb", Tables: []contract.Table{{Ref: "lake.people", Columns: []string{"id"}}}}, "allow"},
		"all columns, not all of them known":  {deny, contract.Question{Who: "u1", Engine: "duckdb", Tables: []contract.Table{{Ref: "lake.partly"}}}, "deny"},
		"a table nobody has seen":             {deny, contract.Question{Who: "u1", Engine: "duckdb", Tables: []contract.Table{{Ref: "x.y"}}}, "deny"},
		"destination named by the question":   {deny, contract.Question{Who: "u1", Engine: "trino", Region: "us-east-1", Tables: people}, "deny"},
		"a rule without regions allows none":  {rule("p", contract.Rule{}), contract.Question{Who: "u1", Engine: "trino", Tables: people}, "deny"},
		"nobody is asking, but a rule exists": {deny, contract.Question{Engine: "trino", Tables: people}, "deny"},
	} {
		e := policy.NewEngine(1 << 60)
		Register(e)
		e.Load(state(c.rule).Bundle)
		if a := e.Check(c.q, contract.ModuleResidency); a.Decision != c.want {
			t.Errorf("%s: %s (%s), want %s", name, a.Decision, a.Reason, c.want)
		}
	}
}

func TestCopies(t *testing.T) {
	people := Copy{Refs: []string{"lake.people"}, Columns: []string{"id", "MAIL"}}
	to := func(c Copy, regions ...string) Copy { c.Places = []Place{{"the place", regions}}; return c }
	s := state(rule("p", contract.Rule{AllowedRegions: []string{"eu-*"}, PauseRunning: true}))
	for name, c := range map[string]struct {
		copy Copy
		want bool
	}{
		"inside":                         {to(people, "eu-west-1"), true},
		"outside":                        {to(people, "us-east-1"), false},
		"two answers, one is outside":    {to(people, "eu-west-1", "us-east-1"), false},
		"region not known":               {to(people), false},
		"region empty":                   {to(people, ""), false},
		"no personal column":             {to(Copy{Refs: people.Refs, Columns: []string{"id"}}, "us-east-1"), true},
		"no columns at all are left":     {to(Copy{Refs: people.Refs, Columns: []string{}}, "us-east-1"), true},
		"columns not known, table is":    {to(Copy{Refs: []string{"lake.prices"}}, "us-east-1"), true},
		"columns partly known":           {to(Copy{Refs: []string{"lake.partly"}}, "us-east-1"), false},
		"nothing known":                  {to(Copy{Names: []string{"a.b"}}, "us-east-1"), false},
		"another name of it was checked": {to(Copy{Refs: []string{"other.prices", "lake.prices"}, Columns: []string{"amount"}}, "us-east-1"), true},
		"personal under another name":    {to(Copy{Refs: []string{"lake.prices", "lake.people"}, Columns: []string{"mail"}}, "us-east-1"), false},
	} {
		v := MayCopy(s, c.copy)
		if (v.Decision == "allow") != c.want || (!c.want && (!v.Pause || v.Policy != "p@1" || v.Reason == "")) {
			t.Errorf("%s: %+v", name, v)
		}
	}
	watched := rule("w", contract.Rule{AllowedRegions: []string{"eu-*"}, PauseRunning: true})
	watched.Mode = contract.ModeWatch
	if v := MayCopy(state(watched), to(people, "us-east-1")); v.Decision != "allow" || v.Pause || len(v.Watched) != 1 {
		t.Errorf("watched: %+v", v)
	}
	narrow := rule("n", contract.Rule{AllowedRegions: []string{"eu-*"}})
	narrow.Scope.Tables = []string{"crm.*"}
	c := to(people, "us-east-1")
	if v := MayCopy(state(narrow), c); v.Decision != "allow" {
		t.Errorf("another table: %+v", v)
	}
	c.Names = []string{"crm.people"}
	if v := MayCopy(state(narrow), c); v.Decision != "deny" {
		t.Errorf("by its name at the source: %+v", v)
	}
}

func TestExcludedRegions(t *testing.T) {
	concern := []string{"not:country:cn", "not:country:hk", "not:country:ru"}
	for _, c := range []struct {
		patterns []string
		region   string
		want     bool
	}{
		{concern, "us-east-1", true}, {concern, "ap-east-1", false}, {concern, "cn-north-1", false}, {concern, "ru", false},
		{concern, "own-cellar", false}, // nobody knows the country
		{concern, "", false}, {concern, "eu", true},
		{[]string{"not:country:de"}, "eu", false},                                                           // may be Germany
		{[]string{"not:country:"}, "us-east-1", false}, {[]string{"not:country:china"}, "us-east-1", false}, // a slip must not open the gate
		{[]string{"not:"}, "us-east-1", false}, {[]string{"not:area:nowhere"}, "us-east-1", false},
		{[]string{"area:adequate", "not:country:gb"}, "eu-west-2", false}, {[]string{"area:adequate", "not:country:gb"}, "sa-east-1", true},
		{[]string{"area:eea", "not:country:gb"}, "us-east-1", false}, {[]string{"not:area:eea"}, "us-east-1", true}, {[]string{"not:area:eea"}, "eu-west-1", false},
		{[]string{"not:cn-*"}, "cn-north-1", false}, {[]string{"not:cn-*"}, "own-cellar", true}, {nil, "us-east-1", false},
	} {
		if got := Allows(c.patterns, c.region); got != c.want {
			t.Errorf("%v allows %q: %v", c.patterns, c.region, got)
		}
	}
}
