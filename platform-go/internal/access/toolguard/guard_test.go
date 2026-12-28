package toolguard

import (
	"encoding/json"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/access"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
	"dcraft/platform/internal/residency"
)

var ana = map[string]any{"sub": "ana", "azp": "bot"}

func guard(policies ...contract.Policy) *Guard {
	e := policy.NewEngine(time.Hour)
	access.Register(e)
	residency.Register(e)
	for i := range policies {
		p := &policies[i]
		p.ID, p.Module, p.Mode = string(rune('a'+i)), contract.ModuleAccess, contract.ModeEnforce
		if p.Scope.Subjects == nil {
			p.Scope.Subjects = []string{"*"}
		}
	}
	info := contract.TableInfo{Tags: map[string][]string{"mail": {"personal"}, "city": {"none"}},
		Stats: &contract.TableStats{ColumnBytes: map[string]int64{"mail": 1, "city": 1}}}
	e.Load(contract.Bundle{Policies: policies, Users: []contract.User{{ID: "1", Username: "ana"}},
		Agents: []contract.Agent{{Subject: "bot"}}, Tables: map[string]contract.TableInfo{"lake.people": info}})
	return &Guard{Engine: e, Lake: []string{"lake"}}
}

func hidePersonal() contract.Policy {
	return contract.Policy{Scope: contract.Scope{Tables: []string{"*"}, Tools: []string{"*"}}, Rule: contract.Rule{Effect: "mask", Tags: []string{"personal"}}}
}

func denyTool(tools ...string) contract.Policy {
	return contract.Policy{Scope: contract.Scope{Tools: tools}, Rule: contract.Rule{Effect: "deny"}}
}

func denyPeople() contract.Policy {
	return contract.Policy{Scope: contract.Scope{Tables: []string{"lake.people"}}, Rule: contract.Rule{Effect: "deny"}}
}

