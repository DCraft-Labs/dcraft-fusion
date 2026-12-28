package oracle

import (
	"context"
	"log/slog"
	"sync"
)

const (
	miners     = 3   // LogMiner sessions that read at the same time while there is much to read
	pieceAhead = 64  // batches of a piece that wait for the pieces before it
	wideStep   = 600 // SCNs. A quiet database makes fewer between two steps
)

// Tests change these.
var (
	pieceBytes uint64 = 16 << 20 // log for one of them at a time
	manyLines         = 50_000   // are worth several sessions
)

// piece is a stretch of the log. If it can, it begins and ends where log files do, so that no file is read twice.
type piece struct {
	files    []file
	from, to uint64
}

// cut divides the log between two SCNs, both included, that the files hold without a hole.
func cut(files []file, from, to uint64) (out []piece) {
	var size uint64
	for i, f := range files {
		if size == 0 {
			out = append(out, piece{from: max(from, f.first)})
		}
		last := &out[len(out)-1]
		last.files, last.to, size = append(last.files, f), min(to, f.next-1), size+max(f.bytes, 1)
		if size >= pieceBytes && i < len(files)-1 {
			size = 0
		}
	}
	return out
}

// slice divides the log at SCNs in between, for few large files. A session passes over what is before its part quickly.
func slice(files []file, from, to uint64) (out []piece) {
	for wide := (to-from)/(2*miners) + 1; from <= to; from += wide {
		out = append(out, within(files, from, min(to, from+wide-1)))
	}
	return out
}

func within(files []file, from, to uint64) piece {
	p := piece{from: from, to: to}
	for _, f := range files {
		if f.first <= to && f.next > from {
			p.files = append(p.files, f)
		}
	}
	return p
}

// read gives every line of the log between two SCNs to do, some at a time and in their order.
func (r *reader) read(ctx context.Context, files []file, from, to uint64, where string, do func([]line) error) error {
	busy := r.lines >= manyLines // in the last step
	r.lines = 0
	count := func(some []line) error { r.lines += len(some); return do(some) }
	pieces := cut(files, from, to)
	if len(pieces) < miners && (busy || to-from >= wideStep) {
		pieces = slice(files, from, to)
		if !busy { // the first part tells how much there is
			first := pieces[0]
			if err := r.m.read(ctx, first.files, first.from, first.to, where, count); err != nil {
				return err
			}
			if pieces = pieces[1:]; r.lines*(2*miners) < manyLines {
				pieces = []piece{within(files, first.to+1, to)}
			}
		}
	}
	return r.together(ctx, pieces, where, count)
}

// together reads pieces in several sessions. What one of them has read waits until all before it is done.
func (r *reader) together(ctx context.Context, pieces []piece, where string, do func([]line) error) error {
	free := make(chan *miner, miners)
	free <- r.m
	if len(pieces) > 1 {
		var more []*miner
		defer func() {
			for _, m := range more {
				m.close()
			}
		}()
		for range min(miners, len(pieces)) - 1 {
			m := &miner{source: r.source}
			if err := m.open(ctx); err != nil { // such as a limit on the sessions of this login
				slog.Info("the log is read with fewer sessions", "sessions", len(free), "why", err.Error())
				break
			}
			more = append(more, m)
			free <- m
		}
	}
	if len(free) == 1 {
		for _, p := range pieces {
			if err := r.m.read(ctx, p.files, p.from, p.to, where, do); err != nil {
				return err
			}
		}
		return nil
	}
	ctx, stop := context.WithCancel(ctx)
	var all sync.WaitGroup
	defer all.Wait()
	defer stop()
	type result struct {
		lines chan []line
		err   error // to be read when lines is closed
		by    *miner
	}
	results := make([]*result, len(pieces))
	for i := range results {
		results[i] = &result{lines: make(chan []line, pieceAhead)}
	}
	all.Go(func() {
		for i, p := range pieces {
			one := results[i]
			select {
			case one.by = <-free:
			case <-ctx.Done():
				one.err = ctx.Err()
				close(one.lines)
				continue
			}
			all.Go(func() {
				defer close(one.lines)
				one.err = one.by.read(ctx, p.files, p.from, p.to, where, func(some []line) error {
					select {
					case one.lines <- some:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				})
			})
		}
	})
	for _, one := range results {
		for some := range one.lines {
			if err := do(some); err != nil {
				return err
			}
		}
		if one.err != nil {
			return one.err
		}
		free <- one.by // only now, so that no more than these pieces wait in memory
	}
	return nil
}
