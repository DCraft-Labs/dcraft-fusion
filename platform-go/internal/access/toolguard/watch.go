package toolguard

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/instructions"
	"dcraft/platform/internal/policy"
)

const (
	maxTools = 20_000 // a server could invent new names for ever
	maxText  = 20_000 // letters of a definition that a person gets to see; the hash covers all of it
	again    = 10 * time.Minute
)

// Watch notices when the description of a tool changes and when a description or an answer gives
// orders to the model. A description that is seen for the first time counts as approved, unless it
// gives orders. It never makes a call wait: what it saw is sent in the background.
type Watch struct {
	CP     Sender
	BankID *string

	settings atomic.Pointer[checks]
	mu       sync.Mutex
	stopped  map[string]string  // tool -> hash of the definition that no person has approved yet
	sent     map[string]sending // so that every list does not report the same again
	waiting  map[string]Definition
	answers  map[string]Answers
}

type sending struct {
	hash string
	at   time.Time
}

// checks are the options of the access module: "off", "watch" or "block".
type checks struct {
	of      *policy.State
	Tools   string `json:"tool_changes"`
	Answers string `json:"tool_answers"`
}

// Definition is one tool as its server describes it.
type Definition struct {
	Tool       string   `json:"tool"`
	Hash       string   `json:"hash"`
	Text       string   `json:"text"`
	Rules      []string `json:"rules"`
	Why        string   `json:"why,omitempty"`
	Passage    string   `json:"passage,omitempty"`
	Suspicious bool     `json:"suspicious"`
}

// Answers counts what one tool returned. The texts stay here.
type Answers struct {
	Tool    string   `json:"tool"`
	Rules   []string `json:"rules"`
	Why     string   `json:"why"`
	Count   int      `json:"count"`
	Blocked bool     `json:"blocked"`
}

func (w *Watch) checks(s *policy.State) *checks {
	c := w.settings.Load()
	if c == nil || c.of != s {
		c = &checks{of: s}
		_ = json.Unmarshal(s.Options[contract.ModuleAccess], c) // not there: off
		w.settings.Store(c)
	}
	return c
}

func on(mode string) bool { return mode == contract.ModeWatch || mode == "block" }

// held says why a tool must not be called now, or "".
func (w *Watch) held(s *policy.State, tool string) string {
	if w == nil || w.checks(s).Tools != "block" {
		return ""
	}
	pin, known := s.Tools[tool]
	w.mu.Lock()
	hash := w.stopped[tool]
	w.mu.Unlock()
	if known && pin.State != "approved" || hash != "" && (!known || hash != pin.Approved) {
		return "the description of " + tool + " is new or was changed, and a person has to approve it first"
	}
	return ""
}

// item looks at one entry of a list. It returns false when the entry must be hidden.
func (w *Watch) item(s *policy.State, method string, services []string, nameKey, prefix, name string, def map[string]any) bool {
	if w == nil || !on(w.checks(s).Tools) {
		return true
	}
	if method == "resources/list" { // files come and go and change their size: only orders count here
		p := worst(def, func(p *instructions.Passage) bool { return p.Weight >= instructions.Held })
		if p == nil {
			return true
		}
		w.noteAnswer(strings.Join(services, ",")+"/"+prefix+"list", p, w.checks(s).Tools == "block")
		return w.checks(s).Tools != "block"
	}
	own := make(map[string]any, len(def))
	for k, v := range def {
		own[k] = v
	}
	show := true
	for _, c := range candidates(services, name, nameKey != "name") { // more than one only when server names overlap
		own[nameKey] = c[1] // the gateway adds the server's name only when it serves several as one
		show = w.see(s, c[0]+"/"+prefix+c[1], own) && show
	}
	return show
}

// welcome checks the text with which a server greets the model.
func (w *Watch) welcome(s *policy.State, services []string, result []byte) ([]byte, *Refusal) {
	if w == nil || !on(w.checks(s).Tools) || len(result) == 0 {
		return nil, nil
	}
	var body map[string]any
	if decode(result, &body) != nil {
		return nil, nil // nothing here is for the model
	}
	text, _ := body["instructions"].(string)
	if text == "" || w.see(s, strings.Join(services, ",")+"/instructions:", map[string]any{"instructions": text}) {
		return nil, nil
	}
	delete(body, "instructions")
	return encode(body)
}