func TestRequests(t *testing.T) {
	for name, c := range map[string]struct {
		rule     contract.Policy
		services []string
		method   string
		who      map[string]any
		params   string
		allowed  bool
	}{
		"allowed":                       {denyTool("db/drop"), []string{"db"}, "tools/call", ana, `{"name":"read"}`, true},
		"denied":                        {denyTool("db/drop"), []string{"db"}, "tools/call", ana, `{"name":"drop"}`, false},
		"denied in upper case":          {denyTool("db/drop"), []string{"db"}, "tools/call", ana, `{"name":"DROP"}`, false},
		"two names, one for us":         {denyTool("db/drop"), []string{"db"}, "tools/call", ana, `{"name":"drop","NAME":"read"}`, false},
		"the name twice":                {denyTool("db/drop"), []string{"db"}, "tools/call", ana, `{"name":"read","name":"drop"}`, false},
		"the name is not a text":        {denyTool("db/drop"), []string{"db"}, "tools/call", ana, `{"name":["drop"]}`, false},
		"no name":                       {denyTool("db/drop"), []string{"db"}, "tools/call", ana, `{}`, false},
		"no parameters":                 {denyTool("db/drop"), []string{"db"}, "tools/call", ana, ``, false},
		"not JSON":                      {denyTool("db/drop"), []string{"db"}, "tools/call", ana, `{"name":"read"`, false},
		"something after the JSON":      {denyTool("db/drop"), []string{"db"}, "tools/call", ana, `{"name":"read"}{"name":"drop"}`, false},
		"arguments are a list":          {denyTool("db/drop"), []string{"db"}, "tools/call", ana, `{"name":"read","arguments":["lake.people"]}`, false},
		"two servers":                   {denyTool("db/drop"), []string{"db", "x"}, "tools/call", ana, `{"name":"read"}`, false},
		"no server":                     {denyTool("db/drop"), nil, "tools/call", ana, `{"name":"read"}`, false},
		"a method we do not know":       {denyTool("db/drop"), []string{"db"}, "tools/call2", ana, `{"name":"read"}`, false},
		"nobody":                        {denyTool("db/drop"), []string{"db"}, "tools/call", nil, `{"name":"read"}`, false},
		"an unknown person":             {denyTool("db/drop"), []string{"db"}, "tools/call", map[string]any{"sub": "eve"}, `{"name":"read"}`, false},
		"an unknown application":        {denyTool("db/drop"), []string{"db"}, "tools/call", map[string]any{"sub": "ana", "azp": "x"}, `{"name":"read"}`, false},
		"unknown, only opening":         {denyTool("db/drop"), []string{"db"}, "initialize", map[string]any{"sub": "eve"}, `{}`, false},
		"a file by its address":         {denyTool("db/resource:file:///etc/*"), []string{"db"}, "resources/read", ana, `{"uri":"file:///etc/x"}`, false},
		"a table":                       {denyPeople(), []string{"db"}, "tools/call", ana, `{"name":"q","arguments":{"sql":"select * from lake.people"}}`, false},
		"with quotes and spaces":        {denyPeople(), []string{"db"}, "tools/call", ana, `{"name":"q","arguments":{"sql":"select * from \"Lake\" . \"PEOPLE\""}}`, false},
		"with a comment in the name":    {denyPeople(), []string{"db"}, "tools/call", ana, `{"name":"q","arguments":{"sql":"select 1 from lake/* x */./**/people"}}`, false},
		"with a line comment":           {denyPeople(), []string{"db"}, "tools/call", ana, `{"name":"q","arguments":{"sql":"select 1 from lake. -- x\n people"}}`, false},
		"without a schema":              {denyPeople(), []string{"db"}, "tools/call", ana, `{"name":"q","arguments":{"sql":"select 1 from x join People p on true"}}`, false},
		"with a catalog":                {denyPeople(), []string{"db"}, "tools/call", ana, `{"name":"q","arguments":{"sql":"from iceberg.lake.people"}}`, false},
		"schema and table apart":        {denyPeople(), []string{"db"}, "tools/call", ana, `{"name":"q","arguments":{"a":[{"schema":"LAKE","table":"people"}]}}`, false},
		"only the table":                {denyPeople(), []string{"db"}, "tools/call", ana, `{"name":"q","arguments":{"table_name":" people "}}`, false},
		"a word that is also a table":   {denyPeople(), []string{"db"}, "tools/call", ana, `{"name":"q","arguments":{"text":"how many people live here"}}`, true},
		"a lake server is asked by SQL": {denyPeople(), []string{"lake"}, "tools/call", ana, `{"name":"q","arguments":{"sql":"from lake.people"}}`, true},
	} {
		_, no := guard(c.rule).Request(c.services, c.method, c.who, []byte(c.params))
		if (no == nil) != c.allowed {
			t.Errorf("%s: %+v", name, no)
		}
	}
	filter := contract.Policy{Scope: contract.Scope{Tables: []string{"lake.people"}}, Rule: contract.Rule{Effect: "filter", RowFilter: "city = 'x'"}}
	if _, no := guard(filter).Request([]string{"db"}, "tools/call", ana, []byte(`{"name":"q","arguments":{"table":"people"}}`)); no == nil {
		t.Error("a tool cannot filter rows, so it must be refused")
	}
	old := guard()
	old.Engine.MaxAge = -1
	if _, no := old.Request([]string{"db"}, "ping", ana, nil); no == nil {
		t.Error("rules that are too old must refuse")
	}
}

func TestAnAgentHearsWhyAQueryIsTooExpensive(t *testing.T) {
	asked := 0
	g := guard(denyTool("lake/drop"))
	g.Cost = func(sql string, callers []access.Caller) string {
		asked++
		if len(callers) != 1 || callers[0] != (access.Caller{Who: "agent:bot", OnBehalfOf: "user:1"}) {
			t.Errorf("%+v", callers)
		}
		return map[string]string{"big": "too expensive"}[sql]
	}
	for _, c := range []struct{ server, params, reason string }{
		{"lake", `{"name":"q","arguments":{"sql":"big"}}`, "too expensive"},
		{"lake", `{"name":"q","arguments":{"sql":"small"}}`, ""},
		{"lake", `{"name":"q","arguments":{"sql":7}}`, ""},
		{"db", `{"name":"q","arguments":{"sql":"big"}}`, ""},
	} {
		_, no := g.Request([]string{c.server}, "tools/call", ana, []byte(c.params))
		if (no == nil) != (c.reason == "") || (no != nil && no.Reason != c.reason) {
			t.Errorf("%s %s: %+v", c.server, c.params, no)
		}
	}
	if _, no := g.Request([]string{"lake"}, "tools/call", ana, []byte(`{"name":"drop","arguments":{"sql":"big"}}`)); no == nil || asked != 2 {
		t.Errorf("cost was asked %d times, and must not be asked about a refused tool", asked)
	}
}

