package salesforce

import (
	"context"
	"sync"
	"time"

	"dcraft/platform/internal/connect/appkit"
)

// beside reads something again and again next to the main work. It uses appkit.Crowd, which can
// only carry people, while the rules that decide the rows of access must arrive with them.
type beside[T any] struct {
	crowd  appkit.Crowd
	mu     sync.Mutex
	newest *T
}

// start begins at once. read returns how long to wait at least from its beginning to the next one.
func (b *beside[T]) start(ctx context.Context, every time.Duration, read func(context.Context) (*T, time.Duration, error)) {
	b.crowd.Every = every
	b.crowd.Read = func(ctx context.Context) ([]appkit.Principal, error) {
		got, least, err := read(ctx)
		if err != nil {
			return nil, err
		}
		b.mu.Lock()
		b.newest = got
		b.mu.Unlock()
		b.crowd.Every = max(every, least) // read by this same goroutine
		return nil, nil
	}
	b.crowd.Start(ctx)
}

// take returns the newest answer once, and the moment from which nothing is missing in it.
// It may be nil although ok is true: then the answer was already taken a moment ago.
func (b *beside[T]) take() (got *T, from time.Time, ok bool, err error) {
	_, from, ok, err = b.crowd.Take()
	if err != nil || !ok {
		return nil, from, false, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	got, b.newest = b.newest, nil
	return got, from, true, nil
}

// whilst waits for work that only asks Salesforce, and goes on with tick meanwhile. A slow answer
// must not keep somebody in a group. work must not touch what the main goroutine uses.
func whilst(ctx context.Context, tick func(context.Context) error, work func(context.Context) error) error {
	if err := tick(ctx); err != nil { // many quick answers would otherwise leave no time for it
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- appkit.Calm(func() error { return work(ctx) })() }()
	t := time.NewTicker(300 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-t.C:
			if err := tick(ctx); err != nil {
				return err
			}
		}
	}
}
