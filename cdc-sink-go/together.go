package main

import (
	"fmt"
	"log"
	"time"
)

// Normally each table shows its rows as soon as its own commit is done, so for a moment one table can have the rows of a
// source transaction that another does not have yet. With "one step" on (Settings.OneStep) the sink writes only up to a
// point where the source was between two transactions, and makes all tables visible with one commit (onestep.go).
//
// The source tells such points: safe_pos says that every change up to it was sent, and it always lies between two
// transactions (only a truncate message names a point inside one). together keeps the changes behind the newest such point
// back until the next one. Their messages stay unacknowledged, and so does every message after the first of them: after a
// restart the stream then starts again before the oldest change that is not in the lake.
//
// Rows of a first load or a reload are not kept back. Until a load has finished, its tables do not agree with each other
// anyway.
type together struct {
	alerts  *alerts
	waiting []*Batch
	since   time.Time // when the oldest of them arrived
	safe    Mark      // newest point between two transactions
	floor   Mark      // the lake was here before a restart: showing less would take it back
	most    int       // bytes of messages that may wait
	again   bool      // the stream delivers what waited once more, and what was read with it
}

const (
	longestWait = 5 * time.Minute
	defaultHeld = 256 // MB
)

func newTogether(g *guards, a *alerts) *together {
	return &together{alerts: a, floor: g.cut, most: envInt("SINK_ONE_STEP_MB", defaultHeld) << 20}
}

// next takes the batches that were read and returns those to write now, in stream order. Batch.More tells that a batch
// belongs to the same step as the one after it. loading: a load is running.
func (t *together) next(read []*Batch, on, loading bool) (out []*Batch) {
	if t.again {
		t.again = false
		if on {
			return nil
		}
	}
	if !on && len(t.waiting) == 0 {
		return read
	}
	if len(t.waiting) == 0 {
		t.since = time.Now()
	}
	for _, b := range read {
		loading = loading || b.Snapshot || b.SnapshotBegin || b.SnapshotComplete || b.replay != nil
		if b.cut.Compare(t.safe) > 0 {
			t.safe = b.cut
		}
	}
	t.waiting = append(t.waiting, read...)
	if len(t.waiting) == 0 {
		return nil
	}
	if !on || loading {
		return t.all()
	}
	if held := t.bytes(); held > t.most || time.Since(t.since) > longestWait {
		rows := 0
		for _, b := range t.waiting {
			rows += b.Events
		}
		why := fmt.Sprintf("they need more than the %d MB that may wait (SINK_ONE_STEP_MB)", t.most>>20)
		if held <= t.most {
			why = fmt.Sprintf("the source did not say within %d minutes that they are complete", int(longestWait.Minutes()))
		}
		t.alerts.raise("sink_one_step", "warning", "Changes became visible in several steps",
			fmt.Sprintf("%d changes were written before their transactions were complete, because %s. Nothing is lost. For a while, tables could show a transaction only in part.", rows, why), 1)
		return t.all()
	}
	if t.safe.Compare(t.floor) < 0 {
		return nil
	}
	return t.split()
}

func (t *together) bytes() (n int) {
	for _, b := range t.waiting {
		for _, tb := range b.Tables {
			for _, raw := range tb.Raws {
				n += len(raw)
			}
		}
	}
	return n
}

// all gives everything out, each batch as a step of its own.
func (t *together) all() []*Batch {
	out := t.waiting
	t.waiting = nil
	return out
}

// split gives out one step with every change up to the safe point.
func (t *together) split() (out []*Batch) {
	var later []*Batch
	blocked := false // an earlier message still has changes that wait
	for _, b := range t.waiting {
		now, rest := b.splitAt(t.safe, &blocked)
		if now != nil {
			now.More = true
			out = append(out, now)
		}
		if rest != nil {
			later = append(later, rest)
		}
	}
	t.waiting = later
	if len(out) == 0 {
		return nil
	}
	t.since, t.floor = time.Now(), t.safe
	last := out[len(out)-1]
	last.More = false
	last.Cut = t.safe
	return out
}

// splitAt divides a batch into the changes up to a point and those after it. Either may be nil. Messages are acknowledged
// with the first part as long as none before them has to wait.
func (b *Batch) splitAt(at Mark, blocked *bool) (now, rest *Batch) {
	waits := map[string]bool{}
	early, late := map[string]*TableBatch{}, map[string]*TableBatch{}
	for name, tb := range b.Tables {
		if tb.Truncate && tb.TruncatedAt.Compare(at) > 0 {
			late[name] = tb // its rows come after the truncate
			for _, id := range tb.Entries {
				waits[id] = true
			}
			continue
		}
		n := 0
		for i := range tb.Events {
			if tb.Events[i].mark().Compare(at) <= 0 {
				n++
			}
		}
		if n == len(tb.Events) {
			early[name] = tb
			continue
		}
		for i := range tb.Events {
			if tb.Events[i].mark().Compare(at) > 0 {
				waits[tb.Entries[tb.Events[i].Task]] = true
			}
		}
		if n == 0 && !tb.Truncate {
			late[name] = tb
			continue
		}
		early[name], late[name] = tb.splitAt(at, n)
	}
	now, rest = &Batch{Tables: early, Safe: at}, &Batch{Tables: late, cut: b.cut}
	where := map[string]*Batch{}
	for _, id := range b.IDs {
		*blocked = *blocked || waits[id] || b.truncates[id].Compare(at) > 0
		part := now
		if *blocked {
			part = rest
		}
		part.IDs = append(part.IDs, id)
		where[id] = part
	}
	for _, d := range b.aside {
		where[d.entry].aside = append(where[d.entry].aside, d)
	}
	rest.truncates = b.truncates
	for _, part := range []*Batch{now, rest} {
		for _, tb := range part.Tables {
			part.Events += len(tb.Events)
			part.Safe.TS = max(part.Safe.TS, tb.LastTS)
		}
	}
	if len(now.Tables) == 0 && len(now.IDs) == 0 {
		now = nil
	}
	if len(rest.Tables) == 0 && len(rest.IDs) == 0 {
		rest = nil
	}
	return now, rest
}

// splitAt divides the rows of a table; n of them are not after the point. Both parts use the same messages.
func (tb *TableBatch) splitAt(at Mark, n int) (early, late *TableBatch) {
	e, l := *tb, *tb
	e.Events, l.Events = make([]Event, 0, n), make([]Event, 0, len(tb.Events)-n)
	e.LastTS, l.LastTS = 0, 0
	l.Truncate, l.TruncatedAt = false, Mark{}
	for _, ev := range tb.Events {
		if ev.mark().Compare(at) <= 0 {
			e.Events, e.LastTS = append(e.Events, ev), max(e.LastTS, ev.TS)
		} else {
			l.Events, l.LastTS = append(l.Events, ev), max(l.LastTS, ev.TS)
		}
	}
	return &e, &l
}

// drop forgets what waits: the stream is about to deliver it again.
func (t *together) drop() {
	if len(t.waiting) > 0 {
		log.Printf("reading %d batches again that waited for the end of a transaction", len(t.waiting))
	}
	t.waiting, t.safe, t.again = nil, Mark{}, true
}
