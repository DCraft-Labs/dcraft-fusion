package cost

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/policy"
)

// ledger holds what each caller has spent today and this month (UTC), by estimate.
//
// Several copies of policyd share it through the control plane: every two seconds each copy
// sends its own totals and gets back the sum of the others. Totals are absolute, so sending
// one twice changes nothing. What one copy lets through reaches the others after at most two
// exchanges, its own and theirs. A budget can therefore be passed by what the other copies let
// through in about four seconds, plus queries decided at the same moment. While the control
// plane is away, a copy sees its own spending and the last known sum of the rest. A copy that
// crashes loses what it had not sent: at most one interval.
type ledger struct {
	mu       sync.Mutex
	instance string
	mine     map[string]map[account]*amount // day -> totals of this copy
	day      string                         // the day others and earlier are about
	others   map[account]float64
	earlier  map[account]float64 // this month before that day, all copies
	asked    time.Time           // when earlier was last asked for
}

const monthEvery = time.Minute

type account struct{ subject, engine string }

type amount struct {
	usd                  float64
	queries, unestimated int64
	version, sent        int64
}

type spendRow struct {
	Day         string  `json:"day"`
	Subject     string  `json:"subject"`
	Engine      string  `json:"engine"`
	USD         float64 `json:"usd"`
	Queries     int64   `json:"queries"`
	Unestimated int64   `json:"unestimated"`
}

func newLedger() *ledger {
	return &ledger{instance: rand.Text(), mine: map[string]map[account]*amount{}, others: map[account]float64{}}
}

// accountOf cuts names to the length the control plane stores.
func accountOf(subject, engine string) account {
	return account{subject[:min(len(subject), 255)], engine[:min(len(engine), 100)]}
}

func today() string { return time.Now().UTC().Format(time.DateOnly) }

// spent returns what a subject used today and this month.
func (l *ledger) spent(subject string, sc contract.Scope) (usd, month float64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	day := today()
	subject = accountOf(subject, "").subject
	for a, v := range l.mine[day] {
		if a.subject == subject && policy.CoversEngine(sc, a.engine) {
			usd += v.usd
		}
	}
	if l.day == day {
		for a, v := range l.others {
			if a.subject == subject && policy.CoversEngine(sc, a.engine) {
				usd += v
			}
		}
	}
	if len(l.day) == len(day) && l.day[:7] == day[:7] {
		for a, v := range l.earlier {
			if a.subject == subject && policy.CoversEngine(sc, a.engine) {
				month += v
			}
		}
	}
	return usd, month + usd
}

// add charges one query. most is set when a budget judges unsure queries by the most they
// could read: then that is what they are charged, or a LIMIT would make every query free.
func (l *ledger) add(subject, engine string, est *Estimate, most bool) {
	usd := 0.0
	if est.USD != nil && (est.sure() || (most && est.bounded())) {
		usd = *est.USD
	}
	l.charge(subject, engine, usd, !est.sure())
}

func (l *ledger) charge(subject, engine string, usd float64, unsure bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	day := today()
	if l.mine[day] == nil {
		l.mine[day] = map[account]*amount{}
	}
	who := accountOf(subject, engine)
	v := l.mine[day][who]
	if v == nil {
		v = &amount{}
		l.mine[day][who] = v
	}
	v.queries++
	v.version++
	v.usd += usd
	if unsure {
		v.unestimated++
	}
}

