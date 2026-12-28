package confluence

import (
	"context"
	"encoding/json"
	"time"

	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/contract"
)

// saved is what this source keeps beside the state of docstore. It is stored together with it, so
// the two always belong to the same moment.
type saved struct {
	// Read holds content that was sent, with its mark. After a restart it shows what is different.
	Read appkit.KeySet `json:"read"`
	// Limits holds the restrictions of each page itself. After a restart one search for many pages
	// shows which are different, instead of one question for each page.
	Limits appkit.KeySet `json:"limits"`
	// Sets are combinations that rows refer to, so that nobody loses them during a restart.
	Sets map[string][][]string `json:"sets,omitempty"`

	full error // there is no room for more
}

// feed adds that to every save, and puts in the delay that was really measured: docstore only
// knows how long it takes to ask this package, not how old the answer is.
type feed struct {
	appkit.Feed
	s     *store
	delay *appkit.Pulse
}

const extra = "confluence" // the name inside docstore's state

func (f *feed) begin() error {
	f.s.rights = false
	for _, t := range f.Tables() {
		f.s.loading = f.s.loading || !t.Loaded
		f.s.rights = f.s.rights || t.Name == appkit.AccessTable
	}
	var all struct {
		Mine   saved         `json:"confluence"`
		Rights appkit.Pulses `json:"rights"`
	}
	if _, err := f.Feed.State(&all); err != nil {
		return err
	}
	f.s.saved, f.delay = all.Mine, all.Rights.Items
	if f.s.saved.Sets != nil {
		f.s.sets = f.s.saved.Sets
	}
	return nil
}

func (f *feed) Save(ctx context.Context, state any, safe contract.Pos) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	all := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &all); err != nil {
		return err
	}
	var rights appkit.Pulses
	if len(all["rights"]) > 0 {
		if err := json.Unmarshal(all["rights"], &rights); err != nil {
			return err
		}
	}
	// While folders wait, "walks" lists them: what is below them still has the old rights.
	mine, from, err := f.s.keep(len(all["walks"]) == 0)
	if err != nil {
		return err
	}
	if !from.IsZero() && (f.delay == nil || from.After(f.delay.From)) {
		if f.delay == nil {
			f.delay = &appkit.Pulse{}
		}
		f.delay.Done(from)
	}
	rights.Items = f.delay
	if all["rights"], err = json.Marshal(rights); err != nil {
		return err
	}
	all[extra] = mine
	return f.Feed.Save(ctx, all, safe)
}

// keep returns what to store. docstore saves only after it has sent what it read, so everything
// that was read until now counts as sent. from is the moment before which every change of rights
// was delivered, or zero while something still waits.
func (s *store) keep(quiet bool) (mine json.RawMessage, from time.Time, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, note := range s.staged {
		if err := s.saved.Read.Set(id, note); err != nil {
			return nil, from, err
		}
	}
	s.staged = map[string]string{}
	if s.saved.full != nil {
		return nil, from, s.saved.full
	}
	if quiet = quiet && len(s.out) == 0; quiet && !s.watched.IsZero() && !s.guarded.IsZero() {
		if from = s.watched; s.guarded.Before(from) {
			from = s.guarded
		}
	}
	s.saved.Sets = s.sets
	mine, err = json.Marshal(s.saved)
	return mine, from, err
}

// TableLoaded ends the first load. What changed while it ran is offered now.
func (f *feed) TableLoaded(ctx context.Context, schema, name string, rows int64) error {
	if err := f.Feed.TableLoaded(ctx, schema, name, rows); err != nil {
		return err
	}
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	f.s.loading = false
	for _, n := range f.s.nodes {
		f.s.offer(n)
	}
	return nil
}
