package kafka

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/spread"
	"dcraft/platform/internal/contract"
)

var lookEvery = 30 * time.Second // for new partitions; tests make it shorter

const (
	commitEvery = 5 * time.Second
	perRound    = 5000
	queueBytes  = 128 << 20 // of all partitions together
	atOnce      = 4 << 20   // of messages that are decoded together
)

// state is what is saved.
type state struct {
	Run    uint64            `json:"run"`
	Topics map[string]*topic `json:"topics"`
}

type topic struct {
	ID    string         `json:"id,omitempty"` // changes when a topic is deleted and created again
	Parts map[int32]part `json:"parts"`
	// Until holds the ends of the partitions when the first load began. It is loaded once they
	// are reached.
	Until map[int32]int64 `json:"until,omitempty"`
	Rows  int64           `json:"rows,omitempty"` // of the first load
	layout

	name  string
	lanes map[int32]*lane
	told  bool // Schema was called
}

type part struct {
	Next  int64 `json:"next"`
	Epoch int32 `json:"epoch"`
}

type reader struct {
	*source
	f      *connect.Feed
	cl     *kgo.Client // consumes; the one of source only asks
	st     state
	pos    contract.Pos
	dirty  bool
	saved  time.Time
	commit time.Time
	looked time.Time
	clock  time.Time // runs only while messages are fetched, see merge
	shown  time.Time
	paused map[string]map[int32]bool
	names  []string
}

func (s *source) Read(ctx context.Context, f *connect.Feed) error {
	r := &reader{source: s, f: f, paused: map[string]map[int32]bool{}}
	if _, err := f.State(&r.st); err != nil {
		return err
	}
	if r.st.Topics == nil {
		r.st.Topics = map[string]*topic{}
	}
	// A new run makes every position larger than those of an earlier one, also of messages that
	// were sent but not saved. It is stored before the first message is sent.
	r.st.Run++
	r.pos = contract.Pos{r.st.Run, 0, 0}
	start, err := r.begin(ctx)
	if err != nil {
		return err
	}
	if err := r.save(ctx); err != nil {
		return err
	}
	if r.cl, err = s.consumer(start); err != nil {
		return err
	}
	defer r.cl.Close()
	for {
		if err := r.round(ctx); err != nil {
			return err
		}
	}
}

// round fetches, puts in order, sends and saves.
func (r *reader) round(ctx context.Context) error {
	wait := 500 * time.Millisecond
	for _, name := range r.names {
		for _, l := range r.st.Topics[name].lanes {
			if len(l.queue) > 0 {
				wait = 50 * time.Millisecond
			}
		}
	}
	before := time.Now()
	if err := r.fetch(ctx, wait); err != nil {
		return err
	}
	r.clock = r.clock.Add(time.Since(before))
	var ask []string
	for _, name := range r.names {
		if r.st.Topics[name].mustAsk() {
			ask = append(ask, name)
		}
	}
	if len(ask) > 0 {
		ends, err := r.ends(ctx, ask)
		if err != nil {
			return err
		}
		for name, parts := range ends {
			for p, end := range parts {
				if l := r.st.Topics[name].lanes[p]; l != nil {
					l.end = max(l.end, end)
				}
			}
		}
	}
	for _, name := range r.names {
		t := r.st.Topics[name]
		recs := merge(t.lanes, perRound, r.clock)
		err := spread.Portions(len(recs), perRound, atOnce, func(i int) int { return size(recs[i]) }, func(from, to int) error {
			return r.send(ctx, t, recs[from:to])
		})
		if err != nil {
			return err
		}
		if err := r.finishLoad(ctx, t); err != nil {
			return err
		}
	}
	r.holdBack()
	if r.dirty && time.Since(r.saved) >= time.Second {
		if err := r.save(ctx); err != nil {
			return err
		}
	}
	if time.Since(r.saved) >= 10*time.Second { // so that people see that the source is alive
		if err := r.save(ctx); err != nil {
			return err
		}
	}
	if time.Since(r.looked) >= lookEvery {
		return r.look(ctx)
	}
	return ctx.Err()
}

// mustAsk: with one partition the order is given, so the end matters only during a first load.
func (t *topic) mustAsk() bool {
	if len(t.lanes) < 2 {
		return false
	}
	for _, l := range t.lanes {
		if len(l.queue) > 0 {
			return true
		}
	}
	return false
}

func (r *reader) fetch(ctx context.Context, wait time.Duration) error {
	short, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	got := r.cl.PollRecords(short, perRound)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var failed error
	got.EachError(func(topic string, p int32, err error) {
		if failed != nil || errors.Is(err, context.DeadlineExceeded) && topic == "" {
			return
		}
		var lost *kgo.ErrDataLoss
		if errors.As(err, &lost) {
			failed = connect.Lost(fmt.Errorf("Kafka lost messages of %s, partition %d, that were already read (from offset %d to %d). Load this source again", topic, p, lost.ResetTo, lost.ConsumedTo))
			return
		}
		failed = explain(fmt.Sprintf("read partition %d of %s", p, topic), err)
	})
	if failed != nil {
		return failed
	}
	got.EachRecord(func(rec *kgo.Record) {
		if t := r.st.Topics[rec.Topic]; t != nil && t.lanes[rec.Partition] != nil {
			t.lanes[rec.Partition].add(rec)
		}
	})
	return nil
}

