package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/redis/go-redis/v9"
)

// laterChanges makes it safe to send dead letters again. While a table has letters, it remembers which rows reached
// the lake after them, so an old letter cannot replace newer values. Tables without letters cost nothing.
//
// It belongs to the committer, which knows what was really written, and is stored like the guards: in the transaction
// that acknowledges the batch (see guards.go for why that is enough).
//
//	fusion:sink:guard:<conn>  "letters:<table>", "newer_pieces" and "newer_lost"
//	fusion:sink:newer:<conn>  list: a table, then a key hash and an entry order for each row, 8 bytes each
type laterChanges struct {
	tables  map[string]*tableLetters
	lost    uint64 // letters up to this entry can no longer be compared with what came later
	size    int
	checked time.Time
	alerts  *alerts
}

type tableLetters struct {
	first, last uint64 // entry order of its oldest and newest letter
	mark        Mark   // newest change that was set aside
	keys        map[uint64]uint64
}

// maxLater bounds the memory: about 200 MB for a connection whose letters nobody handles.
const maxLater = 5_000_000

const lettersCheck = 30 * time.Second

// laterChange is what one batch changed.
type laterChange struct {
	clear  []string // tables to forget, together with all pieces
	reset  bool
	tables map[string]string
	pieces [][]byte
	lost   uint64
}

func newerKey(conn string) string { return "fusion:sink:newer:" + conn }

func newLaterChanges(a *alerts) *laterChanges {
	return &laterChanges{tables: map[string]*tableLetters{}, alerts: a, checked: time.Now()}
}

// entryOrder turns a stream ID, "milliseconds-number", into one number that sorts the same way.
func entryOrder(id string) uint64 {
	ms, n, _ := strings.Cut(id, "-")
	a, _ := strconv.ParseUint(ms, 10, 64)
	b, _ := strconv.ParseUint(n, 10, 64)
	return a<<20 | min(b, 1<<20-1)
}

func (l *laterChanges) forget(c *laterChange) {
	for name := range l.tables {
		c.clear = append(c.clear, name)
	}
	c.reset = true
	l.tables, l.size = map[string]*tableLetters{}, 0
}

// record notes the letters of a committed batch and the rows it wrote. Call it in commit order.
func (l *laterChanges) record(ctx context.Context, s *stream, b *Batch, letters []deadLetter) *laterChange {
	c := &laterChange{tables: map[string]string{}, lost: l.lost}
	if (len(l.tables) > 0 || l.lost > 0) && time.Since(l.checked) > lettersCheck {
		l.checked = time.Now()
		// Only this goroutine adds letters, and a letter stays until its replay is committed: none left means none to protect.
		if n, err := s.rdb.XLen(ctx, s.deadKey).Result(); err == nil && n == 0 {
			l.forget(c)
			l.lost, c.lost = 0, 0
		}
	}
	for _, d := range letters {
		if d.table == "" {
			continue
		}
		at := entryOrder(d.entry)
		t := l.tables[d.table]
		if t == nil {
			t = &tableLetters{first: at, keys: map[uint64]uint64{}}
			l.tables[d.table] = t
		}
		t.first, t.last = min(t.first, at), max(t.last, at)
		if d.mark.Compare(t.mark) > 0 {
			t.mark = d.mark
		}
		c.tables[d.table] = fmt.Sprintf("%d %d %s", t.first, t.last, t.mark)
	}
	for name, tb := range b.Tables {
		if t := l.tables[name]; t != nil {
			if piece := l.rows(name, t, tb); piece != nil {
				c.pieces = append(c.pieces, piece)
			}
		}
	}
	if l.size > maxLater {
		for _, t := range l.tables {
			l.lost = max(l.lost, t.last)
		}
		l.forget(c)
		c.tables, c.pieces, c.lost = nil, nil, l.lost
		l.alerts.raise("sink_replay", "warning", "Changes set aside can no longer be sent again safely",
			"So many rows changed since that the lake writer stopped keeping track of them. Load the affected tables again and discard the messages that were set aside.", 1)
	}
	return c
}

func (l *laterChanges) rows(name string, t *tableLetters, tb *TableBatch) (piece []byte) {
	aside := make(map[int32][]Event, len(tb.Rejected))
	for _, r := range tb.Rejected {
		aside[r.Task] = append(aside[r.Task], r.Rows...)
	}
	orders := make([]uint64, len(tb.Entries))
	for i, id := range tb.Entries {
		orders[i] = entryOrder(id)
	}
	for _, e := range tb.Events {
		at := orders[e.Task]
		if at < t.first {
			continue
		}
		if rows, hit := aside[e.Task]; hit && (len(rows) == 0 || holdsKey(rows, e.PK)) {
			continue
		}
		// A loaded row is newer than a change set aside only if its load began after that change.
		if e.Snap && (!e.HasPos || e.mark().Compare(t.mark) <= 0) {
			continue
		}
		h := xxhash.Sum64String(e.PK)
		known, ok := t.keys[h]
		if ok && (known >= at || known > t.last) {
			continue
		}
		if !ok {
			l.size++
		}
		t.keys[h] = at
		if piece == nil {
			piece = append(binary.AppendUvarint(nil, uint64(len(name))), name...)
		}
		piece = binary.BigEndian.AppendUint64(piece, h)
		piece = binary.BigEndian.AppendUint64(piece, at)
	}
	return piece
}

