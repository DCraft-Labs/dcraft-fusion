package toolguard

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
)

// Counter sums tool calls per minute, whether or not a rule covers them. The rows have no
// policy, which tells them apart from the decisions of single policies.
type Counter struct {
	CP     *cp.Client
	BankID *string
	mu     sync.Mutex
	counts map[countKey]int64
}

type countKey struct {
	minute            time.Time
	subject, decision string
}

func (c *Counter) Add(subject, decision string) {
	if len(subject) > 255 { // the longest the control plane stores
		subject = subject[:255]
	}
	k := countKey{time.Now().UTC().Truncate(time.Minute), subject, decision}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.counts == nil {
		c.counts = map[countKey]int64{}
	}
	c.counts[k]++
}

// Run sends the counts every interval until ctx ends, then once more.
func (c *Counter) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			last, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			c.flush(last)
			return
		case <-t.C:
			c.flush(ctx)
		}
	}
}

func (c *Counter) flush(ctx context.Context) {
	c.mu.Lock()
	counts := c.counts
	c.counts = nil
	c.mu.Unlock()
	batch := make([]contract.Decision, 0, len(counts))
	for k, n := range counts {
		batch = append(batch, contract.Decision{Minute: k.minute, Module: contract.ModuleAccess,
			Subject: k.subject, Decision: k.decision, Mode: contract.ModeEnforce, Count: n})
	}
	for len(batch) > 0 {
		n := min(len(batch), 5000)
		if err := c.CP.Decisions(ctx, c.BankID, batch[:n]); err != nil {
			slog.Error("counts of tool calls lost", "rows", n, "err", err)
		}
		batch = batch[n:]
	}
}
