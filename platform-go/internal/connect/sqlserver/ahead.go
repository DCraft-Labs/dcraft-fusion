package sqlserver

import (
	"context"
	"slices"
	"sync"

	"dcraft/platform/internal/connect"
)

// One query gives about as many rows a second as one processor of SQL Server can make. A window with
// many rows is therefore read in parts, on several connections. The parts are sent in the order of the log.
const (
	spreadFrom = 20_000   // rows of a window after which its rest is read in parts
	mostParts  = 32       // of one window
	readers    = 4        // connections that read parts
	aheadRows  = 150_000  // rows that may wait for the parts before them
	aheadBytes = 64 << 20 // and their size
)

type page struct {
	rows []connect.Change
	size int
}

type part struct {
	from, to lsn
	pages    []page
	done     bool
	err      error
}

// ahead holds the pages of the parts of one window until it is their turn.
type ahead struct {
	mu         sync.Mutex
	turn       *sync.Cond
	parts      []*part // the first one is there from the beginning, the others when the window is spread
	now        int     // the part that is being sent
	next       int     // the first part that no connection reads yet
	rows, size int     // what waits
}

func newAhead(from, to lsn) *ahead {
	a := &ahead{parts: []*part{{from: from, to: to}}, next: 1}
	a.turn = sync.NewCond(&a.mu)
	return a
}

// put waits while too much is waiting. The part that is being sent never waits for the others.
func (a *ahead) put(ctx context.Context, n int, p page) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	for ctx.Err() == nil && a.full(n) {
		a.turn.Wait()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	a.parts[n].pages = append(a.parts[n].pages, p)
	a.rows, a.size = a.rows+len(p.rows), a.size+p.size
	a.turn.Broadcast()
	return nil
}

func (a *ahead) full(n int) bool {
	if n == a.now {
		return len(a.parts[n].pages) >= aheadPages
	}
	return a.rows >= aheadRows || a.size >= aheadBytes
}

// take gives the next page in the order of the log. Without rows, everything was given.
func (a *ahead) take(ctx context.Context) (page, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for ctx.Err() == nil {
		p := a.parts[a.now]
		switch {
		case len(p.pages) > 0:
			out := p.pages[0]
			p.pages[0], p.pages = page{}, p.pages[1:]
			a.rows, a.size = a.rows-len(out.rows), a.size-out.size
			a.turn.Broadcast()
			return out, nil
		case p.err != nil:
			return page{}, p.err
		case p.done && a.now == len(a.parts)-1:
			return page{}, nil
		case p.done:
			a.now++
			a.turn.Broadcast()
		default:
			a.turn.Wait()
		}
	}
	return page{}, ctx.Err()
}

func (a *ahead) finish(n int, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.parts[n].done, a.parts[n].err = true, err
	a.turn.Broadcast()
}

// wake lets everybody who waits see that the context has ended.
func (a *ahead) wake() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.turn.Broadcast()
}

// spread gives the transactions after a position to other parts. It returns the position where the first part ends.
func (a *ahead) spread(at lsn, times map[lsn]int64) (lsn, bool) {
	var rest []lsn
	for l := range times {
		if l.compare(at) > 0 {
			rest = append(rest, l)
		}
	}
	if len(rest) == 0 {
		return lsn{}, false
	}
	slices.SortFunc(rest, lsn.compare)
	a.mu.Lock()
	defer a.mu.Unlock()
	first := a.parts[0]
	last, each := first.to, (len(rest)+mostParts-1)/mostParts
	for i := 0; i < len(rest); i += each {
		p := &part{from: rest[i], to: last}
		if i+each < len(rest) {
			p.to = rest[i+each].before()
		}
		a.parts = append(a.parts, p)
	}
	first.to = rest[0].before()
	return rest[0], true
}

// claim gives a connection the next part to read.
func (a *ahead) claim() (int, *part, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.next >= len(a.parts) {
		return 0, nil, false
	}
	a.next++
	return a.next - 1, a.parts[a.next-1], true
}

// changes sends the changes of one table from a range of positions, and returns how many there were.
// The next rows are read while the ones before are sent.
func (r *reader) changes(ctx context.Context, k string, in *instance, from, to lsn, times map[lsn]int64) (int, error) {
	t := r.known[k]
	ctx, stop := context.WithCancel(ctx)
	a := newAhead(from, to)
	defer context.AfterFunc(ctx, a.wake)()
	var busy sync.WaitGroup
	defer busy.Wait() // the connections to the database are free again when this returns
	defer stop()

	others := func() {
		for n, p, ok := a.claim(); ok && ctx.Err() == nil; n, p, ok = a.claim() {
			a.finish(n, r.fetch(ctx, t, in, p.from, p.to, times, func(b page, _ lsn) (lsn, error) {
				return lsn{}, a.put(ctx, n, b)
			}))
		}
	}
	busy.Go(func() {
		count, end := 0, lsn{}
		a.finish(0, r.fetch(ctx, t, in, from, to, times, func(b page, at lsn) (lsn, error) {
			if count += len(b.rows); count >= spreadFrom && end == (lsn{}) {
				if until, ok := a.spread(at, times); ok {
					end = until
					for range readers {
						busy.Go(others)
					}
				} else {
					count = -1 << 62 // one large transaction is left, nothing to share
				}
			}
			return end, a.put(ctx, 0, b)
		}))
	})
	sent := 0
	for {
		p, err := a.take(ctx)
		if err != nil || len(p.rows) == 0 {
			return sent, err
		}
		if err := r.f.Rows(ctx, t.schema, t.name, p.rows); err != nil {
			return sent, err
		}
		sent += len(p.rows)
	}
}
