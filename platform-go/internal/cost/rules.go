package cost

import (
	"fmt"
	"strings"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

// evaluate applies one cost rule. It blocks only on what is certain, unless the rule says to
// judge a query by the most it could read. Otherwise a query that could not be estimated
// runs, and the finding says why.
func evaluate(in policy.Input) *contract.Finding {
	q := in.Question
	if q.SQL == "" {
		if q.Action == modelAction {
			return usedUp(in)
		}
		return nil
	}
	est := estimates.estimate(in.State, engineName(q.Engine), q.SQL)
	if !concerns(in.Policy.Scope, est) {
		return nil
	}
	f := &contract.Finding{Effect: contract.Allow}
	if est.Bytes != nil {
		f.Bytes = *est.Bytes
	}
	if est.USD != nil {
		f.USD = *est.USD
	}
	if why := broken(in, est); why != "" {
		f.Effect, f.Reason = contract.Deny, why
	} else if !est.sure() {
		f.Reason = "not checked: " + strings.Join(est.Reasons, "; ")
	}
	return f
}

// concerns reports whether a query reads a table of the scope. One whose tables are not
// known does.
func concerns(sc contract.Scope, est *Estimate) bool {
	for _, t := range est.Tables {
		if policy.CoversTable(sc, t) {
			return true
		}
	}
	return len(est.Tables) == 0
}

// broken says which limit of the rule the query breaks and how to make it cheaper, or "".
func broken(in policy.Input, est *Estimate) string {
	rule := in.Policy.Rule
	if why := looping(in, est); why != "" {
		return why
	}
	if why := tableLimits(in.Policy, est); why != "" {
		return why
	}
	about := "about"
	switch {
	case est.sure():
	case !rule.BlockUnsure:
		return ""
	case !est.bounded():
		return "its size cannot be told, and this rule refuses such queries: " + strings.Join(est.Reasons, "; ")
	default:
		about = "up to"
	}
	if est.Bytes == nil {
		return ""
	}
	if v := rule.MaxBytesPerQuery; v != nil && *est.Bytes > *v {
		return fmt.Sprintf("reads %s %s; the limit is %s. %s", about, size(*est.Bytes), size(*v), est.advice())
	}
	if est.USD == nil {
		return ""
	}
	if v := rule.MaxUSDPerQuery; v != nil && *est.USD > *v {
		return fmt.Sprintf("costs %s %s; the limit is %s. %s", about, usd(*est.USD), usd(*v), est.advice())
	}
	return overBudget(in, est, about)
}

func looping(in policy.Input, est *Estimate) string {
	rule := in.Policy.Rule
	if rule.MaxRepeats == nil || est.trivial() {
		return ""
	}
	minutes := min(max(rule.RepeatMinutes, 1), maxWindow)
	n, free := repeats.runs(in.Caller.Key, est.print(), minutes, time.Now())
	if n < *rule.MaxRepeats {
		return ""
	}
	return fmt.Sprintf("nearly the same query ran %d times in the last %d minutes; the limit is %d. "+
		"Use the result you already have, or ask for all values in one query. The next run is possible in about %d minutes",
		n, minutes, *rule.MaxRepeats, free)
}

func tableLimits(p contract.Policy, est *Estimate) string {
	rule := p.Rule
	for _, r := range est.Reads {
		judged := (r.Sure && est.clear) || (rule.BlockUnsure && r.Known)
		if !judged || !policy.CoversTable(p.Scope, r.Table) {
			continue
		}
		filtered := r.Filtered
		if r.Partitioned {
			filtered = r.PartitionFilter
		}
		if v := rule.RequireFilterOverBytes; v != nil && r.Bytes > *v && !filtered {
			return fmt.Sprintf("reads %s of %s without a filter; above %s one is required: %s",
				size(r.Bytes), r.Table, size(*v), r.filterHint())
		}
		if v := rule.BlockSelectStarOverBytes; v != nil && r.AllColumns && r.Bytes > *v {
			return fmt.Sprintf("SELECT * reads %s of %s; above %s name the columns you need",
				size(r.Bytes), r.Table, size(*v))
		}
	}
	return ""
}

type purse struct{ account, whose string }

type budget struct {
	limit       *float64
	spent       float64
	name, again string
}

func (p purse) budgets(rule contract.Policy) []budget {
	day, month := spending.spent(p.account, rule.Scope)
	return []budget{{rule.Rule.DailyUSDBudget, day, "daily", "at midnight UTC"},
		{rule.Rule.MonthlyUSDBudget, month, "monthly", "on the first day of next month, UTC"}}
}

// pursesOf returns everyone the rule covers: the caller, and the person behind an agent.
// Otherwise a person could pass their own budget by sending more agents.
func pursesOf(in policy.Input) (purses []purse) {
	scope := in.Policy.Scope
	if in.Policy.Rule.BudgetShared {
		purses = append(purses, purse{sharedAccount(in.Policy), "shared by everyone under this rule"})
	} else {
		if policy.CoversSubject(scope, in.Caller) {
			purses = append(purses, purse{in.Caller.Key, ""})
		}
		if p := in.OnBehalf; p != nil && p.Key != in.Caller.Key && policy.CoversSubject(scope, *p) {
			purses = append(purses, purse{p.Key, "of the person you work for"})
		}
	}
	return purses
}

func overBudget(in policy.Input, est *Estimate, about string) string {
	for _, p := range pursesOf(in) {
		for _, b := range p.budgets(in.Policy) {
			if b.limit != nil && b.spent+*est.USD > *b.limit {
				if p.whose == "" {
					return fmt.Sprintf("costs %s %s; %s of the %s budget of %s is already used. %s",
						about, usd(*est.USD), usd(b.spent), b.name, usd(*b.limit), est.advice())
				}
				// What others spent is not for this caller.
				return fmt.Sprintf("costs %s %s; that is more than what is left of the %s budget %s, %s. %s",
					about, usd(*est.USD), b.name, p.whose, usd(*b.limit), est.advice())
			}
		}
	}
	return ""
}

func (r TableRead) filterHint() string {
	if r.Partitioned {
		return "filter on " + strings.Join(r.partitions, " or ")
	}
	return "add a WHERE filter"
}

// advice names the table that costs most and the first thing that would make it cheaper.
func (e *Estimate) advice() string {
	var top TableRead
	for _, r := range e.Reads {
		if r.Bytes >= top.Bytes {
			top = r
		}
	}
	if top.Table == "" {
		return ""
	}
	out := fmt.Sprintf("Most of it is %s (%s)", top.Table, size(top.Bytes))
	switch {
	case top.Partitioned && !top.PartitionFilter:
		return out + ": " + top.filterHint() + " to read less"
	case top.AllColumns:
		return out + ": name the columns you need instead of SELECT *"
	case top.Partitioned:
		return out + ": ask for fewer values of " + strings.Join(top.partitions, " or ")
	}
	return out + ": read fewer columns"
}

// usd shows small amounts exactly enough to compare them with a limit.
func usd(v float64) string {
	if v > 0 && v < 0.01 {
		return fmt.Sprintf("$%.6f", v)
	}
	return fmt.Sprintf("$%.2f", v)
}

func size(n int64) string {
	v, unit := float64(n), 0
	names := []string{"bytes", "KB", "MB", "GB", "TB", "PB"}
	for v >= 1000 && unit < len(names)-1 {
		v, unit = v/1000, unit+1
	}
	if unit == 0 {
		return fmt.Sprintf("%d bytes", n)
	}
	return fmt.Sprintf("%.1f %s", v, names[unit])
}
