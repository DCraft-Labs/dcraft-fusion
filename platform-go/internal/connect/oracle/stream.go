package oracle

import (
	"context"
)

// stream reads the log from r.next to an SCN and sends what was committed while it reads on. What is not sent yet
// waits in memory or on the disk, so that LogMiner's session is not kept busy by a slow destination.
func (r *reader) stream(ctx context.Context, files []file, to uint64) (w *window, sent bool, err error) {
	w = &window{r: r, more: make(chan struct{}, 1)}
	ctx, stop := context.WithCancel(ctx)
	ended, running := make(chan error, 1), true
	defer func() {
		stop()
		if running {
			<-ended
		}
		w.done.close()
	}()
	tables := make([]*table, len(r.order))
	for i, k := range r.order {
		tables[i] = r.known[k]
		w.asks(k)
	}
	where, from := r.wherever(tables), r.next
	go func() { ended <- r.read(ctx, files, from, to, where, w.lines) }()
	for running {
		select {
		case <-w.more:
		case err := <-ended:
			if running = false; err != nil {
				return w, sent, err
			}
		}
		ready := w.take()
		if !running || ready.len() > 0 {
			err = r.kept(ctx, files) // else what was read may have come from a file that Oracle was writing anew
		}
		if err == nil && ready.len() > 0 {
			sent = true
			err = r.emit(ctx, ready)
		}
		ready.close()
		if err != nil {
			return w, sent, err
		}
	}
	return w, sent, nil
}

// take gives away the keys of the transactions that have ended.
func (w *window) take() *pile {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.done
	w.done = pile{}
	return &out
}

// ripe says that a whole batch can be sent.
func (w *window) ripe() {
	if w.more != nil && w.done.len() >= batchKeys {
		select {
		case w.more <- struct{}{}:
		default:
		}
	}
}
