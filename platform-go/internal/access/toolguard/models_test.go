package toolguard

import (
	"strings"
	"testing"

	"dcraft/platform/internal/access/journal"
	"dcraft/platform/internal/contract"
)

const mail = "ana.b@example.com"

func hideForModels() contract.Policy {
	return contract.Policy{Scope: contract.Scope{Tools: []string{"model/*"}}, Rule: contract.Rule{Effect: "mask", Tags: []string{"personal"}}}
}

func TestPrompt(t *testing.T) {
	const chat = "/v1/chat/completions"
	hide := hideForModels()
	refusePersonal := hideForModels()
	refusePersonal.Rule.Effect = "deny"
	for name, c := range map[string]struct {
		rule       contract.Policy
		who        map[string]any
		path, body string
		allowed    bool
	}{
		"text":                      {hide, ana, chat, `{"model":"m","messages":[{"role":"user","content":"` + mail + `"}]}`, true},
		"arguments of a tool":       {hide, ana, chat, `{"model":"m","messages":[{"tool_calls":[{"function":{"arguments":"{\"to\":\"` + mail + `\"}"}}]}]}`, true},
		"embeddings":                {hide, ana, "/v1/embeddings", `{"model":"m","input":["` + mail + `"]}`, true},
		"the key twice":             {hide, ana, chat, `{"model":"m","user":"` + mail + `","user":"x"}`, true},
		"Google's path":             {hide, ana, "/v1beta/models/m:generateContent", `{"contents":[{"parts":[{"text":"` + mail + `"}]}]}`, true},
		"a field named image_url":   {hide, ana, chat, `{"model":"m","tools":[{"function":{"parameters":{"properties":{"image_url":{"type":"string"}}}}}]}`, true},
		"an argument named file_id": {hide, ana, "/v1/messages", `{"model":"m","messages":[{"content":[{"type":"tool_use","input":{"file_id":"7"}}]}]}`, true},
		"a picture without rules":   {denyTool("model/other"), ana, chat, `{"model":"m","messages":[{"content":[{"type":"image_url","image_url":{"url":"x"}}]}]}`, true},
		"OpenAI picture":            {hide, ana, chat, `{"model":"m","messages":[{"content":[{"type":"image_url","image_url":{"url":"x"}}]}]}`, false},
		"Anthropic picture":         {hide, ana, "/v1/messages", `{"model":"m","messages":[{"content":[{"type":"image","source":{"type":"base64","data":"x"}}]}]}`, false},
		"Google picture":            {hide, ana, "/v1beta/models/m:generateContent", `{"contents":[{"parts":[{"inlineData":{"data":"x"}}]}]}`, false},
		"file":                      {hide, ana, "/v1/responses", `{"model":"m","input":[{"content":[{"type":"input_file","file_id":"x"}]}]}`, false},
		"a rule that refuses":       {refusePersonal, ana, chat, `{"model":"m","messages":[{"content":"` + mail + `"}]}`, false},
		"a model that is forbidden": {denyTool("model/gpt-*"), ana, chat, `{"model":"GPT-5","messages":[]}`, false},
		"the model in the path":     {denyTool("model/m"), ana, "/v1beta/models/m:generateContent", `{"model":"other"}`, false},
		"no model":                  {hide, ana, chat, `{"messages":[]}`, false},
		"nobody":                    {hide, map[string]any{}, chat, `{"model":"m"}`, false},
		"unknown person":            {hide, map[string]any{"sub": "eve"}, chat, `{"model":"m"}`, false},
		"not JSON":                  {hide, ana, chat, `{"model":"m"`, false},
		"sound":                     {hide, ana, "/v1/audio/speech", `{"model":"m"}`, false},
		"a path that ends the same": {hide, ana, "/x/v1/chat/completions", `{"model":"m"}`, false},
	} {
		body, checked, no := guard(c.rule).Prompt(c.who, "POST", c.path, c.body)
		if (no == nil) != c.allowed {
			t.Errorf("%s: refused %v, allowed should be %v", name, no, c.allowed)
		}
		if strings.Contains(body, mail) || no != nil && strings.Contains(no.Reason, mail) {
			t.Errorf("%s: the address came through: %s %v", name, body, no)
		}
		if got, ok := checkedFrom(checked.String()); no == nil && (!ok || got.Who["sub"] != "ana") {
			t.Errorf("%s: the answer step would not know the caller: %v", name, got)
		}
	}
}