func holdsKey(rows []Event, pk string) bool {
	for i := range rows {
		if rows[i].PK == pk {
			return true
		}
	}
	return false
}

func (l *laterChanges) restore(piece string) bool {
	b := []byte(piece)
	n, used := binary.Uvarint(b)
	if used <= 0 || uint64(len(b)-used) < n || (uint64(len(b)-used)-n)%16 != 0 {
		return false
	}
	t := l.tables[string(b[used:used+int(n)])]
	if t == nil {
		return false
	}
	for b = b[used+int(n):]; len(b) > 0; b = b[16:] {
		h, at := binary.BigEndian.Uint64(b), binary.BigEndian.Uint64(b[8:])
		known, ok := t.keys[h]
		if !ok {
			l.size++
		}
		t.keys[h] = max(known, at)
	}
	return true
}

// admit takes the rows out of a replayed letter that changed again since it was set aside. The committer must be idle.
func (l *laterChanges) admit(conn string, b *Batch) {
	r := b.replay
	if r == nil || len(b.Tables) == 0 { // refused already, or nothing in it
		return
	}
	if !r.force && (!r.ordered || r.order <= l.lost) {
		r.refuse(b, "it is not known whether its rows changed again since")
		return
	}
	dropped := 0
	for name, tb := range b.Tables {
		t := l.tables[name]
		if t == nil {
			continue
		}
		kept := tb.Events[:0]
		for _, e := range tb.Events {
			if t.keys[xxhash.Sum64String(e.PK)] > r.order {
				dropped++
				continue
			}
			kept = append(kept, e)
		}
		tb.Events = kept
	}
	log.Printf("conn %s: sending dead letter %s again; %d of its rows are left out, the lake has newer ones", conn, r.letter, dropped)
}

// store adds the change to the transaction that acknowledges the batch.
func (c *laterChange) store(ctx context.Context, p redis.Pipeliner, conn string) {
	state, _ := guardKeys(conn)
	if c.reset {
		p.Del(ctx, newerKey(conn))
		p.HDel(ctx, state, "newer_pieces")
		for _, name := range c.clear {
			p.HDel(ctx, state, "letters:"+name)
		}
		p.HSet(ctx, state, "newer_lost", c.lost)
	}
	for name, v := range c.tables {
		p.HSet(ctx, state, "letters:"+name, v)
	}
	for _, piece := range c.pieces {
		p.RPush(ctx, newerKey(conn), piece)
	}
	if n := len(c.pieces); n > 0 {
		p.HIncrBy(ctx, state, "newer_pieces", int64(n))
	}
}

func (s *stream) loadLater(ctx context.Context, saved map[string]string) (*laterChanges, error) {
	l := newLaterChanges(s.alerts)
	l.lost, _ = strconv.ParseUint(saved["newer_lost"], 10, 64)
	newest := uint64(0)
	for field, v := range saved {
		name, ok := strings.CutPrefix(field, "letters:")
		if !ok {
			continue
		}
		t := &tableLetters{keys: map[uint64]uint64{}}
		if _, err := fmt.Sscan(v, &t.first, &t.last, &t.mark.Epoch, &t.mark.Pos[0], &t.mark.Pos[1], &t.mark.Pos[2], &t.mark.TS); err != nil {
			return nil, fmt.Errorf("%s of the stored guards: %w", field, err)
		}
		l.tables[name], newest = t, max(newest, t.last)
	}
	complete, err := s.pieces(ctx, newerKey(s.conn), saved["newer_pieces"], l.restore)
	if err != nil {
		return nil, err
	}
	if !complete {
		l.lost = max(l.lost, newest)
	}
	waiting, err := s.rdb.XLen(ctx, s.deadKey).Result()
	if err != nil {
		return nil, err
	}
	if waiting > 0 { // the alert of a letter may have been lost with the sink that wrote it
		s.alerts.state("sink_dead_letter", "critical", "Changes are set aside",
			fmt.Sprintf("The Redis stream %s holds messages the lake writer could not use. Their changes are not in the lake until they are sent again.", s.deadKey), int(waiting))
	}
	return l, nil
}
