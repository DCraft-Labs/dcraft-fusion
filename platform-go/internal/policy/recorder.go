package policy

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
)

const maxBlocked = 1000 // ledger entries kept between flushes; the rest are only counted

type countKey struct {
	minute                                      time.Time
	module, policy, subject, decision, modeName string
}

type blocked struct {
	subject, target string
	finding         contract.Finding
	at              time.Time
}

// Recorder sums decisions per minute and sends them to the control plane. It never
// makes a query wait. Queries that were blocked also go to the evidence ledger.
type Recorder struct {
	CP      *cp.Client
	BankID  *string
	mu      sync.Mutex
	counts  map[countKey]*contract.Decision
	blocked []blocked
	dropped int
}

func (r *Recorder) Record(q contract.Question, caller Identity, found []contract.Finding) {
	now := time.Now().UTC()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.counts == nil {
		r.counts = map[countKey]*contract.Decision{}
	}
	for _, f := range found {
		k := countKey{now.Truncate(time.Minute), f.Module, f.PolicyID, caller.Key, f.Effect.String(), f.Mode}
		d := r.counts[k]
		if d == nil {
			id := f.PolicyID
			d = &contract.Decision{Minute: k.minute, Module: k.module, PolicyID: &id, Subject: k.subject,
				Decision: k.decision, Mode: k.modeName}
			r.counts[k] = d
		}
		d.Count++
		d.EstimatedBytes += f.Bytes
		d.EstimatedUSD += f.USD
		if f.Effect == contract.Deny && f.Mode == contract.ModeEnforce {
			if len(r.blocked) >= maxBlocked {
				r.dropped++
				continue
			}
			target := q.Tool
			if target == "" && len(q.Tables) > 0 {
				target = q.Tables[0].Ref
			}
			r.blocked = append(r.blocked, blocked{caller.Key, target, f, now})
		}
	}
}

// Run flushes every interval until ctx ends, then once more.
func (r *Recorder) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			last, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			r.flush(last)
			cancel()
			return
		case <-t.C:
			r.flush(ctx)
		}
	}
}

func (r *Recorder) flush(ctx context.Context) {
	r.mu.Lock()
	counts, denied, dropped := r.counts, r.blocked, r.dropped
	r.counts, r.blocked, r.dropped = nil, nil, 0
	r.mu.Unlock()

	batch := make([]contract.Decision, 0, len(counts))
	for _, d := range counts {
		batch = append(batch, *d)
	}
	for len(batch) > 0 {
		n := min(len(batch), 5000)
		if err := r.CP.Decisions(ctx, r.BankID, batch[:n]); err != nil {
			slog.Error("decision counts lost", "rows", n, "err", err)
		}
		batch = batch[n:]
	}
	for i, b := range denied {
		body := map[string]any{"policy": b.finding.PolicyID, "version": b.finding.Version,
			"reason": b.finding.Reason, "target": b.target, "at": b.at.Format(time.RFC3339Nano)}
		if err := r.CP.Evidence(ctx, r.BankID, "service:policyd", "query_decision", b.subject, body); err != nil {
			dropped += len(denied) - i
			slog.Error("evidence of blocked queries not stored", "err", err)
			break
		}
	}
	if dropped > 0 {
		slog.Warn("blocked queries counted but missing from the ledger", "count", dropped)
	}
}
