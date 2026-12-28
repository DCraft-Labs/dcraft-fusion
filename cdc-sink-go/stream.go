package main

import (
	"context"
	"errors"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// stream reads one connection's Redis stream as part of a consumer group.
type stream struct {
	rdb              *redis.Client
	reader           *redis.Client // for new entries; it never repeats a read by itself
	conn, key, group string
	consumer         string
	deadKey          string // messages that cannot be used, kept until somebody handles them
	stats            *ConnStats
	alerts           *alerts
	checked          time.Time // when we last looked for entries of other consumers
	recovering       bool      // reading our own unacknowledged entries, not new ones
	recovered        string    // the last of them that was read
	held             *together // what waits for the end of a transaction
}

// idleOwner: a consumer that left an entry alone this long is taken to be gone.
const idleOwner = 60 * time.Second

func newStream(ctx context.Context, rdb *redis.Client, cfg Config, cp *controlPlane, consumer, conn string) *stream {
	s := &stream{rdb: rdb, reader: onceOnly(ctx, rdb), conn: conn, key: cfg.StreamPrefix + conn, group: cfg.Group, consumer: consumer,
		deadKey: "fusion:sink:dead:" + conn, stats: newConnStats(conn), alerts: newAlerts(ctx, cp, conn)}
	s.createGroup(ctx)
	s.stats.StartPublisher(ctx, rdb)
	s.recover()
	return s
}

// onceOnly returns a client that reports a broken read. The usual client repeats it without telling: the entries of
// the lost answer then wait until the next start and are written after newer changes of the same rows.
func onceOnly(ctx context.Context, rdb *redis.Client) *redis.Client {
	opt := *rdb.Options()
	opt.MaxRetries, opt.PoolSize, opt.MinIdleConns = -1, 1, 0
	reader := redis.NewClient(&opt)
	context.AfterFunc(ctx, func() { _ = reader.Close() })
	return reader
}

func (s *stream) createGroup(ctx context.Context) {
	if err := s.rdb.XGroupCreateMkStream(ctx, s.key, s.group, "0").Err(); err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
		log.Printf("conn %s: group create: %v", s.conn, err)
	}
}

// recover makes the next reads return our own unacknowledged entries, oldest first, before any new one.
func (s *stream) recover() {
	s.recovering, s.recovered = true, "0"
	if s.held != nil {
		s.held.drop()
	}
}

// takeOver collects the entries an earlier sink read but did not commit, and returns when no other consumer holds
// any. New entries must not be read before: they are newer, and the old ones would then overwrite them. This only
// works fully with one sink at a time (deployment strategy Recreate): while two overlap, both read new entries.
func (s *stream) takeOver(ctx context.Context) {
	s.checked = time.Now()
	told := false
	for ; ; time.Sleep(time.Second) {
		pending, err := s.rdb.XPending(ctx, s.key, s.group).Result()
		if err != nil {
			log.Printf("conn %s: read pending entries: %v", s.conn, err)
			continue
		}
		others := int64(0)
		for name, n := range pending.Consumers {
			if name != s.consumer {
				others += n
			}
		}
		if others == 0 {
			return
		}
		if !told {
			log.Printf("conn %s: waiting for %d entries another sink is still working on", s.conn, others)
			told = true
		}
		for name := range pending.Consumers {
			if name != s.consumer {
				s.claim(ctx, name)
			}
		}
	}
}

func (s *stream) claim(ctx context.Context, from string) {
	for {
		idle, err := s.rdb.XPendingExt(ctx, &redis.XPendingExtArgs{Stream: s.key, Group: s.group, Consumer: from, Idle: idleOwner, Start: "-", End: "+", Count: 500}).Result()
		if err != nil || len(idle) == 0 {
			return
		}
		ids := make([]string, len(idle))
		for i, p := range idle {
			ids[i] = p.ID
		}
		got, err := s.rdb.XClaim(ctx, &redis.XClaimArgs{Stream: s.key, Group: s.group, Consumer: s.consumer, MinIdle: idleOwner, Messages: ids}).Result()
		if err != nil {
			log.Printf("conn %s: claim: %v", s.conn, err)
			return
		}
		held := 0
		for _, m := range got {
			if m.Values != nil {
				held++
			}
		}
		log.Printf("conn %s: took over %d entries from %s", s.conn, held, from)
		s.recover()
		if held < len(ids) {
			// Either the other sink came back and finished them, or the stream was cut before they were written.
			s.lost(ctx, ids)
		}
	}
}

