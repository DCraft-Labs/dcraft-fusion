package connect

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/redis/go-redis/v9"

	"dcraft/platform/internal/cp"
)

// Reader keeps every source running that the control plane hands out. Run one of them: two
// would read each source twice.
type Reader struct {
	CP    *cp.Client
	Redis *redis.Client
	Every time.Duration // how often to ask for sources
}

type reading struct {
	print [32]byte
	stop  context.CancelFunc
	done  chan struct{}
}

func (r *Reader) Run(ctx context.Context) {
	running := map[string]*reading{}
	for ctx.Err() == nil {
		var all []assignment
		if _, err := r.CP.Do(ctx, http.MethodGet, "/connect/sources?leaves_columns_out=true", nil, nil, &all); err != nil {
			slog.Error("could not ask for sources", "err", err) // those that run go on
		} else {
			r.match(ctx, running, all)
		}
		pause(ctx, r.Every)
	}
	for _, one := range running {
		one.stop()
		<-one.done
	}
}

// match starts, stops and restarts sources so that they fit the list.
func (r *Reader) match(ctx context.Context, running map[string]*reading, all []assignment) {
	listed := map[string]bool{}
	for _, a := range all {
		listed[a.SourceID] = true
		same := a
		same.State, same.Epoch = nil, 0 // these change while it runs
		print := sha256.Sum256(marshal(same))
		if one := running[a.SourceID]; one != nil {
			if one.print == print {
				continue
			}
			one.stop()
			<-one.done
			delete(running, a.SourceID)
			continue // the state in this answer may be older than what it just saved: ask again
		}
		if len(a.Tables) == 0 {
			continue
		}
		sctx, stop := context.WithCancel(ctx)
		one := &reading{print: print, stop: stop, done: make(chan struct{})}
		running[a.SourceID] = one
		go func() {
			defer close(one.done)
			r.keep(sctx, a)
		}()
	}
	for id, one := range running {
		if !listed[id] {
			one.stop()
			<-one.done
			delete(running, id)
		}
	}
}

// errAgain ends a Read that must begin again at once: a connection waited for a load to end.
var errAgain = errors.New("start again")

// keep reads one source until ctx ends, and starts it again after an error.
func (r *Reader) keep(ctx context.Context, a assignment) {
	log := slog.With("source", a.SourceID, "kind", a.Kind)
	wait, told := 5*time.Second, ""
	for first := true; ctx.Err() == nil; first = false {
		if !first {
			fresh, ok := r.state(ctx, a.SourceID)
			if !ok {
				pause(ctx, wait)
				continue
			}
			a.State, a.Epoch = fresh.State, fresh.Epoch
		}
		started := time.Now()
		healthy := told == "" && !first // the first time, close an alert that an earlier run left open
		err := r.once(ctx, a, func() {
			if !healthy {
				healthy, told = true, ""
				r.status(ctx, a.SourceID, "running", "")
			}
		})
		if ctx.Err() != nil {
			return
		}
		if err == errAgain {
			continue
		}
		if err == nil {
			err = errors.New("the connector stopped without a reason")
		}
		if time.Since(started) > 10*time.Minute {
			wait = 5 * time.Second
		}
		log.Error("source stopped", "err", err, "again_in", wait)
		if text := err.Error(); text != told && (isFatal(err) || wait >= 20*time.Second) {
			told = text
			r.status(ctx, a.SourceID, "stopped", text)
		}
		pause(ctx, wait)
		if wait = min(wait*2, 5*time.Minute); isFatal(err) {
			wait = 5 * time.Minute
		}
	}
}

func (r *Reader) once(ctx context.Context, a assignment, alive func()) (err error) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("connector failed", "kind", a.Kind, "panic", p, "stack", string(debug.Stack()))
			err = fmt.Errorf("the %s connector failed; its log has the details", a.Kind)
		}
	}()
	src, err := openSource(ctx, a.Kind, a.Settings)
	if err != nil {
		return err
	}
	defer src.Close()
	feed, err := newFeed(r.CP, r.Redis, a, alive)
	if err != nil {
		return err
	}
	rctx, stop := context.WithCancel(ctx)
	defer stop()
	feed.stop = stop
	err = src.Read(rctx, feed)
	switch {
	case ctx.Err() != nil:
		return err
	case feed.restart:
		return errAgain
	case isLost(err) && feed.saved.Kept:
		slog.Warn("the saved position is of no use for the reload", "source", a.SourceID, "err", err)
		if err := feed.startOver(ctx, err); err != nil {
			return err
		}
		return errAgain
	}
	return err
}

func (r *Reader) state(ctx context.Context, id string) (out struct {
	State json.RawMessage `json:"state"`
	Epoch uint64          `json:"epoch"`
}, ok bool) {
	_, err := r.CP.Do(ctx, http.MethodGet, "/connect/sources/"+id+"/state", nil, nil, &out)
	if err != nil {
		slog.Error("could not read the saved position", "source", id, "err", err)
	}
	return out, err == nil
}

func (r *Reader) status(ctx context.Context, id, status, reason string) {
	in := map[string]string{"status": status, "reason": cut(reason, 2000)}
	if _, err := r.CP.Do(ctx, http.MethodPost, "/sources/"+id+"/capture-status", nil, in, nil); err != nil {
		slog.Error("could not report the state of a source", "source", id, "err", err)
	}
}

func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func pause(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
