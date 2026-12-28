package cost

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/policy"
)

// Tokens of language models. The model gateway says after each call how many tokens it used, as
// the provider counted them. They are priced here and charged to the same accounts as queries,
// so one budget covers warehouses and models.
//
// What a call will cost is not known before it ends. So a budget refuses the next call once it is
// used up, and calls that run at that moment can pass it.

const (
	modelEngine = "model:"
	modelAction = "model"
)

// Tokens of one call. Cached are those of Input that the provider had kept.
type Tokens struct{ Input, Cached, Output int64 }

// price is nil without a price for each kind that was used. Cached tokens cost as much as the
// others when they have no price of their own.
func (t Tokens) price(o engineOptions) *float64 {
	if o.USDPerMillionInput == nil || (t.Output > 0 && o.USDPerMillionOutput == nil) {
		return nil
	}
	cached := *o.USDPerMillionInput
	if o.USDPerMillionCached != nil {
		cached = *o.USDPerMillionCached
	}
	kept := min(t.Cached, t.Input)
	usd := float64(t.Input-kept)**o.USDPerMillionInput + float64(kept)*cached
	if t.Output > 0 {
		usd += float64(t.Output) * *o.USDPerMillionOutput
	}
	usd /= 1e6
	return &usd
}

// ModelRefusal says why a cost rule refuses a call of a model, or "".
func ModelRefusal(e *policy.Engine, model string, callers []Caller) string {
	q := contract.Question{Action: modelAction, Engine: modelEngine + model}
	for _, c := range callers {
		q.Who, q.OnBehalfOf = c.Who, c.OnBehalfOf
		if e.Check(q, contract.ModuleCost).Decision == contract.Deny.String() {
			return "Cost rule: " + e.Decide(q, contract.ModuleCost).Reason
		}
	}
	return ""
}

// usedUp applies the budgets of a rule to a call of a model. The other limits are about queries,
// and a rule for certain tables is not about models.
func usedUp(in policy.Input) *contract.Finding {
	f := &contract.Finding{Effect: contract.Allow}
	if !everyTable(in.Policy.Scope) {
		return nil
	}
	for _, p := range pursesOf(in) {
		for _, b := range p.budgets(in.Policy) {
			if b.limit != nil && b.spent >= *b.limit {
				f.Effect = contract.Deny
				f.Reason = strings.TrimSpace("the "+b.name+" budget "+p.whose) + " of " + usd(*b.limit) + " is used up. It starts again " + b.again
				return f
			}
		}
	}
	return f
}

func everyTable(sc contract.Scope) bool {
	return len(sc.Tables) == 0 || slices.Contains(sc.Tables, "*")
}

// ChargeModel adds one finished call to what its caller, and the person behind an agent, spent.
func ChargeModel(e *policy.Engine, model string, callers []Caller, used Tokens) {
	state := e.State()
	if state == nil || len(callers) == 0 || state.Options[contract.ModuleCost] == nil {
		return
	}
	engine := engineName(modelEngine + model)
	price := used.price(readOptions(state).of(engine))
	caller := state.Resolve(callers[0].Who)
	who, person := []policy.Identity{caller}, ""
	if on := callers[0].OnBehalfOf; on != "" {
		if p := state.Resolve(on); p.Key != caller.Key {
			who, person = append(who, p), p.Key
		}
	}
	usd := 0.0
	if price != nil {
		usd = *price
	}
	for _, p := range state.Policies {
		if p.Module == contract.ModuleCost && p.Rule.BudgetShared && policy.CoversEngine(p.Scope, engine) && everyTable(p.Scope) &&
			slices.ContainsFunc(who, func(id policy.Identity) bool { return policy.CoversSubject(p.Scope, id) }) {
			spending.charge(sharedAccount(p), engine, usd, price == nil)
		}
	}
	for _, id := range who {
		spending.charge(id.Key, engine, usd, price == nil)
	}
	calls.add(tokenKey{engine[len(modelEngine):], caller.Key, person}, used, usd, price == nil)
}

// tokenLedger counts calls and tokens for the reports. Unlike the spending, each call is in it once.
type tokenLedger struct {
	mu   sync.Mutex
	days map[string]map[tokenKey]*tokenSum
}

type tokenKey struct{ model, caller, person string }

type tokenSum struct {
	Calls    int64   `json:"calls"`
	Input    int64   `json:"input_tokens"`
	Cached   int64   `json:"cached_tokens"`
	Output   int64   `json:"output_tokens"`
	USD      float64 `json:"usd"`
	Unpriced int64   `json:"unpriced"`
	changed  bool
}

type tokenRow struct {
	Day    string `json:"day"`
	Model  string `json:"model"`
	Caller string `json:"caller"`
	Person string `json:"person"`
	tokenSum
}

var calls = &tokenLedger{days: map[string]map[tokenKey]*tokenSum{}}

func (l *tokenLedger) add(k tokenKey, t Tokens, usd float64, unpriced bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	k = tokenKey{k.model[:min(len(k.model), 255)], k.caller[:min(len(k.caller), 255)], k.person[:min(len(k.person), 255)]}
	day := today()
	if l.days[day] == nil {
		l.days[day] = map[tokenKey]*tokenSum{}
	}
	s := l.days[day][k]
	if s == nil {
		s = &tokenSum{}
		l.days[day][k] = s
	}
	s.Calls, s.Input, s.Cached, s.Output, s.USD, s.changed = s.Calls+1, s.Input+t.Input, s.Cached+t.Cached, s.Output+t.Output, s.USD+usd, true
	if unpriced {
		s.Unpriced++
	}
}

// sync sends the totals of this copy that changed. They are absolute, so sending twice changes nothing.
func (l *tokenLedger) sync(ctx context.Context, client *cp.Client, bankID *string, instance string) error {
	rows, sent := []tokenRow{}, map[*tokenSum]tokenSum{}
	l.mu.Lock()
	for day, sums := range l.days {
		for k, s := range sums {
			if s.changed {
				rows = append(rows, tokenRow{day, k.model, k.caller, k.person, *s})
				sent[s] = *s
			}
		}
	}
	l.mu.Unlock()
	if len(rows) > 0 {
		if _, err := client.Do(ctx, http.MethodPost, "/cost/tokens", nil,
			map[string]any{"bank_id": bankID, "instance": instance, "rows": rows}, nil); err != nil {
			return err
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for day, sums := range l.days {
		left := false
		for _, s := range sums {
			if was, ok := sent[s]; ok && *s == was {
				s.changed = false
			}
			left = left || s.changed
		}
		if day < today() && !left {
			delete(l.days, day)
		}
	}
	return nil
}