// lost reports entries that are gone from the stream although nobody acknowledged them.
func (s *stream) lost(ctx context.Context, ids []string) {
	gone := 0
	for _, id := range ids {
		if in, err := s.rdb.XRange(ctx, s.key, id, id).Result(); err == nil && len(in) == 0 {
			gone++
			// A reload that is running must not remove rows now. The time counts too, in case an older entry is found later.
			at := max(entryOrder(id), entryOrder(strconv.FormatInt(time.Now().UnixMilli(), 10)+"-0"))
			s.rdb.HSet(ctx, "fusion:sink:guard:"+s.conn, "reload_lost", at)
			s.rdb.XAck(ctx, s.key, s.group, id)
		}
	}
	if gone > 0 {
		s.alerts.raise("sink_entries_lost", "critical", "Changes were removed before they reached the lake",
			"Messages were deleted from the Redis stream before the lake writer finished them, usually because the stream has a length limit. Load the affected tables again.", gone)
	}
}

// read returns the next batches in stream order. It waits up to MaxWait for BatchEvents events. Messages that cannot
// be used are set aside with the batch around them.
func (s *stream) read(ctx context.Context, cfg Config) (out []*Batch) {
	if time.Since(s.checked) >= 30*time.Second {
		s.takeOver(ctx)
	}
	cur := newBatch()
	events := 0
	deadline := time.Now().Add(cfg.MaxWait)
	for events < cfg.BatchEvents {
		from := ">"
		if s.recovering {
			from = s.recovered
		}
		tRead := time.Now()
		res, err := s.reader.XReadGroup(ctx, &redis.XReadGroupArgs{Group: s.group, Consumer: s.consumer, Streams: []string{s.key, from}, Count: 8, Block: 200 * time.Millisecond}).Result()
		phase(0, tRead)
		if err != nil && err != redis.Nil {
			if strings.Contains(err.Error(), "NOGROUP") {
				s.createGroup(ctx)
			} else {
				log.Printf("conn %s: read: %v", s.conn, err)
				time.Sleep(500 * time.Millisecond)
			}
			s.recover() // entries may have been handed to us without arriving
			break
		}
		got := 0
		for _, r := range res {
			for _, m := range r.Messages {
				got++
				if s.recovering {
					s.recovered = m.ID
				}
				if m.Values == nil {
					s.lost(ctx, []string{m.ID})
					continue
				}
				raw, _ := m.Values["task"].(string)
				before := cur.Events
				err := cur.Add(m.ID, raw)
				if errors.Is(err, errNextBatch) {
					out = append(out, cur)
					cur, before = newBatch(), 0
					err = cur.Add(m.ID, raw)
				}
				if errors.Is(err, errReplay) {
					if len(cur.IDs) > 0 {
						out = append(out, cur)
					}
					out = append(out, s.replayBatch(ctx, m.ID, raw))
					cur = newBatch()
					continue
				}
				if err != nil {
					log.Printf("conn %s: entry %s cannot be used: %s", s.conn, m.ID, reasonOf(err))
					cur.setAside(m.ID, raw, err)
				}
				events += cur.Events - before
			}
		}
		if got > 0 && s.recovering {
			log.Printf("conn %s: recovered %d pending entries from PEL", s.conn, got)
		}
		if got == 0 {
			s.recovering = false // no more unacked entries of ours
		}
		late, some := time.Now().After(deadline), len(cur.IDs) > 0 || len(out) > 0
		if got == 0 && (late || some) || late && some {
			break
		}
	}
	if len(cur.IDs) > 0 {
		out = append(out, cur)
	}
	return out
}
