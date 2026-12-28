package mqtt

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/kafka"
	"dcraft/platform/internal/contract"
)

const (
	batchRows = inFlight
	batchMax  = 4 << 20 // bytes of a batch
	recentMax = 2000    // messages that the broker may send again; those of the last batch in any case
	keptMax   = 10_000  // retained topics and newest times that are remembered
	saveEvery = time.Second
)

var (
	sampleWait = 10 * time.Second // for some messages of a sample
	firstWait  = 2 * time.Second  // for the retained messages of a new table
)

// state is what is saved.
type state struct {
	Run      uint64            `json:"run"`
	ClientID string            `json:"client_id,omitempty"` // the session at the broker, unless the settings name one
	Filters  []string          `json:"filters,omitempty"`   // that the session at the broker has subscribed
	Tables   map[string]*saved `json:"tables"`
	Recent   []string          `json:"recent,omitempty"` // fingerprints of the last messages
}

type saved struct {
	Table    kafka.Table       `json:"table"`
	Loading  bool              `json:"loading,omitempty"`
	Rows     int64             `json:"rows,omitempty"`
	Retained map[string]string `json:"retained,omitempty"` // topic: fingerprint of the retained message
	Newest   map[string]int64  `json:"newest,omitempty"`   // fingerprint of a key: time of its newest value, in ms
	told     bool
	warned   map[string]bool
}

type reader struct {
	*source
	f     *connect.Feed
	c     *client
	st    state
	names []string // tables that somebody wants
	pos   contract.Pos
	seq   int64
	dirty bool
	saved time.Time
}

func (s *source) Read(ctx context.Context, f *connect.Feed) error {
	r := &reader{source: s, f: f}
	if _, err := f.State(&r.st); err != nil {
		return err
	}
	if r.st.Tables == nil {
		r.st.Tables = map[string]*saved{}
	}
	r.st.Run++
	r.pos = contract.Pos{r.st.Run, 0, 0}
	// MQTT keeps what arrives while nobody reads for one "client ID", so this one must stay the
	// same when the settings change.
	if r.st.ClientID == "" {
		r.st.ClientID = "fusion" + randomHex(8) // 22 characters: every broker takes these
	}
	var fresh, filters []string
	wanted := map[string]string{} // filter: table
	for _, w := range f.Tables() {
		at := slices.IndexFunc(s.topics, func(t topic) bool { return t.name == w.Name })
		if at < 0 {
			return connect.Fatal(fmt.Errorf("the table %s is copied, but the settings of the source have no line for it", w.Name))
		}
		st := r.st.Tables[w.Name]
		if st == nil {
			st = &saved{Table: s.table(s.topics[at])}
			r.st.Tables[w.Name] = st
		}
		st.warned = map[string]bool{}
		if !s.rows.Agrees(w.Name, &st.Table) {
			return connect.Lost(fmt.Errorf("the way in which rows of %s are told apart was changed. Load this source again", w.Name))
		}
		if !w.Loaded {
			if !st.Loading { // new, or one more connection wants it: retained messages count again
				st.Loading, st.Retained = true, nil
			}
			fresh = append(fresh, w.Name)
		}
		r.names = append(r.names, w.Name)
		filters = append(filters, s.topics[at].filter)
		wanted[s.topics[at].filter] = w.Name
	}
	if len(filters) == 0 {
		<-ctx.Done()
		return ctx.Err()
	}
	if err := r.save(ctx); err != nil { // before the first row, so that its run is not used twice
		return err
	}
	l := s.login
	switch {
	case f.Sampling():
		l = s.aside()
	case l.clientID == "":
		l.clientID = r.st.ClientID
	}
	c, err := dial(ctx, l)
	if err != nil {
		return err
	}
	defer c.close()
	r.c = c
	if !c.session {
		if len(r.st.Filters) > 0 {
			for _, name := range r.names {
				f.Warn(ctx, tableSchema, name, "The broker did not keep the session, so messages that were sent while the source did not read are lost. "+
					"Let the broker keep sessions longer, and keep its queue large enough")
			}
		}
		r.st.Filters = nil
	}
	// Subscribing again makes the broker send retained messages again, so only what is new is asked for.
	var ask []string
	for _, filter := range filters {
		if !slices.Contains(r.st.Filters, filter) || slices.Contains(fresh, wanted[filter]) {
			ask = append(ask, filter)
		}
	}
	if len(ask) > 0 {
		if err := c.subscribe(ctx, ask); err != nil {
			return err
		}
		for _, filter := range ask {
			if !slices.Contains(r.st.Filters, filter) {
				r.st.Filters = append(r.st.Filters, filter)
			}
		}
		if err := r.save(ctx); err != nil {
			return err
		}
	}
	if len(fresh) > 0 {
		// MQTT has no history: the first load is what the broker sends at once, its retained messages.
		wait := firstWait
		if f.Sampling() {
			wait = sampleWait
		}
		if err := r.follow(ctx, time.After(wait), f.Sampling()); err != nil {
			return err
		}
		for _, name := range fresh {
			st := r.st.Tables[name]
			if err := r.tell(ctx, name, st); err != nil {
				return err
			}
			if err := r.save(ctx); err != nil {
				return err
			}
			if err := f.TableLoaded(ctx, tableSchema, name, st.Rows); err != nil {
				return err
			}
			st.Loading, r.dirty = false, true
		}
	}
	return r.follow(ctx, nil, false)
}