// call sends one allowed call through both steps, as the gateway does.
func call(t *testing.T, g *Guard, server, args, result string) (string, *Refusal) {
	t.Helper()
	granted, no := g.Request([]string{server}, "tools/call", ana, []byte(`{"name":"q","arguments":`+args+`}`))
	if no != nil {
		t.Fatalf("the call was refused: %s", no.Reason)
	}
	raw, _ := json.Marshal(granted.Map()) // it travels through the gateway as JSON
	var back any
	_ = json.Unmarshal(raw, &back)
	out, no := g.Response([]string{server}, "tools/call", map[string]any{"sub": "ana", "azp": "bot", "granted": back}, []byte(result))
	if out == nil && no == nil {
		return result, nil
	}
	return string(out), no
}

func TestResults(t *testing.T) {
	const secret = "ana.b@example.com"
	for name, result := range map[string]string{
		"text":                 `{"content":[{"type":"text","text":"write to ` + secret + ` now"}]}`,
		"JSON in a text":       `{"content":[{"type":"text","text":"{\"a\":[\"` + secret + `\"]}"}]}`,
		"JSON in JSON in text": `{"content":[{"type":"text","text":"[\"{\\\"a\\\":\\\"` + secret + `\\\"}\"]"}]}`,
		"broken JSON in text":  `{"content":[{"type":"text","text":"{\"a\": ` + secret + `"}]}`,
		"a key":                `{"structuredContent":{"` + secret + `":1}}`,
		"two such keys":        `{"structuredContent":{"` + secret + `":1,"x` + secret + `":2}}`,
		"an error of the tool": `{"isError":true,"content":[{"type":"text","text":"no row for ` + secret + `"}]}`,
		"escaped":              `{"a":"ana.b\u0040example.com"}`,
		"in upper case":        `{"a":"ANA.B@EXAMPLE.COM"}`,
	} {
		out, no := call(t, guard(hidePersonal()), "db", "{}", result)
		if no != nil || strings.Contains(strings.ToLower(out), "@example.com") || strings.Contains(out, `\u0040`) || !json.Valid([]byte(out)) {
			t.Errorf("%s: %s %+v", name, out, no)
		}
	}
	for name, c := range map[string]struct{ args, result, gone, kept string }{
		"a column of the table":    {`{"table":"lake.people"}`, `{"rows":[{"MAIL":"Ana B","city":"Pune"}]}`, "Ana B", "Pune"},
		"a grid":                   {`{"table":"lake.people"}`, `{"columns":["city","mail"],"rows":[["Pune","Ana B"]]}`, "Ana B", "Pune"},
		"a grid of objects":        {`{"table":"lake.people"}`, `{"columns":[{"name":"Mail"},{"name":"city"}],"data":[["Ana B","Pune"]]}`, "Ana B", "Pune"},
		"a structure in it":        {`{"table":"lake.people"}`, `{"mail":{"x":["Ana B"]},"city":"Pune"}`, "Ana B", "Pune"},
		"a picture":                {`{}`, `{"content":[{"type":"image","data":"QW5hIEI="},{"type":"text","text":"Pune"}]}`, "QW5hIEI=", "Pune"},
		"a file":                   {`{}`, `{"contents":[{"uri":"x","blob":"QW5hIEI="},{"uri":"y","text":"Pune"}]}`, "QW5hIEI=", "Pune"},
		"a number that is a phone": {`{}`, `{"a":9812345678,"b":"Pune"}`, "9812345678", "Pune"},
	} {
		out, no := call(t, guard(hidePersonal()), "db", c.args, c.result)
		if no != nil || strings.Contains(out, c.gone) || !strings.Contains(out, c.kept) {
			t.Errorf("%s: %s %+v", name, out, no)
		}
	}
	if out, _ := call(t, guard(), "db", "{}", `{"a":"`+secret+`"}`); !strings.Contains(out, secret) {
		t.Error("without a rule nothing may change")
	}
	g := guard(hidePersonal())
	for name, meta := range map[string]map[string]any{
		"no checked call":                  ana,
		"the checked call of another tool": {"sub": "ana", "azp": "bot", "granted": map[string]any{"tool": "other/q"}},
		"a server whose name starts alike": {"sub": "ana", "azp": "bot", "granted": map[string]any{"tool": "db2/q"}},
	} {
		if _, no := g.Response([]string{"db"}, "tools/call", meta, []byte(`{}`)); no == nil {
			t.Errorf("%s: not refused", name)
		}
	}
	if _, no := g.Response([]string{"db"}, "tools/call", map[string]any{"sub": "ana", "azp": "bot", "granted": map[string]any{"tool": "db/q"}}, []byte(`<html>`+secret)); no == nil {
		t.Error("a result that is not JSON must be refused")
	}
}

