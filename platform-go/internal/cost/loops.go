package cost

import (
	"sync"
	"time"

	"dcraft/platform/internal/contract"
)

const (
	maxWindow = 60    // minutes
	maxLoops  = 20000 // callers times queries watched at once
	maxOnce   = 50000 // refused queries remembered for a day
)

var (
	repeats = &loopStore{seen: map[loopKey]*loopCount{}}
	refused = &refusals{}
)

// loopStore counts how often each caller ran nearly the same query (values ignored) in the
// last hour. Each copy of policyd counts what it lets through itself. Refused queries are not
// counted, so a caller in a loop is slowed down to the limit, not shut out for good.
type loopStore struct {
	mu   sync.Mutex
	seen map[loopKey]*loopCount
}

type loopKey struct{ subject, print string }

type loopCount struct {
	last   int64 // minute of the newest run
	minute [maxWindow]uint32
}

func (l *loopStore) add(subject, print string, now time.Time) {
	m := now.Unix() / 60
	l.mu.Lock()
	defer l.mu.Unlock()
	k := loopKey{subject, print}
	c := l.seen[k]
	if c == nil {
		if len(l.seen) >= maxLoops {
			for old, v := range l.seen {
				if v.last <= m-maxWindow {
					delete(l.seen, old)
				}
			}
			if len(l.seen) >= maxLoops {
				clear(l.seen) // forgetting lets queries through, which is the safe side for cost
			}
		}
		c = &loopCount{last: m}
		l.seen[k] = c
	}
	c.forward(m)
	c.minute[m%maxWindow]++
}

// forward empties the minutes that have passed since the last run.
func (c *loopCount) forward(m int64) {
	if m-c.last >= maxWindow {
		c.minute = [maxWindow]uint32{}
	} else {
		for i := c.last + 1; i <= m; i++ {
			c.minute[i%maxWindow] = 0
		}
	}
	c.last = max(c.last, m)
}

// runs counts the runs of the last minutes. free is when the oldest of them stops counting.
func (l *loopStore) runs(subject, print string, minutes int, now time.Time) (n int, free int) {
	m := now.Unix() / 60
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.seen[loopKey{subject, print}]
	if c == nil {
		return 0, 0
	}
	c.forward(m)
	for back := minutes - 1; back >= 0; back-- {
		if v := c.minute[(m-int64(back)+maxWindow)%maxWindow]; v > 0 {
			if n == 0 {
				free = minutes - back
			}
			n += int(v)
		}
	}
	return n, free
}

// refusals remembers what was refused today, so that a caller who tries the same query a
// hundred times does not count as a hundred savings.
type refusals struct {
	mu   sync.Mutex
	day  string
	seen map[[3]string]bool
}

// countOnce removes the size and cost from a refusal that was counted before.
func (r *refusals) countOnce(subject, exact string, found []contract.Finding) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if day := today(); r.day != day || len(r.seen) >= maxOnce {
		r.day, r.seen = day, map[[3]string]bool{}
	}
	for i := range found {
		if f := &found[i]; f.Effect == contract.Deny && f.Module == contract.ModuleCost {
			k := [3]string{subject, exact, f.PolicyID}
			if r.seen[k] {
				f.Bytes, f.USD = 0, 0
			}
			r.seen[k] = true
		}
	}
}

func exact(engine, sql string) string {
	tokens, _ := tokenize(sql, syntaxOf(engine))
	return exactPrint(tokens)
}
