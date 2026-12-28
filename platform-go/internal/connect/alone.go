package connect

import (
	"context"
	"errors"
	"slices"
	"sync"
)

// turns lets one at a time change the tables of a connection: its writer, or an erasure.
type turns struct {
	free chan struct{} // holds one token
	mu   sync.Mutex
	turn int // goes up when somebody else than the writer changed the tables
}

var lanes = struct {
	sync.Mutex
	of map[string]*turns
}{of: map[string]*turns{}}

var errChanged = errors.New("the tables or the settings were changed by somebody else; the destination is opened again")

func laneOf(conn string) *turns {
	lanes.Lock()
	defer lanes.Unlock()
	l := lanes.of[conn]
	if l == nil {
		l = &turns{free: make(chan struct{}, 1)}
		l.free <- struct{}{}
		lanes.of[conn] = l
	}
	return l
}

func (l *turns) now() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.turn
}

func (l *turns) enter(ctx context.Context) error {
	select {
	case <-l.free:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *turns) leave() { l.free <- struct{}{} }

// Alone runs do while nothing is written for these connections. The batches under way end first,
// the next ones wait. Afterwards the connections open their destination again, because do changed
// the tables behind their back.
func Alone(ctx context.Context, conns []string, do func(ctx context.Context) error) error {
	conns = slices.Compact(slices.Sorted(slices.Values(conns))) // always in the same order, so that two never wait for each other
	for _, c := range conns {
		l := laneOf(c)
		if err := l.enter(ctx); err != nil {
			return err
		}
		defer func() {
			l.mu.Lock()
			l.turn++
			l.mu.Unlock()
			l.leave()
		}()
	}
	return do(ctx)
}

// OpenAs opens a destination that is registered here under this kind.
func OpenAs(ctx context.Context, kind string, s Settings) (Destination, error) {
	return openDestination(ctx, kind, s)
}

// IsFatal tells whether a person has to act before trying again helps.
func IsFatal(err error) bool { return isFatal(err) }
