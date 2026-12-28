package docstore

import (
	"context"
	"errors"
	"time"
)

// sweep compares everything in a drive with what was sent. It works in small steps between the
// polls, so that changes do not wait for it.
type sweep struct {
	page    string
	full    bool            // read the content again too
	quick   bool            // only look which files are gone
	before  map[string]bool // files that were known at the beginning and not seen yet
	folders map[string]bool
}

func (r *Reader) sweepFor(ctx context.Context, until time.Time) error {
	for _, id := range r.ids() {
		ds := r.st.Drives[id]
		for time.Now().Before(until) {
			s := r.sweeps[id]
			if s == nil {
				if !ds.New && !r.quick[id] && time.Now().Before(r.due[id]) {
					break
				}
				s = &sweep{full: ds.New, quick: r.quick[id] && !ds.New, before: map[string]bool{}, folders: map[string]bool{}}
				for _, k := range ds.Known.All() {
					s.before[k] = true
				}
				for _, k := range ds.Folders.All() {
					s.folders[k] = true
				}
				if !s.quick {
					if err := r.top(ctx, id); err != nil {
						return err
					}
				}
				r.sweeps[id] = s
				delete(r.quick, id)
			}
			if err := r.step(ctx, r.drives[id], ds, s); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Reader) step(ctx context.Context, d Drive, ds *driveState, s *sweep) error {
	r.out.Now()
	items, next, err := r.Store.List(ctx, d, s.page)
	if errors.Is(err, ErrPage) && s.page != "" {
		delete(r.sweeps, d.ID) // from the beginning
		return nil
	}
	if err != nil {
		return err
	}
	for _, it := range items {
		delete(s.before, it.Key)
		delete(s.folders, it.Key)
	}
	if !s.quick {
		if err := r.items(ctx, d, items, rights); err != nil {
			return err
		}
		if s.full {
			if err := r.later(ds, items); err != nil {
				return err
			}
		}
	}
	if s.page = next; next != "" {
		return nil
	}
	for key := range s.before { // not listed: ask for each before it is removed
		if ds.Known.Has(key) {
			if err := r.check(ctx, d, key); err != nil {
				return err
			}
		}
	}
	delete(s.folders, r.tops[d.ID].Key) // no listing names it
	for key := range s.folders {
		ds.Folders.Remove(key)
	}
	delete(r.sweeps, d.ID)
	if !s.quick {
		ds.New, r.due[d.ID] = false, time.Now().Add(r.Sweep)
	}
	return r.save(ctx, true)
}