// follow hands on what arrives until ctx ends, or until the given time.
func (r *reader) follow(ctx context.Context, until <-chan time.Time, sampling bool) error {
	alive := time.NewTicker(saveEvery)
	defer alive.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-until:
			return nil
		case <-r.c.done:
			return r.c.err
		case <-alive.C:
			// Every second when something changed, and now and then so that people see that the source is alive.
			if r.dirty && time.Since(r.saved) >= saveEvery || time.Since(r.saved) >= 10*time.Second {
				if err := r.save(ctx); err != nil {
					return err
				}
			}
		case m := <-r.c.in:
			batch, held := []publish{m}, len(m.payload)
		more:
			for len(batch) < batchRows && held < batchMax { // what has arrived meanwhile goes in the same batch
				select {
				case m = <-r.c.in:
					batch, held = append(batch, m), held+len(m.payload)
				default:
					break more
				}
			}
			if err := r.handle(ctx, batch); err != nil {
				return err
			}
			if sampling {
				return nil
			}
		}
	}
}

// handle turns a batch into rows, stores them, and only then confirms the messages. The state
// is saved every second only: a row is safe once it is in Redis, and the state holds no more than
// what is needed to notice a repeated or late message.
func (r *reader) handle(ctx context.Context, batch []publish) error {
	rows := map[string][]connect.Change{}
	var recent map[string]bool
	if slices.ContainsFunc(batch, func(m publish) bool { return m.dup }) {
		recent = make(map[string]bool, len(r.st.Recent))
		for _, mark := range r.st.Recent {
			recent[mark] = true
		}
	}
	ready := r.prepare(ctx, batch)
	confirmed := 0
	flush := func() error {
		for _, name := range r.names {
			if len(rows[name]) == 0 {
				continue
			}
			if err := r.tell(ctx, name, r.st.Tables[name]); err != nil {
				return err
			}
			if err := r.f.Rows(ctx, tableSchema, name, rows[name]); err != nil {
				return err
			}
			delete(rows, name)
		}
		r.dirty = true
		if time.Since(r.saved) >= saveEvery {
			return r.save(ctx)
		}
		return nil
	}
	confirm := func(upTo int) error {
		var ids []uint16
		for ; confirmed < upTo; confirmed++ {
			if id := batch[confirmed].id; id != 0 {
				ids = append(ids, id)
			}
		}
		if err := r.c.confirm(ids); err != nil {
			// The broker sends them again: remember that their rows are stored.
			if e := r.save(ctx); e != nil {
				return e
			}
			return fmt.Errorf("could not confirm messages to the broker: %w", err)
		}
		return nil
	}
	for i, m := range batch {
		mark := ready[i].mark
		// A payload of no bytes takes back a retained message, and says nothing else.
		if len(m.payload) > 0 && !(m.dup && recent[mark]) {
			if err := r.one(ctx, m, ready[i], rows); err != nil {
				// What came before is stored and confirmed, so that only this message comes again.
				if e := flush(); e != nil {
					return e
				}
				if e := r.save(ctx); e != nil {
					return e
				}
				if e := confirm(i); e != nil {
					return e
				}
				return err
			}
			r.st.Recent = append(r.st.Recent, mark)
		}
	}
	if over := len(r.st.Recent) - max(recentMax, len(batch)); over > 0 {
		r.st.Recent = slices.Delete(r.st.Recent, 0, over)
	}
	if err := flush(); err != nil {
		return err
	}
	return confirm(len(batch))
}

