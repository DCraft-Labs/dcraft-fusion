package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// anyTask: the error is not tied to one message of the batch.
const anyTask = -1

// badMessage is an error that trying again cannot fix, because the message itself cannot be used.
type badMessage struct {
	task int32 // index into TableBatch.Raws, or anyTask
	err  error
}

func (b *badMessage) Error() string { return b.err.Error() }
func (b *badMessage) Unwrap() error { return b.err }

// Rejected is a message that cannot be used, or some rows of it.
type Rejected struct {
	Task   int32
	Rows   []Event // empty: the whole message
	Reason string
}

// deadLetter is what is kept of a message the sink could not use: the message itself, so nothing is lost.
type deadLetter struct {
	entry, table, reason, message string
	mark                          Mark // its newest change
	ordered                       bool // laterChanges tracks what follows it
	unchecked                     bool // it could not be searched for erased people
}

// deadLetters collects what a finished batch has to set aside.
func (b *Batch) deadLetters() (out []deadLetter) {
	out = append(out, b.aside...)
	for name, tb := range b.Tables {
		for _, r := range tb.Rejected {
			msg, at := tb.Raws[r.Task], Mark{}
			if len(r.Rows) > 0 {
				msg = excerpt(msg, r.Rows)
			}
			for i := range tb.Events {
				if e := &tb.Events[i]; e.Task == r.Task && e.mark().Compare(at) > 0 {
					at = e.mark()
				}
			}
			out = append(out, deadLetter{entry: tb.Entries[r.Task], table: name, reason: r.Reason, message: msg, mark: at})
		}
	}
	for i := range out {
		d := &out[i]
		if b.Safe.Compare(d.mark) > 0 {
			d.mark = b.Safe
		}
		d.ordered = d.table != "" && (b.replay == nil || b.replay.ordered)
	}
	return out
}

// excerpt returns the message with only the given events.
func excerpt(raw string, rows []Event) string {
	h, err := parseHeader(raw)
	if err != nil || h.evStart < 0 {
		return raw
	}
	var keep []string
	c := &scanner{s: raw[:h.evEnd], i: h.evStart + 1}
	for c.err == nil && c.peek() == '{' {
		start := c.i
		c.skip()
		if slices.ContainsFunc(rows, func(e Event) bool { return e.within(start, c.i) }) {
			keep = append(keep, raw[start:c.i])
		}
		if c.peek() == ',' {
			c.i++
		}
	}
	if len(keep) != len(rows) {
		return raw // better too much than too little
	}
	return raw[:h.evStart] + "[" + strings.Join(keep, ",") + "]" + raw[h.evEnd:]
}

// finish acknowledges a batch, and stores its dead letters and what it changed in the guards, in one step. So an entry
// never disappears without them. It does not give up: an entry left unacknowledged would come back later and overwrite
// newer rows. letters is asked again for every attempt, because someone may be erased while Redis is away.
func (s *stream) finish(ctx context.Context, b *Batch, later *laterChange, rel *reloads, letters func() []deadLetter) {
	var kept []deadLetter
	for wait := 200 * time.Millisecond; ; wait = min(2*wait, 5*time.Second) {
		kept = letters()
		_, err := s.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
			for _, l := range kept {
				// No length limit: a letter stays until it is sent again (replay.go) or discarded.
				values := []any{"entry", l.entry, "table", l.table, "reason", l.reason,
					"at", time.Now().UTC().Format(time.RFC3339), "ordered", l.ordered, "task", l.message}
				if l.unchecked {
					values = append(values, "unchecked", true)
				}
				p.XAdd(ctx, &redis.XAddArgs{Stream: s.deadKey, Values: values})
			}
			if b.replay != nil && b.replay.refused == "" {
				p.XDel(ctx, s.deadKey, b.replay.letter) // what still fails was added as a new letter above
			}
			b.guard.store(ctx, p, s.conn)
			later.store(ctx, p, s.conn)
			rel.store(ctx, p, s.conn, b)
			if len(b.IDs) > 0 {
				p.XAck(ctx, s.key, s.group, b.IDs...)
				p.XDel(ctx, s.key, b.IDs...) // committed: free the memory
			}
			return nil
		})
		if err == nil {
			break
		}
		log.Printf("conn %s: acknowledge %d entries: %v -- retrying", s.conn, len(b.IDs), err)
		time.Sleep(wait)
	}
	rel.acknowledged(b)
	s.stats.deadLetters.Add(int64(len(kept)))
	for _, l := range kept {
		s.alerts.raise("sink_dead_letter", "critical", strings.TrimSpace("Changes set aside "+l.table),
			fmt.Sprintf("The lake writer could not use a message (%s) and kept it in the Redis stream %s. Its changes are not in the lake until it is sent again.", l.reason, s.deadKey), 1)
	}
	if b.replay != nil && b.replay.refused != "" {
		s.alerts.raise("sink_replay", "warning", "Changes set aside were not sent again",
			fmt.Sprintf("Message %s stays in the Redis stream %s: %s.", b.replay.letter, s.deadKey, b.replay.refused), 1)
	}
}

// reasonOf is the text kept with a dead letter and shown to people. Transform errors can quote values, so only the
// kind of error is told.
func reasonOf(err error) string {
	var te *transformError
	if errors.As(err, &te) {
		return te.told
	}
	return err.Error()
}

type transformError struct {
	err  error // can quote values: neither for people nor for the log
	told string
}

func (t *transformError) Error() string { return "transform: " + t.err.Error() }
func (t *transformError) Unwrap() error { return t.err }