// see compares a definition with the approved one, reports news, and says whether it may be shown.
func (w *Watch) see(s *policy.State, tool string, def map[string]any) bool {
	raw, no := encode(def) // keys in order, so the same definition has the same hash
	if no != nil {
		return false
	}
	sum := sha256.Sum256(raw)
	hash := hex.EncodeToString(sum[:])
	block := w.checks(s).Tools == "block"
	pin, known := s.Tools[tool]
	if known && (hash == pin.Approved || hash == pin.Seen) {
		ok := pin.State == "approved" && hash == pin.Approved
		w.hold(tool, hash, !ok)
		return ok || !block
	}
	p := worst(def, func(p *instructions.Passage) bool { return p.Top >= 2 || p.Weight >= instructions.Held })
	ok := !known && p == nil
	if !w.hold(tool, hash, !ok) {
		return !block // too many tools: what cannot be kept in mind is not trusted
	}
	d := Definition{Tool: tool, Hash: hash, Text: shorten(string(raw)), Rules: []string{}, Suspicious: p != nil}
	if p != nil {
		d.Rules, d.Why, d.Passage = p.Rules, instructions.Why(p), p.Text
	}
	w.report(d)
	return ok || !block
}

// hold remembers whether a tool waits for a person. It returns false when there is no room.
func (w *Watch) hold(tool, hash string, stop bool) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !stop {
		delete(w.stopped, tool)
		return true
	}
	if w.stopped == nil {
		w.stopped = map[string]string{}
	}
	if _, there := w.stopped[tool]; !there && len(w.stopped) >= maxTools {
		return false
	}
	w.stopped[tool] = hash
	return true
}

func (w *Watch) report(d Definition) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.sent == nil {
		w.sent, w.waiting = map[string]sending{}, map[string]Definition{}
	}
	last, there := w.sent[d.Tool]
	if last.hash == d.Hash && time.Since(last.at) < again || !there && len(w.sent) >= maxTools {
		return
	}
	w.sent[d.Tool] = sending{d.Hash, time.Now()}
	w.waiting[d.Tool] = d
}

// answer says what is wrong with the answer of a tool, and whether it must be stopped.
func (w *Watch) answer(s *policy.State, method, tool string, result []byte) (why string, stop bool) {
	if w == nil || !on(w.checks(s).Answers) || len(result) == 0 {
		return "", false
	}
	var body any
	if decode(result, &body) != nil {
		return "", false // refused before
	}
	wanted := func(p *instructions.Passage) bool { return p.Weight >= instructions.Held }
	if method == "prompts/get" || method == "skills/get" || strings.Contains(tool, "/resource:skill://") {
		// Giving orders is what these are for. Only what no honest one needs counts.
		wanted = func(p *instructions.Passage) bool { return p.Top >= instructions.Held }
	}
	p := worst(body, wanted)
	if p == nil {
		return "", false
	}
	stop = w.checks(s).Answers == "block"
	w.noteAnswer(tool, p, stop)
	return instructions.Why(p), stop
}

func (w *Watch) noteAnswer(tool string, p *instructions.Passage, blocked bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.answers == nil {
		w.answers = map[string]Answers{}
	}
	a, there := w.answers[tool]
	if !there && len(w.answers) >= 1000 {
		return
	}
	a.Tool, a.Why, a.Blocked = tool, instructions.Why(p), a.Blocked || blocked
	a.Count++
	for _, r := range p.Rules {
		if !slices.Contains(a.Rules, r) {
			a.Rules = append(a.Rules, r)
		}
	}
	w.answers[tool] = a
}

// worst returns the heaviest passage that counts in all texts of a JSON value.
func worst(v any, counts func(*instructions.Passage) bool) *instructions.Passage {
	var out *instructions.Passage
	var walk func(v any, deep int)
	walk = func(v any, deep int) {
		switch x := v.(type) {
		case map[string]any:
			if isBinary(x) {
				return
			}
			for k, inner := range x {
				walk(k, deep)
				walk(inner, deep)
			}
		case []any:
			for _, inner := range x {
				walk(inner, deep)
			}
		case string:
			if len(x) < 12 {
				return
			}
			if t := strings.TrimSpace(x); deep < 5 && len(t) > 1 && (t[0] == '{' || t[0] == '[') {
				var inner any
				if decode([]byte(t), &inner) == nil {
					walk(inner, deep+1)
					return
				}
			}
			found := instructions.Find(x)
			for i := range found {
				if counts(&found[i]) && (out == nil || found[i].Weight > out.Weight) {
					out = &found[i]
				}
			}
		}
	}
	walk(v, 0)
	return out
}

func shorten(text string) string {
	if len(text) <= maxText {
		return text
	}
	cut := maxText
	for !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + " …"
}