func (r *reader) one(ctx context.Context, m publish, one prepared, rows map[string][]connect.Change) error {
	if one.topic == nil {
		return nil
	}
	t, mark, err := *one.topic, one.mark, one.err
	st := r.st.Tables[t.name]
	if m.retain && st.Retained[m.topic] == mark { // sent again with a new subscription
		return nil
	}
	var change connect.Change
	grew := false
	if err == nil {
		r.pos[1]++
		change, grew, err = r.rows.Change(t.name, &st.Table, one.read)
	}
	if err != nil {
		if !r.skipBad || connect.IsFatal(err) && st.Table.Mode == "" {
			return connect.Fatal(fmt.Errorf("%w. Change the settings, or choose to skip messages that cannot be read", err))
		}
		r.warn(ctx, t.name, st, "bad", "Messages that cannot be read were skipped: "+err.Error())
		return nil
	}
	if m.retain { // only now: one that failed must be read again
		if st.Retained == nil {
			st.Retained = map[string]string{}
		}
		if _, known := st.Retained[m.topic]; known || len(st.Retained) < keptMax {
			st.Retained[m.topic] = mark
		}
	}
	if one.binary {
		r.warn(ctx, t.name, st, "binary", "Messages that are not text are kept as base64 text in the column value")
	}
	if one.measured != 0 && r.late(st, t.name, change, one.measured) {
		r.warn(ctx, t.name, st, "late", "Messages that arrived after a newer one of the same key were not applied")
		return nil
	}
	if len(st.Newest) >= keptMax {
		r.warn(ctx, t.name, st, "keys", fmt.Sprintf("More than %d keys: for further keys a late message is not noticed and replaces a newer one", keptMax))
	}
	st.told = st.told && !grew
	change.Pos = r.pos
	rows[t.name] = append(rows[t.name], change)
	st.Rows++
	return nil
}

// late says whether a newer value of this key was applied already, and remembers this one.
func (r *reader) late(st *saved, table string, change connect.Change, measured int64) bool {
	if slices.Contains(r.keys[table], r.times[table]) {
		return false // every time is a row of its own: a late one fills a gap
	}
	key, _ := json.Marshal(change.Key)
	mark := fingerprint(key)
	newest, known := st.Newest[mark]
	if known && measured < newest {
		return true
	}
	if st.Newest == nil {
		st.Newest = map[string]int64{}
	}
	if known || len(st.Newest) < keptMax {
		st.Newest[mark] = measured
	}
	return false
}

func (r *reader) warn(ctx context.Context, table string, st *saved, kind, text string) {
	if !st.warned[kind] {
		st.warned[kind] = true
		slog.Warn("mqtt", "table", table, "about", kind)
		r.f.Warn(ctx, tableSchema, table, text)
	}
}

func (r *reader) tell(ctx context.Context, name string, st *saved) error {
	if st.told {
		return nil
	}
	i := slices.IndexFunc(r.topics, func(t topic) bool { return t.name == name })
	if err := r.f.Schema(ctx, r.completed(r.topics[i], st.Table.Schema(tableSchema, name))); err != nil {
		return err
	}
	st.told = true
	return nil
}

func (r *reader) save(ctx context.Context) error {
	if err := r.f.Save(ctx, r.st, r.pos); err != nil {
		return err
	}
	r.saved, r.dirty = time.Now(), false
	return nil
}
