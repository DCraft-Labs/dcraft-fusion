package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/table"
	"github.com/redis/go-redis/v9"
)

// allAtOnce adds the commit for several tables to a catalog without one. It refuses some of them, as when another writer
// was faster.
type allAtOnce struct {
	catalog.Catalog
	refuse func() error
	steps  int
}

func (c *allAtOnce) CommitTransaction(ctx context.Context, commits []table.TableCommit) error {
	if c.refuse != nil {
		if err := c.refuse(); err != nil {
			return err
		}
	}
	for _, one := range commits { // the checks first: all or nothing
		t, err := c.LoadTable(ctx, one.Identifier)
		if err != nil {
			return err
		}
		for _, r := range one.Requirements {
			if err := r.Validate(t.Metadata()); err != nil {
				return fmt.Errorf("%w: %w", table.ErrCommitFailed, err)
			}
		}
	}
	for _, one := range commits {
		if _, _, err := c.CommitTable(ctx, one.Identifier, one.Requirements, one.Updates); err != nil {
			return err
		}
	}
	c.steps++
	return nil
}

type bankChange struct {
	table string
	key   int
	val   string // "" deletes
	pos   Pos
}

func bankMessage(t *testing.T, name string, safe Pos, changes []bankChange) string {
	t.Helper()
	var events []map[string]any
	for _, c := range changes {
		e := map[string]any{"op": "UPDATE", "pk": map[string]any{"id": c.key}, "pos": c.pos, "ts": 1000 * c.pos[0]}
		if c.val == "" {
			e["op"] = "DELETE"
		} else {
			e["after"] = map[string]any{"id": c.key, "val": c.val}
		}
		events = append(events, e)
	}
	raw, err := json.Marshal(map[string]any{"format": 2, "type": "cdc_transform", "dest_schema": "s", "dest_table": name,
		"primary_keys": []string{"id"}, "epoch": 1, "safe_pos": safe, "events": events})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// bank is a source whose every transaction changes the same key in several tables to the same value.
type bank struct {
	r      *rand.Rand
	states map[uint64]map[string]string // rows of every table after each transaction
	rows   map[string]string
	at     uint64
}

var bankTables = []string{"a", "b", "c"}

func (b *bank) transaction(rows int) (out []bankChange) {
	b.at++
	for i, k := range b.r.Perm(40)[:rows] {
		val := fmt.Sprint("v", b.at)
		if _, there := b.rows[fmt.Sprint(k)]; there && b.r.IntN(4) == 0 {
			val = ""
			delete(b.rows, fmt.Sprint(k))
		} else {
			b.rows[fmt.Sprint(k)] = val
		}
		for n, name := range bankTables {
			out = append(out, bankChange{name, k, val, Pos{b.at, uint64(i*len(bankTables) + n + 1), 0}})
		}
	}
	b.states[b.at] = maps.Clone(b.rows)
	return out
}

// messages sends changes the way a source worker does: by table, in pieces that do not care about transactions.
func (b *bank) messages(t *testing.T, transactions int) (out []string) {
	safe := Pos{b.at, 1 << 31, 0}
	waiting := map[string][]bankChange{}
	flush := func() {
		for _, name := range bankTables {
			if len(waiting[name]) > 0 {
				out = append(out, bankMessage(t, name, safe, waiting[name]))
			}
		}
		clear(waiting)
	}
	for range transactions {
		for _, c := range b.transaction(1 + b.r.IntN(5)) {
			waiting[c.table] = append(waiting[c.table], c)
			if b.r.IntN(12) == 0 {
				flush() // in the middle of the transaction
			}
		}
		if b.r.IntN(2) == 0 {
			flush()
			safe = Pos{b.at, 1 << 31, 0}
		}
	}
	flush()
	return out
}

type bankRun struct {
	*sinkRun
	cat     *allAtOnce
	unacked []redis.XMessage
	shown   int
	seen    uint64 // the newest transaction the lake showed
}

func newBankRun(t *testing.T, version int) *bankRun {
	r := &bankRun{sinkRun: newSinkRun(t, version)}
	r.cat = &allAtOnce{Catalog: r.w.cat}
	r.w.cat, r.w.settings.OneStep = r.cat, true
	r.restart()
	return r
}

func (r *bankRun) restart() {
	r.sinkRun.restart()
	r.g.cut, _ = parseMark(r.redis.hash["cut"])
	r.g.later = newLaterChanges(r.s.alerts)
	r.s.held = newTogether(r.g, r.s.alerts)
}

// deliver reads messages, a few per batch, and writes what is ready. It stops before the acknowledgement when crash is set.
func (r *bankRun) deliver(msgs []redis.XMessage, perBatch int, crash bool) {
	r.t.Helper()
	ctx := context.Background()
	for len(msgs) > 0 {
		b := newBatch()
		for len(msgs) > 0 && len(b.IDs) < perBatch {
			if err := b.Add(msgs[0].ID, msgs[0].Values["task"].(string)); err != nil {
				r.t.Fatal(err)
			}
			msgs = msgs[1:]
		}
		var step []*job
		for _, b := range r.s.held.next([]*Batch{b}, r.w.inOneStep(), false) {
			r.w.useHistory(b)
			r.g.filter("c", b)
			j := &job{Batch: b}
			if err := prepareJob(ctx, r.w, j, time.Minute, nil); err != nil {
				r.t.Fatal(err)
			}
			if step = append(step, j); b.More {
				continue
			}
			if err := commitStep(ctx, r.w, r.s, r.g.reloads, step, time.Minute); err != nil {
				r.t.Fatal(err)
			}
			for _, j := range step {
				if !crash {
					r.s.finish(ctx, j.Batch, &laterChange{}, r.g.reloads, func() []deadLetter { return nil })
					r.acknowledge(j.IDs)
				}
			}
			step = nil
		}
		if step != nil {
			r.t.Fatal("a step without an end")
		}
	}
}

func (r *bankRun) acknowledge(ids []string) {
	for _, id := range ids {
		if len(r.unacked) == 0 || r.unacked[0].ID != id {
			r.t.Fatalf("%s is acknowledged before an older message", id)
		}
		r.unacked = r.unacked[1:]
	}
}

func (r *bankRun) shows(b *bank) {
	r.t.Helper()
	if r.shown == r.cat.steps {
		return // nothing new since
	}
	r.shown = r.cat.steps
	var first map[string]string
	for i, name := range bankTables {
		rows := contentsOfTable(r.t, r.w, name)
		if i == 0 {
			first = rows
		} else if !maps.Equal(rows, first) {
			r.t.Fatalf("table %s does not agree with the others:\n%v\n%v", name, rows, first)
		}
	}
	for at := r.seen; at <= b.at; at++ {
		if maps.Equal(b.states[at], first) {
			r.seen = at
			return
		}
	}
	r.t.Fatalf("the lake shows no state of the source after transaction %d: %v", r.seen, first)
}

func contentsOfTable(t *testing.T, w *Writer, name string) map[string]string {
	t.Helper()
	tbl, err := w.cat.LoadTable(context.Background(), table.Identifier{"s", name})
	if errors.Is(err, catalog.ErrNoSuchTable) || errors.Is(err, catalog.ErrNoSuchNamespace) {
		return map[string]string{}
	}
	if err != nil {
		t.Fatal(err)
	}
	return rowsOf(t, tbl)
}

// Every state the lake shows is one the source had between two transactions, and it never goes back.
func TestOneStepShowsWholeTransactions(t *testing.T) {
	for _, version := range []int{2, 3} {
		for seed := range uint64(3) {
			rnd := rand.New(rand.NewPCG(seed, uint64(version)))
			b := &bank{r: rnd, rows: map[string]string{}, states: map[uint64]map[string]string{0: {}}}
			r := newBankRun(t, version)
			r.cat.refuse = func() error {
				if rnd.IntN(4) == 0 {
					return table.ErrCommitFailed
				}
				return nil
			}
			id := 0
			for round := range 6 {
				var fresh []redis.XMessage
				for _, raw := range b.messages(t, 3) {
					id++
					fresh = append(fresh, redis.XMessage{ID: fmt.Sprintf("%d-0", 1000+id), Values: map[string]any{"task": raw}})
				}
				r.unacked = append(r.unacked, fresh...)
				crash := rnd.IntN(3) == 0
				for _, m := range fresh {
					r.deliver([]redis.XMessage{m}, 1, crash)
					r.shows(b)
				}
				if crash {
					r.restart()
					for _, m := range append([]redis.XMessage{}, r.unacked...) {
						r.deliver([]redis.XMessage{m}, 1, false)
						r.shows(b)
					}
				}
				if round == 5 { // the source has nothing more to say
					last := fmt.Sprintf(`{"format":2,"type":"heartbeat","epoch":1,"safe_pos":[%d,%d,0]}`, b.at, 1<<31)
					m := redis.XMessage{ID: "9999-0", Values: map[string]any{"task": last}}
					r.unacked = append(r.unacked, m)
					r.deliver([]redis.XMessage{m}, 1, false)
					r.shows(b)
				}
			}
			if r.seen != b.at || len(r.unacked) > 0 || r.cat.steps < 4 {
				t.Fatalf("v%d seed %d: at transaction %d of %d after %d steps, %d messages left", version, seed, r.seen, b.at, r.cat.steps, len(r.unacked))
			}
			if len(r.s.alerts.open) > 0 {
				t.Fatalf("alerts: %v", r.s.alerts.open)
			}
		}
	}
}
