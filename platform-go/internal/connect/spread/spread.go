// Package spread does work on several processors and keeps its order.
package spread

import (
	"context"
	"runtime"
	"sync"
)

const most = 8 // goroutines for one piece of work

// Each calls do for 0 to n-1. Neighbours go to the same goroutine, at least `least` of them. It returns when all are done.
// do must only write what belongs to its number.
func Each(n, least int, do func(i int)) {
	workers := min(runtime.GOMAXPROCS(0), most, (n+least-1)/max(least, 1))
	if workers <= 1 {
		for i := range n {
			do(i)
		}
		return
	}
	part := (n + workers - 1) / workers
	var all sync.WaitGroup
	for w := 1; w < workers; w++ {
		all.Go(func() {
			for i := w * part; i < min((w+1)*part, n); i++ {
				do(i)
			}
		})
	}
	for i := range part {
		do(i)
	}
	all.Wait()
}

// Ahead calls make in a goroutine of its own and hands the results to take in their order, with up to `ahead` of them
// waiting. make returns false after the last one. Ahead ends when take fails or ctx does, and not before make has returned.
func Ahead[T any](ctx context.Context, ahead int, make_ func(context.Context) (T, bool), take func(T) error) error {
	ctx, stop := context.WithCancel(ctx)
	made := make(chan T, max(ahead-1, 0))
	var maker sync.WaitGroup
	defer maker.Wait()
	defer stop()
	maker.Go(func() {
		defer close(made)
		for {
			one, more := make_(ctx)
			select {
			case made <- one:
			case <-ctx.Done():
				return
			}
			if !more {
				return
			}
		}
	})
	for {
		select {
		case one, more := <-made:
			if !more {
				return ctx.Err()
			}
			if err := take(one); err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Portions cuts 0 to n-1 into neighbouring parts of at most `most` pieces, which end once they hold `bytes`.
func Portions(n, most, bytes int, size func(i int) int, do func(from, to int) error) error {
	for from := 0; from < n; {
		to, held := from, 0
		for to < n && to-from < most && held < bytes {
			held += size(to)
			to++
		}
		if err := do(from, to); err != nil {
			return err
		}
		from = to
	}
	return nil
}