func TestListsHideWhatIsNotAllowed(t *testing.T) {
	g := guard(denyTool("db/drop", "db/resource:secret*"))
	out, no := g.Response([]string{"db", "web"}, "tools/list", ana, []byte(`{"tools":[{"name":"db_read"},{"name":"db_drop"},{"name":"web_drop"},{"name":7}]}`))
	if no != nil || strings.Contains(string(out), "db_drop") || !strings.Contains(string(out), "web_drop") || !strings.Contains(string(out), "db_read") {
		t.Errorf("%s %+v", out, no)
	}
	out, no = g.Response([]string{"db"}, "resources/list", ana, []byte(`{"resources":[{"uri":"secret/a"},{"uri":"open/b"}]}`))
	if no != nil || strings.Contains(string(out), "secret") {
		t.Errorf("%s %+v", out, no)
	}
	if _, no = g.Response([]string{"db"}, "secrets/list", ana, []byte(`{}`)); no == nil {
		t.Error("a list we do not know must be refused")
	}
}

// TestNothingPersonalGetsThrough builds random results around one address.
func TestNothingPersonalGetsThrough(t *testing.T) {
	const secret = "ana.b@example.com"
	r := rand.New(rand.NewPCG(1, 2))
	var build func(depth int) any
	build = func(depth int) any {
		switch n := r.IntN(7); {
		case depth == 0 || n < 2:
			return []any{secret, "x " + secret + ", y", 1, nil, true, "plain", "<" + secret + ">", "{" + secret}[r.IntN(8)]
		case n < 4:
			m := map[string]any{}
			for range r.IntN(4) {
				m[[]string{"a", "text", "columns", "rows", "data", "blob", "type", secret}[r.IntN(8)]] = build(depth - 1)
			}
			return m
		case n < 6:
			var l []any
			for range r.IntN(4) {
				l = append(l, build(depth-1))
			}
			return l
		}
		raw, _ := json.Marshal(build(depth - 1))
		return string(raw)
	}
	g := guard(hidePersonal())
	for range 20000 {
		raw, _ := json.Marshal(map[string]any{"result": build(6)})
		if out, no := call(t, g, "db", "{}", string(raw)); no == nil && strings.Contains(out, "@example") {
			t.Fatalf("in  %s\nout %s", raw, out)
		}
	}
}

func TestAKeyCanSayWhatItsValueIs(t *testing.T) {
	const result = `{"first_name":"Ana","date_of_birth":"1990-04-12","passport_no":"K1234567","card":"4111 1111 1111 1111","city":"Pune","name":"Lamp"}`
	out, no := call(t, guard(hidePersonal()), "db", "{}", result)
	for _, gone := range []string{"Ana", "1990", "K1234567", "4111"} {
		if no != nil || strings.Contains(out, gone) {
			t.Errorf("%s stayed: %s %+v", gone, out, no)
		}
	}
	if !strings.Contains(out, "Pune") || !strings.Contains(out, "Lamp") {
		t.Errorf("too much was removed: %s", out)
	}
	// The SQL gateway decided about these columns, and a person may have said they are harmless.
	if out, _ = call(t, guard(hidePersonal()), "lake", "{}", result); !strings.Contains(out, "Ana") || strings.Contains(out, "4111") {
		t.Errorf("from the lake: %s", out)
	}
}
