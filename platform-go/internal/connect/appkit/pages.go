package appkit

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

const aheadCap = 4 << 20 // a larger answer is only asked for when its turn comes, so that few are in memory

var (
	ErrCircle  = errors.New("the same next page was named twice")
	ErrEndless = errors.New("the list does not end")
)

// Page is one answer of a list.
type Page struct {
	Rows []map[string]any
	Next any // the place of the next page, nil after the last one
	Size int // of the answer, in bytes
}

// Pages reads a list page by page and asks for the next page while the rows of the last one are sent.
type Pages struct {
	// Fetch asks for one page. An answer over limit is ErrTooLarge; 0 is the usual limit.
	Fetch func(ctx context.Context, at any, limit int64) (Page, error)
	Take  func(rows []map[string]any, next any) error
	Most  int // pages of one list
	// AtOnce is how many requests may run at the same time. More than one needs Guess: the place of the
	// n-th page after p.Next, or nil when that cannot be told. Fetch is then called from several goroutines.
	AtOnce int
	Guess  func(p Page, n int) any
}

// asked is a request that was sent before its turn.
type asked struct {
	at   string
	stop context.CancelFunc
	got  chan struct{}
	page Page
	err  error
}

// Read gives the pages to Take in their order. Nothing is asked for ahead before Take was content with the
// first page, so that a look at a list costs one request.
func (p Pages) Read(ctx context.Context, at any) error {
	ctx, stop := context.WithCancel(ctx)
	var running sync.WaitGroup
	defer running.Wait()
	defer stop()
	var queue []*asked
	seen, window := map[string]bool{}, 1
	ask := func(now Page) {
		if now.Next == nil || now.Size > aheadCap {
			return
		}
		want := []any{now.Next}
		for n := 1; n < window && p.Guess != nil; n++ {
			next := p.Guess(now, n)
			if next == nil {
				break
			}
			want = append(want, next)
		}
		for i, at := range want {
			if i < len(queue) && queue[i].at == fmt.Sprint(at) {
				continue
			}
			for _, wrong := range queue[min(i, len(queue)):] { // a page had fewer rows than those before
				wrong.stop()
				<-wrong.got
			}
			queue = queue[:min(i, len(queue))]
			one := &asked{at: fmt.Sprint(at), got: make(chan struct{})}
			var own context.Context
			own, one.stop = context.WithCancel(ctx)
			queue = append(queue, one)
			running.Go(func() {
				defer close(one.got)
				defer one.stop()
				one.page, one.err = p.Fetch(own, at, aheadCap)
			})
		}
	}
	for n := 0; n < p.Most; n++ {
		var now Page
		err := ErrTooLarge
		if len(queue) > 0 && queue[0].at == fmt.Sprint(at) {
			<-queue[0].got
			now, err = queue[0].page, queue[0].err
			queue = queue[1:]
		}
		if errors.Is(err, ErrTooLarge) {
			now, err = p.Fetch(ctx, at, 0)
		}
		if err != nil {
			return err
		}
		if now.Next != nil {
			if key := fmt.Sprint(now.Next); seen[key] {
				return ErrCircle
			} else {
				seen[key] = true
			}
		}
		if n > 0 {
			ask(now)
		}
		if err := p.Take(now.Rows, now.Next); err != nil || now.Next == nil {
			return err
		}
		if n == 0 {
			ask(now)
		}
		window = min(window*2, max(p.AtOnce, 1)) // a short list costs few requests past its end
		at = now.Next
	}
	return ErrEndless
}
