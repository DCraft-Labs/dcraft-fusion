package access

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

func people(policies ...contract.Policy) *policy.State {
	return policy.NewState(contract.Bundle{
		Users: []contract.User{{ID: "u1", Username: "Ana", Email: "ana@old.example", Roles: []string{"admin"}},
			{ID: "u2", Username: "bob@example.com", Email: "bob@example.com"}},
		Agents:   []contract.Agent{{ID: "a1", Subject: "bot", Owner: "u1"}, {ID: "a2", Subject: "bot2", Owner: "u2"}},
		Policies: policies,
	})
}

func TestPrincipals(t *testing.T) {
	s := people()
	for name, c := range map[string]struct {
		claims map[string]any
		want   []string // key of the entries, joined; one per principal
		email  string
	}{
		"person": {map[string]any{"sub": "u1", "email": "Ana@Example.com", "email_verified": true, "groups": []any{"Sales", 7, ""}},
			[]string{"anyone domain:example.com group:sales role:admin user:ana user:ana@example.com user:u1"}, "ana@example.com"},
		"address not verified": {map[string]any{"sub": "u1", "email": "boss@example.com"},
			[]string{"anyone role:admin user:ana user:u1"}, ""},
		"user name that looks like an address": {map[string]any{"sub": "u2"}, []string{"anyone user:u2"}, ""},
		"agent for a person": {map[string]any{"sub": "u1", "azp": "bot", "email": "ana@example.com", "email_verified": true},
			[]string{"anyone domain:example.com role:admin user:ana user:ana@example.com user:u1"}, "ana@example.com"},
		"agent alone":           {map[string]any{"sub": "bot", "groups": []any{"robots"}}, []string{"agent:bot group:robots"}, ""},
		"two agents, one owner": {map[string]any{"sub": "u1", "act": map[string]any{"sub": "bot", "act": map[string]any{"sub": "bot2"}}}, []string{"anyone role:admin user:ana user:u1"}, ""},
		"unknown agent":         {map[string]any{"sub": "u1", "azp": "other"}, nil, ""},
		"unknown person":        {map[string]any{"sub": "nobody"}, nil, ""},
		"unreadable actor":      {map[string]any{"sub": "u1", "act": "bot"}, nil, ""},
		"no subject":            {map[string]any{"email": "ana@example.com", "email_verified": true}, nil, ""},
	} {
		claims := ClaimsFrom(c.claims)
		got, ok := PrincipalsOf(s, claims, Callers(s, claims))
		var own []string
		for _, p := range got {
			own = append(own, strings.Join(p.Own, " "))
			if p.Email != c.email {
				t.Errorf("%s: address %q, want %q", name, p.Email, c.email)
			}
		}
		if ok != (c.want != nil) || !slices.Equal(own, c.want) {
			t.Errorf("%s: %v %q, want %q", name, ok, own, c.want)
		}
	}
	if _, ok := PrincipalsOf(nil, Claims{}, []Caller{{Who: "u1"}}); ok {
		t.Error("without rules nobody is known")
	}
}

func TestGroupsOfADirectory(t *testing.T) {
	person := func(more map[string]any) map[string]any {
		m := map[string]any{"sub": "u1", "groups": []any{"Old"}}
		for k, v := range more {
			m[k] = v
		}
		return m
	}
	ana := map[string]any{"email": " Ana@Example.com", "email_verified": true}
	const filled = `{"people":{"ana@example.com":["sales","00g1"],"ana@old.example":["board"],"":["nobody"]}}`
	for name, c := range map[string]struct {
		directory string
		claims    map[string]any
		want      string
	}{
		"no directory":                     {`null`, person(ana), "group:old"},
		"in the directory":                 {filled, person(ana), "group:00g1 group:sales"},
		"not in the directory":             {filled, person(map[string]any{"email": "eve@example.com", "email_verified": true}), ""},
		"address not verified":             {filled, person(map[string]any{"email": "ana@example.com"}), ""},
		"verified is only a text":          {filled, person(map[string]any{"email": "ana@example.com", "email_verified": "true"}), ""},
		"address only in our users table":  {filled, person(nil), ""},
		"verified, but without an address": {filled, person(map[string]any{"email_verified": true}), ""},
		"directory too old":                {`{"people":{}}`, person(ana), ""},
		"directory without people":         {`{}`, person(ana), ""},
		"agent for the person":             {filled, person(map[string]any{"azp": "bot", "email": "ana@example.com", "email_verified": true}), "group:00g1 group:sales"},
		"agent for a person who left":      {filled, person(map[string]any{"act": map[string]any{"sub": "bot"}, "email": "eve@example.com", "email_verified": true}), ""},
		"agent alone":                      {filled, map[string]any{"sub": "bot", "groups": []any{"robots"}}, "group:robots"},
	} {
		b := people().Bundle
		if err := json.Unmarshal([]byte(`{"directory":`+c.directory+`}`), &b); err != nil {
			t.Fatal(err)
		}
		s, claims := policy.NewState(b), ClaimsFrom(c.claims)
		got, ok := PrincipalsOf(s, claims, Callers(s, claims))
		if !ok || len(got) != 1 {
			t.Fatalf("%s: %v %v", name, ok, got)
		}
		groups := slices.DeleteFunc(got[0].Own, func(p string) bool { return !strings.HasPrefix(p, "group:") })
		if strings.Join(groups, " ") != c.want {
			t.Errorf("%s: %q, want %q", name, groups, c.want)
		}
	}
}

func TestTextCleaner(t *testing.T) {
	e := policy.NewEngine(1 << 60)
	Register(e)
	e.Register(contract.ModuleResidency, func(policy.Input) *contract.Finding { return nil })
	mask := func(id, subject, kind string) contract.Policy {
		return contract.Policy{ID: id, Module: contract.ModuleAccess, Mode: contract.ModeEnforce,
			Scope: contract.Scope{Subjects: []string{subject}, Tools: []string{"search/*"}},
			Rule:  contract.Rule{Effect: "mask", Tags: []string{"personal"}, MaskType: kind}}
	}
	s := people(mask("p", "agent:bot", "SHOW_LAST_4"))
	e.Load(s.Bundle)
	const text = "write to bob@example.com or call +49 30 1234 5678"
	q := contract.Question{Action: "tool", Engine: "search", Tool: "search/docs"}
	if got, n := NewTextCleaner(e.Decide, q, []Caller{{Who: "u1"}}).Clean(text); got != text || len(n) != 0 {
		t.Errorf("a person without a rule: %q %v", got, n)
	}
	got, n := NewTextCleaner(e.Decide, q, []Caller{{Who: "agent:bot", OnBehalfOf: "u1"}}).Clean(text)
	if got != "write to ****.com or call ****5678" || n["email"] != 1 || n["phone"] != 1 {
		t.Errorf("masked: %q %v", got, n)
	}
	if got, _ := NewTextCleaner(e.Decide, q, []Caller{{Who: "stranger"}}).Clean(text); got != "write to [removed] or call [removed]" {
		t.Errorf("unknown caller: %q", got)
	}
	if got, _ := NewTextCleaner(e.Decide, q, nil).Clean(text); strings.Contains(got, "bob") {
		t.Errorf("no caller: %q", got)
	}
}