func TestAnswer(t *testing.T) {
	g := guard(hideForModels())
	checked := func(body string) string {
		_, c, no := g.Prompt(ana, "POST", "/v1/chat/completions", body)
		if no != nil {
			t.Fatal(no)
		}
		return c.String()
	}
	whole, pieces := checked(`{"model":"m"}`), checked(`{"model":"m","stream":true}`)
	if clean, changed, no := g.Answer(whole, []string{"to " + mail, "fine"}); no != nil || !changed || clean[0] != "to [removed]" || clean[1] != "fine" {
		t.Errorf("whole answer: %v %v %v", clean, changed, no)
	}
	if _, _, no := g.Answer(pieces, []string{"to " + mail}); no == nil || strings.Contains(no.Reason, mail) {
		t.Errorf("an answer in pieces cannot be cleaned, so it must be refused: %v", no)
	}
	if _, changed, no := g.Answer(pieces, []string{"fine"}); no != nil || changed {
		t.Errorf("a harmless piece: %v %v", changed, no)
	}
	for _, bad := range []string{"", "e30=", "%%%", "bnVsbA=="} {
		if _, _, no := g.Answer(bad, []string{"x"}); no == nil {
			t.Errorf("%q does not belong to a checked request", bad)
		}
	}
}

func TestCallsAreLogged(t *testing.T) {
	var got []journal.Call
	g := guard(hidePersonal(), denyTool("db/drop"))
	g.Log = func(c journal.Call) { got = append(got, c) }
	last := func(name string, n int, decision, target string, hidden int) {
		t.Helper()
		if len(got) != n {
			t.Fatalf("%s: %d entries, want %d: %+v", name, len(got), n, got)
		}
		if c := got[n-1]; c.Decision != decision || c.Target != target || c.Hidden != hidden || decision != "allow" && c.Reason == "" {
			t.Errorf("%s: %+v", name, c)
		}
	}
	db := []string{"db"}
	g.Request(db, "tools/list", ana, nil)
	last0 := len(got)
	if last0 != 0 {
		t.Fatalf("listing tools is no call: %+v", got)
	}
	granted, _ := g.Request(db, "tools/call", ana, []byte(`{"name":"read"}`))
	last("a call", 1, "allow", "db/read", 0)
	if got[0].Subject != "agent:bot" || got[0].OnBehalfOf != "user:1" || got[0].Engine != "mcp:db" {
		t.Errorf("who: %+v", got[0])
	}
	g.Request(db, "tools/call", ana, []byte(`{"name":"drop"}`))
	last("refused by a rule", 2, "deny", "db/drop", 0)
	if got[1].Policy == "" {
		t.Error("the rule is missing")
	}
	g.Request(db, "tools/call", map[string]any{}, []byte(`{"name":"read"}`))
	last("nobody", 3, "deny", "db/tools/call", 0)
	meta := map[string]any{"sub": "ana", "azp": "bot", "granted": granted.Map()}
	g.Response(db, "tools/call", meta, []byte(`{"content":[{"type":"text","text":"fine"}]}`))
	g.Response(db, "tools/call", meta, []byte(`{"content":[{"type":"text","text":"`+mail+` and 4111 1111 1111 1111"}]}`))
	last("two values hidden", 4, "mask", "db/read", 2)

	_, c, _ := g.Prompt(ana, "POST", "/v1/chat/completions", `{"model":"m","messages":[{"content":"`+mail+`"}]}`)
	last("a prompt", 5, "mask", "model/m", 1)
	g.Answer(c.String(), []string{"fine"})
	g.Answer(c.String(), []string{mail})
	last("an answer", 6, "mask", "model/m", 1)
	g.Prompt(ana, "POST", "/v1/audio/speech", `{}`)
	last("a kind that cannot be checked", 7, "deny", "model/", 0)
}
