// Package worker claims jobs from the control plane and runs them.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sort"
	"sync"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
)

// Handler does one kind of job. The result is stored with the job and in the evidence
// ledger, so it must not contain personal data. ctx ends when the lease is lost.
type Handler func(ctx context.Context, job *contract.Job) (result any, err error)

type permanent struct{ error }

func (p permanent) Unwrap() error { return p.error }

// Permanent marks an error that trying again cannot fix.
func Permanent(err error) error { return permanent{err} }

type Worker struct {
	CP       *cp.Client
	Name     string
	Lease    time.Duration
	Idle     time.Duration // wait between claims when there is no work
	Parallel int
	handlers map[string]Handler
}

// Handle registers the handler for a job kind. Call it before Run.
func (w *Worker) Handle(kind string, h Handler) {
	if w.handlers == nil {
		w.handlers = map[string]Handler{}
	}
	if _, dup := w.handlers[kind]; dup {
		panic("two handlers for job kind " + kind)
	}
	w.handlers[kind] = h
}

// Run works until ctx ends.
func (w *Worker) Run(ctx context.Context) error {
	if len(w.handlers) == 0 {
		return errors.New("no job handlers registered")
	}
	kinds := make([]string, 0, len(w.handlers))
	for k := range w.handlers {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	var wg sync.WaitGroup
	for i := range max(w.Parallel, 1) {
		name := fmt.Sprintf("%s-%d", w.Name, i)
		wg.Go(func() { w.loop(ctx, name, kinds) })
	}
	wg.Wait()
	return ctx.Err()
}

func (w *Worker) loop(ctx context.Context, name string, kinds []string) {
	for ctx.Err() == nil {
		job, err := w.CP.Claim(ctx, name, kinds, w.Lease)
		if err != nil && ctx.Err() == nil {
			slog.Error("claim failed", "err", err)
		}
		if job == nil {
			select {
			case <-ctx.Done():
			case <-time.After(w.Idle):
			}
			continue
		}
		w.run(ctx, name, job)
	}
}

func (w *Worker) run(parent context.Context, name string, job *contract.Job) {
	log := slog.With("job", job.ID, "kind", job.Kind, "attempt", job.Attempt)
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	go w.keepLease(ctx, cancel, name, job)

	start := time.Now()
	result, err := call(ctx, w.handlers[job.Kind], job)
	if errors.Is(context.Cause(ctx), cp.ErrStale) {
		log.Warn("lease lost, leaving the job to its new owner")
		return
	}
	var p permanent
	retry := !errors.As(err, &p)
	// Report even while shutting down, so the job is not stuck until its lease ends.
	fctx, done := context.WithTimeout(context.WithoutCancel(parent), 15*time.Second)
	defer done()
	if ferr := w.CP.Finish(fctx, name, job, result, err, retry); ferr != nil {
		log.Error("could not report the outcome", "err", ferr)
	}
	log.Info("job done", "ok", err == nil, "err", err, "took", time.Since(start).Round(time.Millisecond))
}

func (w *Worker) keepLease(ctx context.Context, cancel context.CancelCauseFunc, name string, job *contract.Job) {
	t := time.NewTicker(w.Lease / 3)
	defer t.Stop()
	good := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			sent := time.Now()
			err := w.CP.Renew(ctx, name, job, w.Lease)
			if err == nil {
				good = sent
				continue
			}
			// Stop before the lease can run out: another worker may start on the same table.
			if errors.Is(err, cp.ErrStale) || time.Since(good) > w.Lease*2/3 {
				cancel(cp.ErrStale)
				return
			}
		}
	}
}

func call(ctx context.Context, h Handler, job *contract.Job) (result any, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v\n%s", r, debug.Stack())
		}
	}()
	return h(ctx, job)
}
