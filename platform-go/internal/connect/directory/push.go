package directory

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/cp"
)

// assignment is a directory that access rules use, as the control plane hands it out.
type assignment struct {
	SourceID string           `json:"source_id"`
	Kind     string           `json:"connector_type"`
	Settings connect.Settings `json:"settings"`
}

// member is a person as the control plane keeps it.
type member struct {
	ID     string   `json:"id"`
	Email  string   `json:"email"`
	Groups []string `json:"groups"`
}

const perCall = 500

// Run keeps the control plane informed about every directory that access rules use, until ctx
// ends. It needs no connection to a destination.
func Run(ctx context.Context, c *cp.Client) {
	type running struct {
		print [32]byte
		stop  context.CancelFunc
		done  chan struct{}
	}
	on := map[string]*running{}
	end := func(id string) { on[id].stop(); <-on[id].done; delete(on, id) }
	look := appkit.Calm(func() error { // a panic here must not end the service, which reads the sources too
		var all []assignment
		if _, err := c.Do(ctx, http.MethodGet, "/directories", nil, nil, &all); err != nil {
			return fmt.Errorf("could not ask for directories: %w", err)
		}
		listed := map[string]bool{}
		for _, a := range all {
			listed[a.SourceID] = true
			raw, _ := json.Marshal(a)
			print := sha256.Sum256(raw)
			if one := on[a.SourceID]; one != nil {
				if one.print == print {
					continue
				}
				end(a.SourceID)
			}
			dctx, stop := context.WithCancel(ctx)
			one := &running{print: print, stop: stop, done: make(chan struct{})}
			on[a.SourceID] = one
			go func() { defer close(one.done); keep(dctx, c, a) }()
		}
		for id := range on {
			if !listed[id] {
				end(id)
			}
		}
		return nil
	})
	for ctx.Err() == nil {
		if err := look(); err != nil && ctx.Err() == nil {
			slog.Error("directories were not looked at. Those that run go on", "err", err)
		}
		_ = appkit.Sleep(ctx, 10*time.Second)
	}
	for id := range on {
		end(id)
	}
}

// errTaken means that another connect service reads the same directory.
var errTaken = errors.New("another connect service reads this directory")

// lease is the right of one run to read a directory and write what it found. The control plane
// checks it with every write, because two at once would undo each other's work.
type lease struct {
	c       *cp.Client
	id, run string
}

func (l lease) post(ctx context.Context, what string, in map[string]any) error {
	in["run"] = l.run
	code, err := l.c.Do(ctx, http.MethodPost, "/directories/"+l.id+"/"+what, nil, in, nil)
	if code == http.StatusConflict {
		return errTaken
	}
	return err
}

func (l lease) hold(ctx context.Context) error { return l.post(ctx, "hold", map[string]any{}) }

// guarded does work for as long as the lease is held, and renews it meanwhile. After a silence of
// a minute the control plane gives it to somebody else.
func (l lease) guarded(ctx context.Context, work func(context.Context) error) error {
	if err := l.hold(ctx); err != nil {
		return err
	}
	wctx, stop := context.WithCancelCause(ctx)
	over := make(chan struct{})
	go func() {
		defer close(over)
		for appkit.Sleep(wctx, signs) == nil {
			if err := l.hold(wctx); errors.Is(err, errTaken) {
				stop(errTaken)
			}
		}
	}()
	err := appkit.Calm(func() error { return work(wctx) })()
	if errors.Is(context.Cause(wctx), errTaken) {
		err = errTaken
	}
	stop(nil)
	<-over
	return err
}

// signs is how often a run says that it is alive, pause how long it waits for another one.
var signs, pause = 15 * time.Second, 10 * time.Second

