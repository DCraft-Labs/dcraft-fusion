package kinesis

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/kafka"
	"dcraft/platform/internal/connect/spread"
	"dcraft/platform/internal/contract"
)

const (
	held      = 8       // answers of GetRecords in memory, each up to 10 MB of data
	atOnce    = 5000    // records that are decoded together
	atOnceMax = 4 << 20 // and their bytes
)

// state is what is saved.
type state struct {
	Run     uint64             `json:"run"`
	Streams map[string]*stream `json:"streams"`
}

type stream struct {
	Table   kafka.Table       `json:"table"`
	Created float64           `json:"created,omitempty"` // changes when a stream is deleted and created again
	Since   int64             `json:"since,omitempty"`   // only new records: from this time, in ms
	Until   int64             `json:"until,omitempty"`   // of the first load: what had arrived by then
	Rows    int64             `json:"rows,omitempty"`
	Shards  map[string]*shard `json:"shards"`

	name         string
	retention    time.Duration
	listed       []shardInfo
	told, warned bool
	shown        time.Time
}

type shard struct {
	After string `json:"after,omitempty"` // the sequence number of the last record that was handed over
	Seen  int64  `json:"seen,omitempty"`  // what arrived before this was read, in ms
	Done  bool   `json:"done,omitempty"`  // closed by a split or merge, and read to its end

	running bool
}

type reader struct {
	*source
	f      *connect.Feed
	st     state
	names  []string
	pos    contract.Pos
	got    chan batch
	tokens chan struct{}
	wg     sync.WaitGroup
	dirty  bool
	saved  time.Time
	looked time.Time
}

func (s *source) Read(ctx context.Context, f *connect.Feed) error {
	r := &reader{source: s, f: f, got: make(chan batch), tokens: make(chan struct{}, held)}
	if err := r.begin(ctx); err != nil {
		return err
	}
	fetching, stop := context.WithCancel(ctx)
	defer r.wg.Wait()
	defer stop()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		r.start(fetching)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case b := <-r.got:
			err := r.handle(ctx, b)
			<-r.tokens
			if err != nil {
				return err
			}
		case <-tick.C:
		}
		if err := r.finishLoads(ctx); err != nil {
			return err
		}
		// Every second when rows went out, and now and then so that people see that the source is alive.
		if r.dirty && time.Since(r.saved) >= time.Second || time.Since(r.saved) >= 10*time.Second {
			if err := r.save(ctx); err != nil {
				return err
			}
		}
		if time.Since(r.looked) >= lookEvery {
			if err := r.look(ctx); err != nil {
				return err
			}
		}
	}
}

// begin takes up the saved positions, and refuses to go on where records may be gone.
func (r *reader) begin(ctx context.Context) error {
	if _, err := r.f.State(&r.st); err != nil {
		return err
	}
	if r.st.Streams == nil {
		r.st.Streams = map[string]*stream{}
	}
	// A new run makes every position larger than those of an earlier one.
	r.st.Run++
	r.pos = contract.Pos{r.st.Run, 0, 0}
	now := time.Now()
	for _, w := range r.f.Tables() {
		st := r.st.Streams[w.Name]
		if st == nil || !w.Loaded && st.Until == 0 { // new, or one more connection wants the stream
			fresh := &stream{Until: now.UnixMilli(), Shards: map[string]*shard{}}
			if st != nil {
				fresh.Table, fresh.Created = st.Table, st.Created
			}
			if r.fromEnd {
				fresh.Since = now.UnixMilli()
			}
			st, r.st.Streams[w.Name] = fresh, fresh
		} else if w.Loaded {
			st.Until = 0
		}
		st.name = w.Name
		if !r.rows.Agrees(w.Name, &st.Table) {
			return connect.Lost(fmt.Errorf("the way in which rows of %s are told apart was changed. Load this source again", w.Name))
		}
		r.names = append(r.names, w.Name)
	}
	if err := r.look(ctx); err != nil {
		return err
	}
	again := false
	for _, name := range r.names {
		st := r.st.Streams[name]
		id, seen := st.stale(now)
		switch {
		case id == "":
		case st.Until != 0:
			// The first load starts at the oldest record, so it can simply start again.
			slog.Warn("the first load of a stream starts again, records may have expired since it stopped", "stream", name)
			st.Shards, st.Until, st.Rows, again = map[string]*shard{}, now.UnixMilli(), 0, true
		default:
			return connect.Lost(fmt.Errorf("%s, shard %s: it was read up to %s, and the stream keeps records for %d hours. %s",
				name, id, seen.UTC().Format(time.RFC3339), int(st.retention.Hours()), lostText))
		}
	}
	if again {
		if err := r.look(ctx); err != nil {
			return err
		}
	}
	return r.save(ctx) // before the first row, so that its run is not used twice
}

// stale names a shard whose next records may have expired before now.
func (st *stream) stale(now time.Time) (string, time.Time) {
	for _, info := range st.listed {
		sh := st.Shards[info.ShardID]
		if !sh.Done && !st.waits(info) && sh.Seen > 0 && now.Sub(time.UnixMilli(sh.Seen)) > st.retention {
			return info.ShardID, time.UnixMilli(sh.Seen)
		}
	}
	return "", time.Time{}
}

const lostText = "Records may have left the stream before they were read. Load this source again to go on with what is there, " +
	"and keep records longer (the retention of the stream)"

