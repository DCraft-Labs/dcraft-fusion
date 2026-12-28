// Package toolguard decides on calls of AI tools (MCP) and cleans what they return.
package toolguard

import (
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"

	"dcraft/platform/internal/access"
	"dcraft/platform/internal/access/journal"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

// Refusal is an answer the agent may read.
type Refusal struct{ Reason string }

func refuse(reason string) *Refusal { return &Refusal{Reason: reason} }

// Guard answers for the AI-tool gateway.
//
// Tools are named "<server>/<tool>". Other things a server offers get a prefix:
// "<server>/prompt:<name>", "<server>/resource:<uri>", "<server>/task:<id>".
type Guard struct {
	Engine *policy.Engine
	// Lake servers send every query through the SQL gateway, which knows the exact tables and
	// columns. Their results are still searched for personal values.
	Lake  []string
	Count func(subject, decision string) // one tool call; may be nil
	Log   func(journal.Call)             // one call with its reason; may be nil
	// Cost says why the cost rules refuse a query, or "". The SQL gateway refuses it too, but
	// does not tell the agent why. May be nil.
	Cost func(sql string, callers []access.Caller) string
	// Watch looks for changed tools and for hidden orders to the model. May be nil.
	Watch *Watch
}

var modules = []string{contract.ModuleAccess, contract.ModuleResidency}

// Granted is what the request step tells the response step, because a response does not say
// which tool it belongs to. It travels through the gateway, never through the client.
type Granted struct {
	Tool   string
	Tables []string
}

func (g Granted) Map() map[string]any {
	tables := make([]any, 0, len(g.Tables))
	for _, t := range g.Tables {
		tables = append(tables, t)
	}
	return map[string]any{"tool": g.Tool, "tables": tables}
}

func grantedFrom(v any) (g Granted) {
	m, _ := v.(map[string]any)
	g.Tool, _ = m["tool"].(string)
	list, _ := m["tables"].([]any)
	for _, t := range list {
		if s, ok := t.(string); ok {
			g.Tables = append(g.Tables, s)
		}
	}
	return g
}

// Methods that only open or keep up a session. They need a known caller and nothing else.
var sessionMethods = []string{"initialize", "server/discover", "ping", "logging/setLevel"}

func isList(method string) bool { return strings.HasSuffix(method, "/list") }

// callers checks who is calling. Without a usable identity nothing passes, whatever the rules say.
func (g *Guard) callers(meta map[string]any) (*policy.State, []access.Caller, *Refusal) {
	s := g.Engine.State()
	if s == nil {
		return nil, nil, refuse("the access rules are not available")
	}
	c := access.Callers(s, access.ClaimsFrom(meta))
	if len(c) == 0 {
		return nil, nil, refuse("the sign-in token does not say who is calling")
	}
	return s, c, nil
}

// Request decides before a call reaches the tool server.
func (g *Guard) Request(services []string, method string, meta map[string]any, params []byte) (Granted, *Refusal) {
	var asked asked
	out, no := g.request(services, method, meta, params, &asked)
	if asked.tool != "" || no != nil { // opening a session and listing tools are not calls
		if asked.tool == "" {
			asked.tool = strings.Join(services, ",") + "/" + method
		}
		g.log("tool", "mcp:"+strings.Join(services, ","), asked, meta, no, 0)
	}
	return out, no
}

// asked is what is known about a call when it is decided.
type asked struct {
	tool   string
	tables []string
	answer contract.Answer
}

// log notes one call. A refusal that no rule gave, such as an unreadable call, is noted too.
func (g *Guard) log(action, engine string, q asked, meta map[string]any, no *Refusal, hidden int) {
	if g.Log == nil {
		return
	}
	s, a := g.Engine.State(), q.answer
	if no != nil {
		a.Decision, a.Reason = contract.Deny.String(), no.Reason
	}
	claims := access.ClaimsFrom(meta)
	var callers []access.Caller
	if s != nil {
		callers = access.Callers(s, claims)
	}
	c := journal.Answer(s, callers, a)
	if len(callers) == 0 {
		c.Subject += claims.Subject
	}
	c.Action, c.Engine, c.Target, c.Tables, c.Hidden = action, engine, q.tool, q.tables, hidden
	g.Log(c)
}

func (g *Guard) request(services []string, method string, meta map[string]any, params []byte, note *asked) (Granted, *Refusal) {
	s, callers, no := g.callers(meta)
	if no != nil {
		return Granted{}, no
	}
	if slices.Contains(sessionMethods, method) || isList(method) {
		a := access.DecideAll(g.Engine.Check, contract.Question{Action: "tool"}, callers, modules...)
		if a.Decision == contract.Deny.String() {
			return Granted{}, refuse(a.Reason)
		}
		return Granted{}, nil
	}
	if method == "subscriptions/listen" {
		note.tool = strings.Join(services, ",") + "/listen"
		return Granted{}, g.each(services, "listen", callers)
	}
	if len(services) != 1 {
		return Granted{}, refuse("a call must go to exactly one tool server")
	}
	// Not a struct: Go would accept "NAME" for "name", and the tool server would read the other one.
	var p map[string]any
	if len(params) > 0 {
		if err := decode(params, &p); err != nil {
			return Granted{}, refuse("the call could not be read")
		}
	}
	text := func(key string) string { s, _ := p[key].(string); return s }
	args, isObject := p["arguments"].(map[string]any)
	if p["arguments"] != nil && !isObject {
		return Granted{}, refuse("the arguments of the call are not an object")
	}
	item := itemOf(method, text("name"), text("uri"), text("taskId"))
	if item == "" {
		return Granted{}, refuse("the method " + method + " is not supported")
	}
	server := services[0]
	out := Granted{Tool: server + "/" + item}
	if why := g.Watch.held(s, out.Tool); why != "" {
		note.tool = out.Tool
		return Granted{}, refuse(why)
	}
	if !g.isLake(server) {
		out.Tables = namedTables(s, args)
	}
	a := g.ask(server, out, args, callers)
	note.tool, note.tables, note.answer = out.Tool, out.Tables, a
	if method == "tools/call" && g.Count != nil {
		g.Count(s.Resolve(callers[0].Who).Key, a.Decision)
	}
	switch {
	case a.Decision == contract.Deny.String():
		return Granted{}, refuse(a.Reason)
	case len(a.Filters) > 0:
		return Granted{}, refuse("only some rows of " + a.Filters[0].Table + " are allowed, and this tool cannot be limited to them")
	}
	if sql, _ := args["sql"].(string); sql != "" && g.Cost != nil && method == "tools/call" && g.isLake(server) {
		if why := g.Cost(sql, callers); why != "" {
			return Granted{}, refuse(why)
		}
	}
	return out, nil
}

func itemOf(method, name, uri, task string) string {
	switch method {
	case "tools/call":
		return name
	case "prompts/get":
		return prefixed("prompt:", name)
	case "resources/read", "resources/directory/read", "skills/get":
		return prefixed("resource:", uri)
	case "tasks/get", "tasks/result", "tasks/update", "tasks/cancel":
		return prefixed("task:", task)
	}
	return ""
}

func prefixed(prefix, name string) string {
	if name == "" {
		return ""
	}
	return prefix + name
}

// ask records the decision, because this call is really about to happen.
func (g *Guard) ask(server string, to Granted, args map[string]any, callers []access.Caller) contract.Answer {
	q := contract.Question{Action: "tool", Engine: "mcp:" + server, Tool: to.Tool, Args: args}
	for _, t := range to.Tables {
		q.Tables = append(q.Tables, contract.Table{Ref: t}) // no column list: every column
	}
	return access.DecideAll(g.Engine.Decide, q, callers, modules...)
}

func (g *Guard) each(services []string, item string, callers []access.Caller) *Refusal {
	if len(services) == 0 {
		return refuse("the call names no tool server")
	}
	for _, server := range services {
		if a := g.ask(server, Granted{Tool: server + "/" + item}, nil, callers); a.Decision == contract.Deny.String() {
			return refuse(a.Reason)
		}
	}
	return nil
}

func (g *Guard) isLake(server string) bool { return slices.Contains(g.Lake, server) }

// Response decides on what a tool server returned. It returns the cleaned result, or nil when
// nothing had to change.
func (g *Guard) Response(services []string, method string, meta map[string]any, result []byte) ([]byte, *Refusal) {
	out, hidden, no := g.response(services, method, meta, result)
	if no != nil || hidden > 0 { // the call itself was noted before; this says what became of its answer
		to := grantedFrom(meta["granted"])
		if to.Tool == "" {
			to.Tool = strings.Join(services, ",") + "/" + method
		}
		g.log("tool", "mcp:"+strings.Join(services, ","), asked{to.Tool, to.Tables, hiddenIn("the result")}, meta, no, hidden)
	}
	return out, no
}

func hiddenIn(what string) contract.Answer {
	return contract.Answer{Decision: contract.Mask.String(), Reason: "personal data was hidden in " + what}
}

func (g *Guard) response(services []string, method string, meta map[string]any, result []byte) ([]byte, int, *Refusal) {
	s, callers, no := g.callers(meta)
	if no != nil {
		return nil, 0, no
	}
	switch {
	case slices.Contains(sessionMethods, method):
		out, no := g.Watch.welcome(s, services, result)
		return out, 0, no
	case isList(method):
		out, no := g.filterList(s, services, method, callers, result)
		return out, 0, no
	case method == "subscriptions/listen":
		return nil, 0, nil // decided before the call; the answer carries no data
	}
	if len(services) != 1 {
		return nil, 0, refuse("a result must come from exactly one tool server")
	}
	server, to := services[0], grantedFrom(meta["granted"])
	// The gateway asks about these only after the call.
	late := map[string]string{"completion/complete": "completion", "resources/subscribe": "subscribe",
		"resources/unsubscribe": "subscribe"}
	if item := late[method]; item != "" {
		to = Granted{Tool: server + "/" + item}
		if a := g.ask(server, to, nil, callers); a.Decision == contract.Deny.String() {
			return nil, 0, refuse(a.Reason)
		}
	} else if !strings.HasPrefix(to.Tool, server+"/") {
		return nil, 0, refuse("the result cannot be matched to a checked call")
	}
	c := cleaner{guard: g, state: s, callers: callers, server: server, engine: "mcp:" + server, to: to, kinds: map[string]string{}}
	out, no := c.clean(result)
	if no == nil {
		no = g.checkAnswer(s, server, method, meta, to, result)
	}
	return out, c.hidden, no
}

// checkAnswer looks for orders to the model in what a tool returned.
func (g *Guard) checkAnswer(s *policy.State, server, method string, meta map[string]any, to Granted, result []byte) *Refusal {
	why, stop := g.Watch.answer(s, method, to.Tool, result)
	switch {
	case why == "":
		return nil
	case stop:
		return refuse("the answer of " + to.Tool + " was held back, because " + why)
	}
	g.log("tool", "mcp:"+server, asked{to.Tool, to.Tables, contract.Answer{Decision: contract.Allow.String(),
		Reason: "the answer was passed on, but " + why}}, meta, nil, 0)
	return nil
}

func decode(raw []byte, into any) error {
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.UseNumber() // keeps long numbers exact
	if err := d.Decode(into); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("text after the JSON value") // somebody else may read that part
	}
	return nil
}
