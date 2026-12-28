package main

import (
	"context"
	"fmt"
	"log"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// The guards have to survive a restart: without them a loaded row could replace a newer change, or a truncated table
// could get old rows back.
//
// They are stored in the Redis that holds the stream, and every change to them is written in the same transaction
// that acknowledges the batch it comes from (stream.finish). That gives both properties we need:
//   - They never run ahead of the data. The reader is several batches ahead of the committer, so each batch carries
//     its own change, and Redis applies it only together with the acknowledgement, which follows the lake commit.
//     After a crash in between, the batch is read again and passes the guards as they were before it.
//   - They cannot get lost alone. A Redis that falls back to an earlier state loses the acknowledgements and the
//     guards of the same batches, and those batches come back. This needs maxmemory-policy noeviction, as the
//     stream itself does: with another policy Redis may drop either. Missing keys are noticed and reported.
//
// One transaction per batch is the only traffic; there is no call per event.
//
//	fusion:sink:guard:<conn>    hash: load, since, pieces, safe, stream, and "truncated:<table>" for each emptied table;
//	                            also what reload.go and later.go keep
//	fusion:sink:touched:<conn>  list: hashes of the keys changed during a load (SnapshotGuard.Filter), 8 bytes each
type guards struct {
	load        *SnapshotGuard
	truncations Truncations
	safe        Mark               // newest position so far: a batch without one still commits up to here
	cut         Mark               // the lake was made to show at least this in one step (together.go)
	incomplete  bool               // part of the record of a running load is missing
	outside     map[string]bool    // tables that had rows while no load ran
	reloadIn    map[string]*loadID // the load during which a table's reload began, if this process saw that
	reloading   map[string]uint64  // epochs of the tables that are being loaded again, as the reader sees it (reload.go)
	later       *laterChanges      // belongs to the committer
	reloads     *reloads           // so does this
	alerts      *alerts
}

// States of a load. A guard that waits is open without having seen a loaded row.
const (
	loadWaiting = "waiting"
	loadRunning = "running"
	loadDone    = "done"
)

// loadWait: when no row was loaded for this long, none is coming. A later load opens the guard with snapshot_begin,
// or with its first row when the sender does not send that.
const loadWait = 6 * time.Hour

// guardChange is what one batch changed.
type guardChange struct {
	truncated Truncations
	load      string // new state, or ""
	since     time.Time
	forget    bool // the touched keys so far are no longer needed
	touched   [][]byte
	safe      Mark
}

func guardKeys(conn string) (state, touched string) {
	return "fusion:sink:guard:" + conn, "fusion:sink:touched:" + conn
}

// filter takes the rows out of a batch that must not reach the lake, and notes on it what changed. Call once per
// batch, in stream order.
func (g *guards) filter(conn string, b *Batch) {
	c := &guardChange{truncated: g.truncations.Filter(b.Tables)}
	b.guard = c
	if b.replay == nil {
		g.follow(conn, b, c)
	}
	if g.load.Open {
		c.touched = append(c.touched, g.load.Filter(b.Tables)...)
		if g.load.first != nil {
			g.load.first.mark(b.Tables)
			for name, tb := range b.Tables {
				tb.reloading = g.reloadIn[name] == g.load.first.id
			}
		}
	} else {
		for name := range b.Tables {
			g.outside[name] = true
		}
	}
	if b.SnapshotComplete {
		clear(g.reloading)
	}
	if b.SnapshotComplete && g.load.Open {
		log.Printf("conn %s: snapshot complete; %d stale snapshot rows were dropped in favour of CDC", conn, g.load.Dropped)
		g.close(c)
	}
	ts := max(g.safe.TS, b.Safe.TS)
	if b.Safe.Compare(g.safe) > 0 { // parallel senders deliver an older one later
		g.safe = b.Safe
	}
	g.safe.TS = ts
	b.Safe, c.safe = g.safe, g.safe
}

// follow opens and closes the guard as loads come and go.
func (g *guards) follow(conn string, b *Batch, c *guardChange) {
	var begun []string
	defer func() {
		if g.load.first == nil {
			return
		}
		for _, name := range begun {
			g.reloadIn[name] = g.load.first.id
		}
	}()
	for name, t := range b.Reload {
		if epoch, again := g.reloading[name]; again && t.epoch <= epoch {
			continue // after a restart of the reader: the keys noted since the first time still count
		}
		if g.load.Open {
			c.touched = append(c.touched, g.load.forget(name))
		}
		g.reloading[name] = t.epoch
		begun = append(begun, name)
	}
	switch {
	case (b.SnapshotBegin || b.Snapshot) && !g.load.Open: // a table was added, or the source is loaded again
		dropped := g.load.Dropped
		g.load = NewSnapshotGuard()
		g.load.Dropped, c.forget = dropped, true
		g.load.first.mixed = maps.Clone(g.outside)
		c.load, c.since = loadWaiting, g.load.Since
	case b.SnapshotBegin && !g.load.Rows: // sent again: the keys noted since the first time still count
		g.load.Since = time.Now()
		c.load, c.since = loadWaiting, g.load.Since
	case g.load.Open && !g.load.Rows && !b.Snapshot && time.Since(g.load.Since) > loadWait:
		g.close(c)
		return
	}
	if b.Snapshot && !g.load.Rows {
		g.load.Rows = true
		c.load, c.since = loadRunning, g.load.Since
		if g.incomplete {
			g.incomplete = false
			g.alerts.raise("sink_guard_lost", "warning", "Loaded rows may have replaced newer changes",
				"A first load is running, but the lake writer's record of the rows changed since it began is incomplete: Redis lost it, or the writer was updated during the load. When the load has finished, load these tables again.", 1)
		}
	}
}

func (g *guards) close(c *guardChange) {
	g.load.Close()
	c.load, c.forget, c.touched = loadDone, true, nil
}

// store adds the change to the transaction that acknowledges the batch.
func (c *guardChange) store(ctx context.Context, p redis.Pipeliner, conn string) {
	state, touched := guardKeys(conn)
	var set []any
	for name, at := range c.truncated {
		set = append(set, "truncated:"+name, at.String())
	}
	if c.load != "" {
		set = append(set, "load", c.load, "since", c.since.Unix())
	}
	if c.safe.Pos != (Pos{}) {
		set = append(set, "safe", c.safe.String())
	}
	if c.forget {
		p.Del(ctx, touched)
		set = append(set, "pieces", 0)
	}
	if len(set) > 0 {
		p.HSet(ctx, state, set...)
	}
	for _, piece := range c.touched {
		p.RPush(ctx, touched, piece)
	}
	if n := len(c.touched); n > 0 {
		p.HIncrBy(ctx, state, "pieces", int64(n))
	}
}

// loadGuards brings the guards back to where the last acknowledged batch left them. It does not give up: writing
// without them is what they exist to prevent. Call it once no other sink holds entries of the stream.
func loadGuards(ctx context.Context, s *stream, snapshot bool) *guards {
	for wait := time.Second; ; wait = min(2*wait, 30*time.Second) {
		g, err := s.loadGuards(ctx, snapshot)
		if err == nil {
			return g
		}
		s.stats.RecordError(err)
		log.Printf("conn %s: read the stored guards: %v -- retrying in %v", s.conn, err, wait)
		time.Sleep(wait)
	}
}

func (s *stream) loadGuards(ctx context.Context, snapshot bool) (*guards, error) {
	stateKey, touchedKey := guardKeys(s.conn)
	saved, err := s.rdb.HGetAll(ctx, stateKey).Result()
	if err != nil {
		return nil, err
	}
	g := &guards{load: &SnapshotGuard{touched: map[string]*touchedKeys{}}, truncations: Truncations{}, alerts: s.alerts,
		reloads: restoreReloads(saved), reloading: map[string]uint64{}, reloadIn: map[string]*loadID{}, outside: map[string]bool{}}
	for name, t := range g.reloads.tables {
		g.reloading[name] = t.epoch
	}
	for field, v := range saved {
		if name, ok := strings.CutPrefix(field, "truncated:"); ok {
			if g.truncations[name], err = parseMark(v); err != nil {
				return nil, fmt.Errorf("%s of %s: %w", field, stateKey, err)
			}
		}
	}
	if v := saved["safe"]; v != "" {
		if g.safe, err = parseMark(v); err != nil {
			return nil, fmt.Errorf("safe of %s: %w", stateKey, err)
		}
	}
	if v := saved["cut"]; v != "" {
		if g.cut, err = parseMark(v); err != nil {
			return nil, fmt.Errorf("cut of %s: %w", stateKey, err)
		}
	}
	if g.later, err = s.loadLater(ctx, saved); err != nil {
		return nil, err
	}
	history, err := s.hasHistory(ctx)
	if err != nil {
		return nil, err
	}
	if len(saved) == 0 && history {
		s.alerts.raise("sink_guard_lost", "info", "The lake writer starts without its record of truncates and loads",
			"This is expected once, after the update that introduced the record. At any other time Redis has lost data: check that its maxmemory-policy is noeviction.", 1)
	}
	// The control plane sends replay requests through this stream.
	if err = s.rdb.HSet(ctx, stateKey, "stream", s.key).Err(); err != nil {
		return nil, err
	}
	switch saved["load"] {
	case loadDone:
		return g, nil
	case loadWaiting, loadRunning:
		since, _ := strconv.ParseInt(saved["since"], 10, 64)
		g.load = NewSnapshotGuard()
		g.load.Since, g.load.Rows, g.load.first = time.Unix(since, 0), saved["load"] == loadRunning, nil
		return g, s.restoreTouched(ctx, g, touchedKey, saved["pieces"])
	}
	if !snapshot {
		return g, nil // snapshot_begin or the first loaded row opens the guard
	}
	// Nothing is known yet. Assume that a load is about to begin, and store that before any entry is read.
	g.load = NewSnapshotGuard()
	g.incomplete = history
	return g, s.rdb.HSet(ctx, stateKey, "load", loadWaiting, "since", g.load.Since.Unix(), "pieces", 0).Err()
}

func (s *stream) restoreTouched(ctx context.Context, g *guards, key, want string) error {
	complete, err := s.pieces(ctx, key, want, g.load.restore)
	if err != nil {
		return err
	}
	if !complete {
		g.incomplete = true
		g.load.Rows, g.load.Since = false, time.Now() // so the next loaded row reports it
	}
	keys := 0
	for _, t := range g.load.touched {
		keys += len(t.keys)
	}
	log.Printf("conn %s: a first load is open since %s: %d changed keys restored", s.conn, g.load.Since.UTC().Format(time.RFC3339), keys)
	return nil
}

// pieces reads a stored list and reports whether all of it was there and could be read.
func (s *stream) pieces(ctx context.Context, key, want string, restore func(string) bool) (complete bool, err error) {
	const page = 20 // a piece holds up to one batch of keys
	complete = true
	found := int64(0)
	for {
		list, err := s.rdb.LRange(ctx, key, found, found+page-1).Result()
		if err != nil {
			return false, err
		}
		for _, piece := range list {
			complete = restore(piece) && complete
		}
		if found += int64(len(list)); len(list) < page {
			break
		}
	}
	n, _ := strconv.ParseInt(want, 10, 64)
	return complete && found == n, nil
}

// hasHistory reports whether the group has read entries before.
func (s *stream) hasHistory(ctx context.Context) (bool, error) {
	groups, err := s.rdb.XInfoGroups(ctx, s.key).Result()
	if err != nil {
		return false, err
	}
	for _, g := range groups {
		if g.Name == s.group {
			return g.LastDeliveredID != "0-0", nil
		}
	}
	return false, nil
}

// String writes a mark as five numbers; parseMark reads them.
func (m Mark) String() string {
	return fmt.Sprintf("%d %d %d %d %d", m.Epoch, m.Pos[0], m.Pos[1], m.Pos[2], m.TS)
}

func parseMark(s string) (m Mark, err error) {
	_, err = fmt.Sscan(s, &m.Epoch, &m.Pos[0], &m.Pos[1], &m.Pos[2], &m.TS)
	return m, err
}