// Charge wraps the recorder: a query that no enforced rule stopped is added to what its
// caller spent. Trial questions (/v1/check, estimates) are never recorded, so never charged.
func Charge(e *policy.Engine, next func(contract.Question, policy.Identity, []contract.Finding)) func(contract.Question, policy.Identity, []contract.Finding) {
	return func(q contract.Question, caller policy.Identity, found []contract.Finding) {
		state := e.State()
		if q.SQL != "" && state != nil {
			refused.countOnce(caller.Key, exact(engineName(q.Engine), q.SQL), found)
		}
		next(q, caller, found)
		if q.SQL == "" || state == nil || slices.ContainsFunc(found, func(f contract.Finding) bool {
			return f.Effect == contract.Deny && f.Mode == contract.ModeEnforce
		}) {
			return
		}
		engine := engineName(q.Engine)
		est := estimates.estimate(state, engine, q.SQL)
		who := []policy.Identity{caller}
		if q.OnBehalfOf != "" { // the person's own budget counts what their agents spend
			if person := state.Resolve(q.OnBehalfOf); person.Key != caller.Key {
				who = append(who, person)
			}
		}
		loops, most := false, false
		for _, p := range state.Policies {
			if p.Module != contract.ModuleCost {
				continue
			}
			loops = loops || p.Rule.MaxRepeats != nil
			if (p.Rule.DailyUSDBudget == nil && p.Rule.MonthlyUSDBudget == nil) ||
				!policy.CoversEngine(p.Scope, engine) || !concerns(p.Scope, est) ||
				!slices.ContainsFunc(who, func(id policy.Identity) bool { return policy.CoversSubject(p.Scope, id) }) {
				continue
			}
			most = most || p.Rule.BlockUnsure
			if p.Rule.BudgetShared {
				spending.add(sharedAccount(p), engine, est, p.Rule.BlockUnsure)
			}
		}
		for _, id := range who {
			spending.add(id.Key, engine, est, most)
		}
		if loops && !est.trivial() {
			repeats.add(caller.Key, est.print(), time.Now())
		}
	}
}

// sharedAccount is where the spending under a shared budget is added up. No caller can have
// this name: theirs start with user:, agent: or unknown:.
func sharedAccount(p contract.Policy) string { return "rule:" + p.ID }

// StartSync shares the totals and keeps the partition sizes fresh until the returned function
// is called, which sends the last totals.
func StartSync(client *cp.Client, bankID *string, every time.Duration) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	go partitions.keep(ctx, client, bankID)
	go shortcuts.keep(ctx, client, bankID)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(every)
		defer t.Stop()
		failing := false
		for {
			err := errors.Join(spending.sync(ctx, client, bankID), calls.sync(ctx, client, bankID, spending.instance))
			if (err != nil) != failing && ctx.Err() == nil {
				failing = err != nil
				slog.Warn("sharing the daily spend", "working", !failing, "err", err)
			}
			select {
			case <-ctx.Done():
				last, end := context.WithTimeout(context.Background(), 5*time.Second)
				defer end()
				if err := errors.Join(spending.sync(last, client, bankID), calls.sync(last, client, bankID, spending.instance)); err != nil {
					slog.Error("the last daily spend was not sent", "err", err)
				}
				return
			case <-t.C:
			}
		}
	}()
	return func() { cancel(); <-done }
}

func (l *ledger) sync(ctx context.Context, client *cp.Client, bankID *string) error {
	day := today()
	type mark struct {
		v       *amount
		version int64
	}
	var marks []mark
	rows := []spendRow{}
	l.mu.Lock()
	for d, accounts := range l.mine {
		for a, v := range accounts {
			if v.version != v.sent {
				rows = append(rows, spendRow{d, a.subject, a.engine, v.usd, v.queries, v.unestimated})
				marks = append(marks, mark{v, v.version})
			}
		}
	}
	// Earlier days hardly change, so they are asked for once in a while only.
	month := l.day != day || time.Since(l.asked) > monthEvery
	l.mu.Unlock()

	var out struct {
		Others  []spendRow `json:"others"`
		Earlier []spendRow `json:"earlier"`
	}
	if _, err := client.Do(ctx, http.MethodPost, "/cost/spend", nil,
		map[string]any{"bank_id": bankID, "instance": l.instance, "day": day, "rows": rows, "month": month}, &out); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, m := range marks {
		m.v.sent = m.version
	}
	for d, accounts := range l.mine {
		if d < day && !slices.ContainsFunc(values(accounts), func(v *amount) bool { return v.version != v.sent }) {
			delete(l.mine, d)
		}
	}
	l.day, l.others = day, make(map[account]float64, len(out.Others))
	for _, r := range out.Others {
		l.others[account{r.Subject, r.Engine}] += r.USD
	}
	if month {
		l.asked, l.earlier = time.Now(), make(map[account]float64, len(out.Earlier))
		for _, r := range out.Earlier {
			l.earlier[account{r.Subject, r.Engine}] += r.USD
		}
	}
	return nil
}

func values(m map[account]*amount) []*amount {
	out := make([]*amount, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}
