package policy

import (
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"dcraft/platform/internal/contract"
)

// Input is everything an evaluator may use. Evaluators must not do network or disk work.
type Input struct {
	State    *State
	Policy   contract.Policy
	Question contract.Question
	Caller   Identity
	OnBehalf *Identity // the person behind an agent, when the question names one
}

// Evaluator applies one policy. It returns nil when the policy has nothing to say.
type Evaluator func(Input) *contract.Finding

type Engine struct {
	// MaxAge is how long rules stay trusted without hearing from the control plane.
	MaxAge     time.Duration
	Record     func(q contract.Question, caller Identity, findings []contract.Finding)
	state      atomic.Pointer[State]
	seen       atomic.Int64 // unix nanoseconds of the last successful check
	evaluators map[string]Evaluator
}

func NewEngine(maxAge time.Duration) *Engine {
	return &Engine{MaxAge: maxAge, evaluators: map[string]Evaluator{}}
}

// Register sets the evaluator of a module. Call it before serving.
func (e *Engine) Register(module string, ev Evaluator) { e.evaluators[module] = ev }

// Load installs new rules. Confirm says the current ones are still up to date.
func (e *Engine) Load(b contract.Bundle) { e.state.Store(NewState(b)); e.Confirm() }
func (e *Engine) Confirm()               { e.seen.Store(time.Now().UnixNano()) }

// State returns the current rules, or nil when there are none we can trust.
func (e *Engine) State() *State {
	if time.Since(time.Unix(0, e.seen.Load())) > e.MaxAge {
		return nil
	}
	return e.state.Load()
}

func failsClosed(module string) bool { return module != contract.ModuleCost }

// Decide evaluates the policies of the given modules. The strictest enforced one wins.
func (e *Engine) Decide(q contract.Question, modules ...string) contract.Answer {
	return e.decide(q, true, modules)
}

// Check answers like Decide but records nothing: for trying out rules and for reports.
func (e *Engine) Check(q contract.Question, modules ...string) contract.Answer {
	return e.decide(q, false, modules)
}

func (e *Engine) decide(q contract.Question, record bool, modules []string) contract.Answer {
	s := e.State()
	if s == nil {
		if slices.ContainsFunc(modules, failsClosed) {
			return contract.Answer{Decision: contract.Deny.String(), Reason: "access rules are not available"}
		}
		return contract.Answer{Decision: contract.Allow.String(), Reason: "cost rules are not available"}
	}
	in := Input{State: s, Question: q, Caller: s.Resolve(q.Who)}
	if q.OnBehalfOf != "" {
		id := s.Resolve(q.OnBehalfOf)
		in.OnBehalf = &id
	}
	var found []contract.Finding
	for _, p := range s.Policies {
		if !slices.Contains(modules, p.Module) || (!CoversEngine(p.Scope, q.Engine) && !isAllowRule(p)) {
			continue
		}
		in.Policy = p
		f := e.evaluate(in)
		if f == nil {
			continue
		}
		f.PolicyID, f.Version, f.Module, f.Mode = p.ID, p.Version, p.Module, p.Mode
		found = append(found, *f)
	}
	if record && e.Record != nil {
		e.Record(q, in.Caller, found)
	}
	if in.off() && slices.ContainsFunc(modules, failsClosed) { // also when no rule is on
		return contract.Answer{Decision: contract.Deny.String(), Reason: disabled}
	}
	return combine(found)
}

const disabled = "this agent is disabled"

func (in Input) off() bool { return in.Caller.Off || (in.OnBehalf != nil && in.OnBehalf.Off) }

func (e *Engine) evaluate(in Input) (f *contract.Finding) {
	closed := failsClosed(in.Policy.Module)
	unknown := !in.Caller.Known || (in.OnBehalf != nil && !in.OnBehalf.Known)
	if in.off() && closed {
		return &contract.Finding{Effect: contract.Deny, Reason: disabled}
	}
	if unknown && closed {
		return &contract.Finding{Effect: contract.Deny, Reason: "unknown user or agent"}
	}
	covered := CoversSubject(in.Policy.Scope, in.Caller) ||
		(in.OnBehalf != nil && CoversSubject(in.Policy.Scope, *in.OnBehalf))
	if !covered {
		return nil
	}
	defer func() { // a bug in one rule must not open the gate, or take the service down
		if r := recover(); r != nil {
			f = nil
			if closed {
				f = &contract.Finding{Effect: contract.Deny, Reason: "this rule could not be evaluated"}
			}
		}
	}()
	ev := e.evaluators[in.Policy.Module]
	if ev == nil {
		if closed {
			return &contract.Finding{Effect: contract.Deny, Reason: "no evaluator for " + in.Policy.Module}
		}
		return nil
	}
	return ev(in)
}

// isAllowRule: an allow rule limits its subjects to what it covers, so its evaluator must see
// it on every engine. Skipping it elsewhere would leave those engines without any limit.
func isAllowRule(p contract.Policy) bool {
	return p.Module == contract.ModuleAccess && p.Rule.Effect == contract.Allow.String()
}

// CoversEngine reports whether a policy applies to this engine.
func CoversEngine(sc contract.Scope, engine string) bool {
	return len(sc.Engines) == 0 || engine == "" || matchAny(sc.Engines, engine)
}

func combine(found []contract.Finding) contract.Answer {
	worst := contract.Allow
	var a contract.Answer
	for _, f := range found {
		ref := fmt.Sprintf("%s@%d", f.PolicyID, f.Version)
		if f.Mode != contract.ModeEnforce {
			if f.Effect > contract.Allow {
				a.Watched = append(a.Watched, contract.Watched{Decision: f.Effect.String(), Policy: ref, Reason: f.Reason})
			}
			continue
		}
		// Masks and row filters of different policies all apply together.
		a.Masks = append(a.Masks, f.Masks...)
		a.Filters = append(a.Filters, f.Filters...)
		if f.Effect > worst {
			worst, a.Reason, a.Policy = f.Effect, f.Reason, ref
		}
	}
	a.Decision = worst.String()
	if worst == contract.Deny {
		a.Masks, a.Filters = nil, nil
	}
	return a
}