// holdBack pauses partitions that are ahead of the others, so that memory stays bounded.
func (r *reader) holdBack() {
	n := 0
	for _, name := range r.names {
		n += len(r.st.Topics[name].lanes)
	}
	most := min(max(queueBytes/max(n, 1), 64<<10), 8<<20)
	for _, name := range r.names {
		for p, l := range r.st.Topics[name].lanes {
			one := map[string][]int32{name: {p}}
			switch is := r.paused[name][p]; {
			case !is && l.bytes > most:
				if r.paused[name] == nil {
					r.paused[name] = map[int32]bool{}
				}
				r.paused[name][p] = true
				r.cl.PauseFetchPartitions(one)
			case is && l.bytes < most/2:
				delete(r.paused[name], p)
				r.cl.ResumeFetchPartitions(one)
			}
		}
	}
}

// send turns messages into rows and hands them on in order.
func (r *reader) send(ctx context.Context, t *topic, recs []*kgo.Record) error {
	var rows []connect.Change
	flush := func() error {
		if len(rows) == 0 {
			return nil
		}
		if err := r.tell(ctx, t); err != nil {
			return err
		}
		err := r.f.Rows(ctx, tableSchema, t.name, rows)
		rows = nil
		return err
	}
	// stop keeps what came before a message that cannot be read, so that only this one is tried again.
	stop := func(why error) error {
		if err := flush(); err != nil {
			return err
		}
		return errors.Join(r.save(ctx), why)
	}
	read := r.readAll(ctx, recs)
	for i, rec := range recs {
		r.pos[1]++
		l := t.lanes[rec.Partition]
		done := func() { l.done, l.epoch, r.dirty = rec.Offset+1, rec.LeaderEpoch, true }
		if rec.Attrs.IsControl() { // marks the end of a transaction
			done()
			continue
		}
		if r.o.leaveOut[place(rec)] {
			slog.Warn("a message is left out, as a person asked", "message", place(rec))
			done()
			continue
		}
		m, err := read[i].message, read[i].err
		if err != nil {
			return stop(err)
		}
		if t.Mode == "" {
			if err := t.decide(r.o, t.name, []*message{m}); err != nil {
				return stop(err)
			}
		}
		if m.op == "t" && t.Mode != byOffset {
			if err := flush(); err != nil {
				return err
			}
			if len(t.Columns) > 0 { // otherwise nothing was ever written
				if err := r.tell(ctx, t); err != nil {
					return err
				}
				if err := r.f.Truncated(ctx, tableSchema, t.name, r.pos); err != nil {
					return err
				}
			}
			done()
			continue
		}
		c, grew, err := t.change(m)
		if err != nil {
			return stop(err)
		}
		if grew {
			t.told = false // rows before this one are sent with the new columns too, which does not hurt them
		}
		c.Pos = r.pos
		rows = append(rows, c)
		done()
		t.Rows++
	}
	return flush() // at most perRound rows
}

// decoded is a message, or why it cannot be read. That matters only once everything before it was sent.
type decoded struct {
	message *message
	err     error
}

const readTogether = 100 // messages for one goroutine, at least

// readAll decodes messages on several processors. Those that are not looked at stay empty.
func (r *reader) readAll(ctx context.Context, recs []*kgo.Record) []decoded {
	out := make([]decoded, len(recs))
	spread.Each(len(recs), readTogether, func(i int) {
		if rec := recs[i]; !rec.Attrs.IsControl() && !r.o.leaveOut[place(rec)] {
			out[i].message, out[i].err = r.read(ctx, rec)
		}
	})
	return out
}

func (r *reader) tell(ctx context.Context, t *topic) error {
	if t.told {
		return nil
	}
	if err := r.f.Schema(ctx, connect.Table{Schema: tableSchema, Name: t.name, Columns: t.Columns, Keys: t.Keys}); err != nil {
		return err
	}
	t.told = true
	return nil
}

// finishLoad reports a topic as loaded once everything that was there at the start is sent.
func (r *reader) finishLoad(ctx context.Context, t *topic) error {
	if t.Until == nil {
		return nil
	}
	var left int64
	for p, end := range t.Until {
		l := t.lanes[p]
		if l == nil {
			continue
		}
		l.waiting(r.clock) // notices a log that ends in a gap
		if at := l.passed(); at < end {
			left += end - at
		}
	}
	if left > 0 {
		if time.Since(r.shown) > 5*time.Second {
			r.shown = time.Now()
			r.f.Progress(ctx, tableSchema, t.name, t.Rows, t.Rows+left)
		}
		return nil
	}
	if err := r.save(ctx); err != nil {
		return err
	}
	if err := r.f.TableLoaded(ctx, tableSchema, t.name, t.Rows); err != nil {
		return err
	}
	t.Until, r.dirty = nil, true
	return nil
}

func (r *reader) save(ctx context.Context) error {
	offsets := kadm.Offsets{}
	for _, name := range r.names {
		t := r.st.Topics[name]
		for p, l := range t.lanes {
			t.Parts[p] = part{Next: l.done, Epoch: l.epoch}
			offsets.Add(kadm.Offset{Topic: name, Partition: p, At: l.done, LeaderEpoch: l.epoch})
		}
	}
	if err := r.f.Save(ctx, r.st, r.pos); err != nil {
		return err
	}
	r.saved, r.dirty = time.Now(), false
	if r.o.group == "" || time.Since(r.commit) < commitEvery {
		return nil
	}
	first := r.commit.IsZero()
	r.commit = time.Now()
	res, err := r.adm.CommitOffsets(ctx, r.o.group, offsets)
	if err == nil {
		err = res.Error()
	}
	if err != nil && first { // only shown in Kafka tools; our own position is stored
		slog.Warn("the progress could not be written to the consumer group", "err", explain("commit offsets", err))
	}
	return nil
}
