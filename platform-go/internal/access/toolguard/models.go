package toolguard

import (
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strings"

	"dcraft/platform/internal/access"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

// Calls of language models. A model is the tool "model/<name>" on the engine "model:<name>", so
// the rules for tools and the regions of engines hold for it too.
//
// The gateway's own hook for prompts shows only the text of messages: arguments of tools,
// embeddings and pictures would pass it unseen. So the whole request is checked before the gateway
// reads it, whatever its format, and the answer through the hook for answers.

// Requests whose whole content is JSON. Everything else (sound, uploads, live connections) is refused.
var modelPaths = regexp.MustCompile(`^/v1/(?:chat/completions|messages|messages/count_tokens|responses|embeddings|rerank)$|` +
	`^/v1(?:beta)?/(?:.+/)?models/([^/:]+):(?:generateContent|streamGenerateContent|countTokens)$`)

// Checked is what the request step tells the answer step, through the gateway.
type Checked struct {
	Who    map[string]any `json:"who"`
	Model  string         `json:"model"`
	Pieces bool           `json:"pieces"` // the answer is sent while it is written
}

func (c Checked) String() string {
	raw, _ := json.Marshal(c)
	return base64.StdEncoding.EncodeToString(raw)
}

func checkedFrom(s string) (c Checked, ok bool) {
	raw, err := base64.StdEncoding.DecodeString(s)
	return c, err == nil && json.Unmarshal(raw, &c) == nil && c.Model != ""
}

// Prompt decides on one request to a model. It returns the request as it may leave. who holds the
// claims of the token that the gateway has verified.
func (g *Guard) Prompt(who map[string]any, method, path, body string) (clean string, c Checked, no *Refusal) {
	var a contract.Answer
	hidden := 0
	clean, c, no = g.prompt(who, method, path, body, &a, &hidden)
	if c.Model != "" || no != nil { // the list of models is not a call
		if hidden > 0 && a.Reason == "" {
			a = hiddenIn("the request")
		}
		g.log("model", "model:"+c.Model, asked{tool: "model/" + c.Model, answer: a}, who, no, hidden)
	}
	return clean, c, no
}

func (g *Guard) prompt(who map[string]any, method, path, body string, answer *contract.Answer, hidden *int) (clean string, c Checked, no *Refusal) {
	s, callers, no := g.callers(who)
	if no != nil {
		return "", c, no
	}
	path, _, _ = strings.Cut(path, "?")
	if method == "GET" && (path == "/v1/models" || strings.HasPrefix(path, "/v1/models/")) {
		a := access.DecideAll(g.Engine.Check, contract.Question{Action: "tool"}, callers, modules...)
		if a.Decision == contract.Deny.String() {
			return "", c, refuse(a.Reason)
		}
		return "", c, nil
	}
	match := modelPaths.FindStringSubmatch(path)
	if method != "POST" || match == nil {
		return "", c, refuse("this kind of request to a model cannot be checked, so it is not allowed: " + method + " " + path)
	}
	var in map[string]any
	if decode([]byte(body), &in) != nil {
		return "", c, refuse("the request could not be read")
	}
	if c.Model = match[1]; c.Model == "" {
		c.Model, _ = in["model"].(string)
	}
	if c.Model == "" {
		return "", c, refuse("the request names no model")
	}
	c.Who = claimsUsed(who)
	c.Pieces = (in["stream"] != nil && in["stream"] != false) || strings.HasSuffix(path, ":streamGenerateContent")
	cl := modelCleaner(g, s, callers, c.Model)
	defer func() { *hidden = cl.hidden }()
	a := access.DecideAll(g.Engine.Decide, contract.Question{Action: "tool", Engine: cl.engine, Tool: cl.to.Tool}, callers, modules...)
	if a.Decision == contract.Deny.String() {
		return "", c, refuse(a.Reason)
	}
	*answer = a
	if hasFile(in) && cl.kindMask("file") != "" {
		return "", c, refuse("pictures, sound and files cannot be checked for personal data, so they are not allowed for " + c.Model)
	}
	model := in["model"]
	delete(in, "model") // a name with an "@" is no address
	out, _ := cl.walk(in).(map[string]any)
	if cl.denied != "" {
		return "", c, refuse("the request holds personal data that may not go to this model. " + cl.denied)
	}
	if model != nil {
		out["model"] = model
	}
	// Always what was checked, never the original: with the same key twice in it, the model could
	// read the value that was not looked at.
	raw, no := encode(out)
	return string(raw), c, no
}

// Answer cleans the texts a model answered. checked is what Prompt returned for the request.
func (g *Guard) Answer(checked string, texts []string) (clean []string, changed bool, no *Refusal) {
	c, ok := checkedFrom(checked)
	hidden := 0
	clean, changed, no = g.answer(c, ok, texts, &hidden)
	if no != nil || changed {
		g.log("model", "model:"+c.Model, asked{tool: "model/" + c.Model, answer: hiddenIn("the answer")}, c.Who, no, hidden)
	}
	return clean, changed, no
}

func (g *Guard) answer(c Checked, ok bool, texts []string, hidden *int) (clean []string, changed bool, no *Refusal) {
	if !ok {
		return nil, false, refuse("the answer cannot be matched to a checked request")
	}
	s, callers, no := g.callers(c.Who)
	if no != nil {
		return nil, false, no
	}
	cl := modelCleaner(g, s, callers, c.Model)
	cl.modules = []string{contract.ModuleAccess} // regions were decided when the request left
	defer func() { *hidden = cl.hidden }()
	for _, t := range texts {
		clean = append(clean, cl.text(t))
	}
	if cl.denied != "" {
		return nil, false, refuse("the answer holds personal data. " + cl.denied)
	}
	if cl.changed && c.Pieces { // the gateway would ignore the cleaned text and send the original
		return nil, false, refuse("the answer holds personal data, and an answer in pieces cannot be cleaned. Ask again without streaming")
	}
	return clean, cl.changed, nil
}

func modelCleaner(g *Guard, s *policy.State, callers []access.Caller, model string) *cleaner {
	return &cleaner{guard: g, state: s, callers: callers, engine: "model:" + model, to: Granted{Tool: "model/" + model},
		strict: true, kinds: map[string]string{}}
}

func claimsUsed(who map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"sub", "act", "azp", "client_id", "email", "email_verified"} {
		if v, ok := who[k]; ok {
			out[k] = v
		}
	}
	return out
}

var (
	fileKeys = map[string]bool{"image_url": true, "input_audio": true, "inline_data": true, "inlineData": true,
		"file_data": true, "fileData": true, "file_id": true, "file_url": true}
	fileTypes = map[string]bool{"image": true, "input_image": true, "image_url": true, "input_audio": true, "audio": true,
		"file": true, "input_file": true, "document": true, "container_upload": true}
	// Descriptions and arguments of tools can have fields with the same names.
	notContent = map[string]bool{"tools": true, "functions": true, "response_format": true, "args": true, "arguments": true}
)

// hasFile finds pictures, sound and files in the formats of OpenAI, Anthropic and Google.
func hasFile(v any) bool {
	switch x := v.(type) {
	case []any:
		for _, inner := range x {
			if hasFile(inner) {
				return true
			}
		}
	case map[string]any:
		kind, _ := x["type"].(string)
		if source, _ := x["source"].(map[string]any); fileTypes[kind] && source["type"] != "text" {
			return true
		}
		for k, inner := range x {
			if inner != nil && fileKeys[k] {
				return true
			}
			if !notContent[k] && !(k == "input" && kind == "tool_use") && hasFile(inner) {
				return true
			}
		}
	}
	return false
}
