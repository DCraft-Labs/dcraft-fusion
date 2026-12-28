package kinesis

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"dcraft/platform/internal/connect"
)

var (
	lookEvery = 30 * time.Second       // for new shards and a changed retention
	idle      = time.Second            // after an answer without records
	pace      = 200 * time.Millisecond // Kinesis takes five calls a second for one shard
)

// batch is one answer of GetRecords.
type batch struct {
	st      *stream
	id      string
	records []record
	behind  int64     // ms from the newest record of the shard
	asked   time.Time // when the answer was asked for
	done    bool
	err     error
}

// look finds shards that a split or merge made, and forgets those whose records have expired.
func (r *reader) look(ctx context.Context) error {
	r.looked = time.Now()
	for _, name := range r.names {
		st := r.st.Streams[name]
		about, err := r.api.describe(ctx, name)
		if err != nil {
			return explain("describe the stream "+name, name, err)
		}
		if st.Created != 0 && about.Created != st.Created {
			return connect.Lost(fmt.Errorf("the stream %s was deleted and created again. Load this source again", name))
		}
		st.Created, st.retention = about.Created, time.Duration(about.Retention)*time.Hour
		listed, err := r.api.shards(ctx, name)
		if err != nil {
			return explain("list the shards of "+name, name, err)
		}
		there := map[string]bool{}
		for _, info := range listed {
			there[info.ShardID] = true
			if st.Shards[info.ShardID] != nil {
				continue
			}
			// Its records came after those of its parents.
			sh := &shard{Seen: st.Since}
			for _, p := range []string{info.Parent, info.Adjacent} {
				if old := st.Shards[p]; old != nil && old.Seen > 0 && (sh.Seen == st.Since || old.Seen < sh.Seen) {
					sh.Seen = old.Seen
				}
			}
			st.Shards[info.ShardID], r.dirty = sh, true
		}
		for id, sh := range st.Shards {
			if there[id] || sh.running { // one that is read now is forgotten the next time
				continue
			}
			if !sh.Done && sh.After != "" {
				return connect.Lost(fmt.Errorf("%s: the shard %s is gone before it was read to its end. %s", name, id, lostText))
			}
			delete(st.Shards, id)
		}
		st.listed = listed
	}
	return nil
}

// waits says whether a parent of the shard is not read to its end yet. Until then, records of
// a partition key could be older there than here.
func (st *stream) waits(info shardInfo) bool {
	for _, p := range []string{info.Parent, info.Adjacent} {
		if before := st.Shards[p]; p != "" && before != nil && !before.Done {
			return true
		}
	}
	return false
}

// start reads every shard that may be read and is not yet.
func (r *reader) start(ctx context.Context) {
	for _, name := range r.names {
		st := r.st.Streams[name]
		for _, info := range st.listed {
			sh := st.Shards[info.ShardID]
			if sh == nil || sh.running || sh.Done || st.waits(info) {
				continue
			}
			sh.running = true
			since := time.Time{}
			if st.Since > 0 {
				since = time.UnixMilli(st.Since)
			}
			r.wg.Add(1)
			go r.fetch(ctx, st, info.ShardID, sh.After, since)
		}
	}
}

// fetch reads one shard until it ends or ctx does. It does not touch the state: the main loop
// does, after the records were handed over.
func (r *reader) fetch(ctx context.Context, st *stream, id, after string, since time.Time) {
	defer r.wg.Done()
	name := st.name
	at, wait, reported, fails := "", time.Duration(0), time.Time{}, 0
	for {
		if sleep(ctx, wait) != nil {
			return
		}
		select {
		case r.tokens <- struct{}{}: // given back by the main loop, or below
		case <-ctx.Done():
			return
		}
		b := batch{st: st, id: id, asked: time.Now()}
		var got records
		var err error
		if at == "" {
			at, err = r.api.iterator(ctx, name, id, after, since)
		}
		if err == nil {
			err = r.api.read(ctx, at, &got)
		}
		switch {
		case err == nil:
			b.records, b.behind, b.done = got.Records, got.Behind, got.Next == ""
			at, wait, fails = got.Next, pace, 0
			if n := len(got.Records); n > 0 {
				after = got.Records[n-1].SequenceNumber
			} else {
				wait = idle
			}
		case code(err) == "ExpiredIteratorException": // after five minutes, when the destination was slow
			<-r.tokens
			at, wait = "", 0
			continue
		case busy(err):
			<-r.tokens
			wait = min(max(2*wait, time.Second), 20*time.Second)
			slog.Debug("Kinesis is busy", "stream", name, "shard", id, "err", err)
			continue
		case ctx.Err() != nil:
			<-r.tokens
			return
		case code(err) == "" && !errors.Is(err, errKeys) && fails < 4: // the connection
			<-r.tokens
			fails++
			wait = time.Duration(fails) * time.Second
			continue
		default:
			b.err = explain(fmt.Sprintf("read the shard %s of %s", id, name), name, err)
		}
		// Empty answers only say how far the shard is read: once a second is enough.
		if len(b.records) == 0 && !b.done && b.err == nil && time.Since(reported) < time.Second {
			<-r.tokens
			continue
		}
		reported = time.Now()
		select {
		case r.got <- b:
		case <-ctx.Done():
			<-r.tokens
			return
		}
		if b.done || b.err != nil {
			return
		}
	}
}