// keep reads one directory until ctx ends, and starts it again after an error.
func keep(ctx context.Context, c *cp.Client, a assignment) {
	l := lease{c, a.SourceID, rand.Text()}
	defer func() { // the next one need not wait. ctx has ended already
		late, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		_ = l.post(late, "release", map[string]any{})
	}()
	for wait := 5 * time.Second; ctx.Err() == nil; {
		started := time.Now()
		err := l.guarded(ctx, func(ctx context.Context) error { return follow(ctx, l, a) })
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errTaken) {
			slog.Info("another connect service reads this directory", "source", a.SourceID)
			_ = appkit.Sleep(ctx, pause)
			continue
		}
		if time.Since(started) > 10*time.Minute {
			wait = 5 * time.Second
		}
		slog.Error("a directory cannot be read", "source", a.SourceID, "kind", a.Kind, "err", err, "again_in", wait)
		if bad := l.post(ctx, "failed", map[string]any{"reason": err.Error()}); bad != nil {
			slog.Error("the failure of a directory was not reported", "source", a.SourceID, "err", bad)
		}
		_ = appkit.Sleep(ctx, wait)
		wait = min(2*wait, 5*time.Minute)
	}
}

func follow(ctx context.Context, l lease, a assignment) error {
	kind, ok := kinds[a.Kind]
	if !ok {
		return errUnknown
	}
	sys, err := kind.Open(a.Settings)
	if err != nil {
		return err
	}
	defer sys.Close()
	every, sums, pulse := Every(a.Settings), map[string]uint64(nil), appkit.Pulse{}
	for {
		from := time.Now()
		all, err := sys.Roster(ctx)
		if err != nil {
			return err
		}
		if sums, err = push(ctx, l, kind, all, sums, from, &pulse); err != nil {
			return err
		}
		if err := appkit.Sleep(ctx, every-time.Since(from)); err != nil {
			return err
		}
	}
}

// push sends what changed since the last time; the first time everything, and the control plane
// then forgets who was not named. The last call says from when the reading is.
func push(ctx context.Context, l lease, k Kind, r *Roster, before map[string]uint64, from time.Time, pulse *appkit.Pulse) (map[string]uint64, error) {
	first, sums := before == nil, map[string]uint64{}
	var changed []member
	for _, m := range r.members(k) {
		raw, err := json.Marshal(m)
		if err != nil {
			return before, err
		}
		h := fnv.New64a()
		_, _ = h.Write(raw)
		sums[m.ID] = h.Sum64()
		if old, ok := before[m.ID]; !ok || old != sums[m.ID] {
			changed = append(changed, m)
		}
	}
	var gone []string
	for id := range before {
		if _, still := sums[id]; !still {
			gone = append(gone, id)
		}
	}
	// Those who left come first: a right that ends must not wait for the others.
	for part := range slices.Chunk(gone, perCall) {
		if err := l.post(ctx, "people", map[string]any{"gone": part, "people": []member{}}); err != nil {
			return before, err
		}
	}
	mark := from.UTC().Format(time.RFC3339Nano)
	for part := range slices.Chunk(changed, perCall) {
		if err := l.post(ctx, "people", map[string]any{"gone": []string{}, "people": part, "mark": mark}); err != nil {
			return before, err
		}
	}
	pulse.Done(from)
	err := l.post(ctx, "done", map[string]any{"mark": mark, "whole": first, "people": len(sums),
		"groups": len(r.Groups), "groups_hidden": r.hidden(), "worst_seconds": pulse.Worst})
	if err != nil {
		return before, err
	}
	return sums, nil
}

func (r *Roster) hidden() (n int) {
	for _, g := range r.Groups {
		if g.Hidden != "" {
			n++
		}
	}
	return n
}

// members lists who may sign in, with the names of their groups as rules write them.
func (r *Roster) members(k Kind) []member {
	named := map[string][]string{}
	for _, g := range r.Groups {
		named[g.ID] = []string{strings.ToLower(g.ID)}
		if name := strings.ToLower(strings.TrimSpace(g.Name)); k.NamesAreSafe && name != "" {
			named[g.ID] = append(named[g.ID], name)
		}
	}
	all, _ := r.belongs()
	var out []member
	for _, p := range r.People {
		if !p.Active || p.Email == "" {
			continue
		}
		m := member{ID: p.ID, Email: strings.ToLower(strings.TrimSpace(p.Email)), Groups: []string{}}
		for _, g := range all[p.ID] {
			m.Groups = append(m.Groups, named[g]...)
		}
		slices.Sort(m.Groups)
		m.Groups = slices.Compact(m.Groups)
		out = append(out, m)
	}
	return out
}