// handle turns the records of one answer into rows, hands them on and then moves the position.
func (r *reader) handle(ctx context.Context, b batch) error {
	if b.err != nil {
		if err := r.save(ctx); err != nil {
			return err
		}
		return b.err
	}
	st, sh := b.st, b.st.Shards[b.id]
	err := spread.Portions(len(b.records), atOnce, atOnceMax, func(i int) int { return weight(b.records[i].Data) }, func(from, to int) error {
		return r.send(ctx, st, sh, b.id, b.records[from:to])
	})
	if err != nil {
		return err
	}
	if b.done {
		sh.Done, r.dirty = true, true
		r.looked = time.Time{} // for the shards that came out of this one
		return nil
	}
	sh.Seen = b.asked.UnixMilli() - b.behind
	return r.behind(ctx, st, b.id, time.Duration(b.behind)*time.Millisecond)
}

// weight is the room that a record may take. What a packed one holds is only seen afterwards.
func weight(data []byte) int {
	if len(data) > 1 && data[0] == 0x1f && data[1] == 0x8b {
		return atOnceMax / 16
	}
	return len(data) + 200
}

// send hands on some records of a shard and moves its position behind them.
func (r *reader) send(ctx context.Context, st *stream, sh *shard, id string, records []record) error {
	var rows []connect.Change
	after := ""
	flush := func() error {
		if len(rows) > 0 {
			if err := r.tell(ctx, st); err != nil {
				return err
			}
			if err := r.f.Rows(ctx, tableSchema, st.name, rows); err != nil {
				return err
			}
			rows = nil
		}
		if after != "" {
			sh.After, r.dirty = after, true
		}
		return nil
	}
	// stop keeps what came before a record that cannot be read, so that only this one is tried again.
	stop := func(why error) error {
		if err := flush(); err != nil {
			return err
		}
		if err := r.save(ctx); err != nil {
			return err
		}
		return why
	}
	type unpacked struct {
		messages []kafka.Read
		err      error
	}
	all := make([]unpacked, len(records))
	spread.Each(len(records), 100, func(i int) {
		messages, err := r.messages(st.name, id, records[i])
		all[i] = unpacked{r.rows.Decode(ctx, st.name, messages), err}
	})
	for i, rec := range records {
		if all[i].err != nil {
			return stop(all[i].err)
		}
		for _, m := range all[i].messages {
			r.pos[1]++
			c, grew, err := r.rows.Change(st.name, &st.Table, m)
			if err != nil {
				return stop(err)
			}
			if c.Op == kafka.Truncate {
				if err := flush(); err != nil {
					return err
				}
				if len(st.Table.Columns) > 0 { // otherwise nothing was ever written
					if err := r.tell(ctx, st); err != nil {
						return err
					}
					if err := r.f.Truncated(ctx, tableSchema, st.name, r.pos); err != nil {
						return err
					}
				}
				continue
			}
			st.told = st.told && !grew
			c.Pos = r.pos
			rows = append(rows, c)
			st.Rows++
		}
		after = rec.SequenceNumber
	}
	return flush()
}

// behind warns, and then stops, when a shard is read too late for the retention of its stream.
func (r *reader) behind(ctx context.Context, st *stream, id string, by time.Duration) error {
	if st.Until != 0 || st.retention == 0 { // a first load starts at the oldest record, which is this old
		return nil
	}
	if by > st.retention {
		return connect.Lost(fmt.Errorf("%s, shard %s: the source is further behind than the %d hours for which the stream keeps records. %s",
			st.name, id, int(st.retention.Hours()), lostText))
	}
	if !st.warned && by > st.retention/4*3 {
		st.warned = true
		r.f.Warn(ctx, tableSchema, st.name, fmt.Sprintf("Reading is %d hours behind, and the stream keeps records for %d hours. "+
			"Make the retention longer, or records are lost", int(by.Hours()), int(st.retention.Hours())))
	}
	return nil
}

func (r *reader) tell(ctx context.Context, st *stream) error {
	if st.told {
		return nil
	}
	if err := r.f.Schema(ctx, st.Table.Schema(tableSchema, st.name)); err != nil {
		return err
	}
	st.told = true
	return nil
}

// finishLoads reports a stream as loaded once every shard is read up to when the load began.
func (r *reader) finishLoads(ctx context.Context) error {
	for _, name := range r.names {
		st := r.st.Streams[name]
		if st.Until == 0 {
			continue
		}
		caught := true
		for _, info := range st.listed {
			sh := st.Shards[info.ShardID]
			caught = caught && (sh.Done || sh.Seen >= st.Until)
		}
		if !caught {
			if time.Since(st.shown) > 5*time.Second {
				st.shown = time.Now()
				r.f.Progress(ctx, tableSchema, name, st.Rows, 0)
			}
			continue
		}
		if err := r.save(ctx); err != nil {
			return err
		}
		if err := r.f.TableLoaded(ctx, tableSchema, name, st.Rows); err != nil {
			return err
		}
		st.Until, r.dirty = 0, true
	}
	return nil
}

func (r *reader) save(ctx context.Context) error {
	if err := r.f.Save(ctx, r.st, r.pos); err != nil {
		return err
	}
	r.saved, r.dirty = time.Now(), false
	return nil
}
