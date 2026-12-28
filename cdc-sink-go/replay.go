package main

import (
	"context"
	"log"
	"time"

	"github.com/redis/go-redis/v9"
)

// typeReplay asks the sink to try a dead letter again: {"type":"replay","letter":"<ID in the dead stream>","force":false}.
// The control plane sends it through the connection's stream, so it has a place in the order of the changes. The
// letter stays where it is until its rows are in the lake.
const typeReplay = "replay"

// replay marks a batch that holds one dead letter and nothing else.
type replay struct {
	letter  string // its ID in the dead stream
	order   uint64 // where its message stood in the connection's stream
	ordered bool   // changes since then were tracked
	force   bool   // send it even if they were not
	refused string // why it stays where it is
}

func (r *replay) refuse(b *Batch, why string) {
	r.refused, b.Tables, b.Events, b.aside = why, map[string]*TableBatch{}, 0, nil
}

// replayBatch reads the letter a replay message names. It waits for Redis: the message must not be lost.
func (s *stream) replayBatch(ctx context.Context, id, raw string) *Batch {
	b := newBatch()
	h, err := parseHeader(raw)
	r := &replay{letter: h.letter, force: h.force}
	b.replay = r
	defer func() { b.IDs = []string{id} }()
	if err != nil || h.letter == "" {
		r.refuse(b, "the request names no message")
		return b
	}
	var found []redis.XMessage
	for wait := 200 * time.Millisecond; ; wait = min(2*wait, 5*time.Second) {
		if found, err = s.rdb.XRange(ctx, s.deadKey, h.letter, h.letter).Result(); err == nil {
			break
		}
		log.Printf("conn %s: read dead letter %s: %v -- retrying", s.conn, h.letter, err)
		time.Sleep(wait)
	}
	if len(found) == 0 {
		return b // sent again, discarded or erased in the meantime: nothing to do
	}
	field := func(name string) string { v, _ := found[0].Values[name].(string); return v }
	r.order, r.ordered = entryOrder(field("entry")), field("ordered") == "1"
	if err := b.Add(field("entry"), field("task")); err != nil {
		r.refuse(b, "it still cannot be used: "+err.Error())
		return b
	}
	b.SnapshotComplete = false // that load is long over
	for _, tb := range b.Tables {
		if tb.Truncate {
			r.refuse(b, "a truncate cannot be sent again, because the table may have new rows; load the table again")
		}
	}
	return b
}
