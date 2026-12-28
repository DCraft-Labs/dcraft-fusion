package connect

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/keys"
)

type contractEvent = contract.Event

// Writer brings the changes of every connection with a destination of this package to it. Run
// one of them: the order of the changes of a connection depends on it.
type Writer struct {
	CP    *cp.Client
	Redis *redis.Client
	Every time.Duration // how often to look for new connections
	Batch int           // rows per batch
	Wait  time.Duration // how long to collect them
	Key   []byte        // PERSON_HASH_KEY
	Look  time.Duration // how often to look for changed settings; a minute when it is 0
}

const (
	group    = "connect-writers"
	consumer = "connect" // one name, so that a restart gets back what it did not finish
)

func (w *Writer) Run(ctx context.Context) {
	type writing struct {
		stop context.CancelFunc
		done chan struct{}
	}
	running := map[string]writing{}
	for ctx.Err() == nil {
		conns, err := w.Redis.SMembers(ctx, activeSet()).Result()
		if err != nil {
			slog.Error("Redis cannot be reached", "err", err)
		}
		for _, conn := range conns {
			if _, ok := running[conn]; ok {
				continue
			}
			dctx, stop := context.WithCancel(ctx)
			one := writing{stop: stop, done: make(chan struct{})}
			running[conn] = one
			go func() {
				defer close(one.done)
				(&delivery{w: w, conn: conn, log: slog.With("connection", conn)}).keep(dctx)
			}()
		}
		for conn, one := range running {
			if err == nil && !slices.Contains(conns, conn) { // it was removed, see capture_streams.py
				one.stop()
				select {
				case <-one.done:
					delete(running, conn)
				default: // still ending: look again next time, so that two never run at once
				}
			}
		}
		pause(ctx, w.Every)
	}
	for _, one := range running {
		one.stop()
		<-one.done
	}
}

// delivery writes one connection.
type delivery struct {
	w       *Writer
	conn    string
	log     *slog.Logger
	dest    Destination
	targets map[string]*table
	schemas map[int64][]Column
	guard   *guard
	people  *erasedPeople
	keys    *keys.Keys            // for encrypted columns, see sealing.go
	reloads map[string]*reloading // by destination table, in lower case
	turn    int                   // see alone.go
	letters bool                  // something may be set aside, see letters.go
	tokens  tokenKey              // for the mask token
	last    map[string]kept       // the rows that are being written, by key

	contracts *contractList
	found     checked // see contracts.go
	counts    counting
}

func (d *delivery) key() string { return streamPrefix() + d.conn }

func (d *delivery) keep(ctx context.Context) {
	wait, told := 2*time.Second, false
	d.contracts = newContracts(d)
	go d.contracts.follow(ctx)
	for ctx.Err() == nil {
		err := d.run(ctx, func() {
			wait = 2 * time.Second
			if told {
				told = false
				d.log.Info("writing again")
			}
		})
		if d.dest != nil {
			_ = d.dest.Close()
			d.dest = nil
		}
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errChanged) {
			continue
		}
		if errors.Is(err, errRemoved) { // nobody has to act: the control plane drops its stream soon
			d.log.Warn("not written", "err", err)
			pause(ctx, 2*time.Minute)
			continue
		}
		d.log.Error("writing stopped", "err", err, "again_in", wait)
		if isFatal(err) || wait >= 16*time.Second {
			told = true
			d.alert(ctx, "connect_write_failed", "critical", "Changes cannot be written to the destination", cut(err.Error(), 1500), 1)
		}
		pause(ctx, wait)
		if wait = min(wait*2, 2*time.Minute); isFatal(err) {
			wait = 2 * time.Minute
		}
	}
}

var errRemoved = errors.New("the connection was removed, or its destination has no settings")

func (d *delivery) run(ctx context.Context, worked func()) error {
	in, err := d.settings(ctx)
	if err != nil {
		return err
	}
	if err := d.w.Redis.XGroupCreateMkStream(ctx, d.key(), group, "0").Err(); err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
		return fmt.Errorf("Redis: %w", err)
	}
	if d.dest, err = openDestination(ctx, in.Kind, in.Settings); err != nil {
		return err
	}
	if d.contracts == nil {
		d.contracts = newContracts(d)
	}
	if err := d.contracts.first(ctx); err != nil {
		return err
	}
	d.targets, d.schemas = map[string]*table{}, map[int64][]Column{}
	d.guard = newGuard(d.w.Redis, d.conn)
	d.people = &erasedPeople{cp: d.w.CP, conn: d.conn, key: d.w.Key}
	d.keys = newKeys(d.w.CP, d.conn)
	d.turn = laneOf(d.conn).now()
	if err := d.loadReloads(ctx); err != nil {
		return err
	}
	n, err := d.w.Redis.Exists(ctx, d.deadKey()).Result()
	if err != nil {
		return fmt.Errorf("Redis: %w", err)
	}
	d.letters, d.counts.aside = n > 0, 0
	from := "0" // first what an earlier run read but did not finish
	asked, side := time.Now(), chores{}
	var held, next []entry // held: a data contract says that they have to wait. next: read while the last batch was written
	for ctx.Err() == nil {
		batch := held
		if batch == nil {
			batch, next = next, nil
		}
		if batch == nil {
			if batch, err = d.take(ctx, &from); err != nil {
				return err
			}
		}
		if held, err = d.check(ctx, batch); err != nil {
			return err
		}
		if held == nil && len(batch) > 0 {
			next, err = d.meanwhile(ctx, &from, func() error {
				if err := d.alone(ctx, func() error { return d.write(ctx, batch) }); err != nil {
					return err
				}
				d.contracts.count(d.found.all)
				worked()
				return nil
			})
			if err != nil {
				return err
			}
		}
		if err := side.do(ctx, d, len(batch) == 0); err != nil {
			return err
		}
		d.people.look(ctx)
		if time.Since(asked) < d.w.lookAgain() {
			continue
		}
		asked = time.Now()
		if now, err := d.settings(ctx); errors.Is(err, errRemoved) || err == nil && !reflect.DeepEqual(now, in) {
			return errChanged
		} // when nobody answers, the present settings stay
	}
	return ctx.Err()
}

// alone changes the tables while nobody else does.
func (d *delivery) alone(ctx context.Context, do func() error) error {
	lane := laneOf(d.conn)
	if err := lane.enter(ctx); err != nil {
		return err
	}
	defer lane.leave()
	if lane.now() != d.turn {
		return errChanged
	}
	return do()
}

// write applies the entries in order and acknowledges them.
func (d *delivery) write(ctx context.Context, batch []entry) error {
	lost, done, open := 0, 0, map[string][]entry{} // open: rows per table that were not written yet
	flush := func() error {
		for _, es := range open {
			if err := d.apply(ctx, es); err != nil {
				return err
			}
		}
		clear(open)
		return nil
	}
	// finish acknowledges the entries before this place.
	finish := func(end int) error {
		if lost > 0 {
			d.alert(ctx, "connect_entries_lost", "critical", "Changes were removed before they were written",
				"Messages were deleted from the Redis stream before the connector service finished them, usually because the stream has a length limit. Load the tables of this connection again.", lost)
			lost = 0
		}
		if end == done {
			return nil
		}
		ids, changes := make([]string, 0, end-done), 0
		for _, e := range batch[done:end] {
			ids = append(ids, e.id)
			if e.err == nil {
				changes += len(e.msg.Events)
			}
		}
		if err := d.acknowledge(ctx, ids, int64(changes)); err != nil {
			return fmt.Errorf("Redis: %w", err)
		}
		done = end
		return nil
	}
	for i, e := range batch {
		if e.lost {
			lost++
			if err := d.keepRows(ctx, "", lostMessages); err != nil {
				return err
			}
			continue
		}
		if e.err != nil {
			if err := d.letter(ctx, e.id, e.raw, "", nil, e.err); err != nil {
				return err
			}
			continue
		}
		name := e.msg.DestSchema + "." + e.msg.DestTable
		if e.msg.Type == contract.TypeRows {
			if es := open[name]; len(es) > 0 && (es[0].msg.SchemaID != e.msg.SchemaID || !sameSteps(es[0].msg.TransformSteps, e.msg.TransformSteps)) {
				if err := flush(); err != nil {
					return err
				}
			}
			open[name] = append(open[name], e)
			continue
		}
		if err := flush(); err != nil {
			return err
		}
		// No row may come again after the guard was emptied or a reload began: it would replace a newer
		// change, or look as if the reload had brought it.
		if err := finish(i); err != nil {
			return err
		}
		if err := d.control(ctx, e); err != nil {
			return err
		}
	}
	if err := flush(); err != nil {
		return err
	}
	if err := finish(len(batch)); err != nil {
		return err
	}
	trim(ctx, d.w.Redis, d.key())
	return nil
}

// guardName names a table for the guard. The source's name is part of it, because two tables can be
// copied into one.
func guardName(m contract.Message) string {
	return strings.Join([]string{m.DestSchema, m.DestTable, m.SourceSchema, m.SourceTable}, "\x1f")
}

func (d *delivery) control(ctx context.Context, e entry) error {
	m := e.msg
	switch m.Type {
	case contract.TypeSnapshotBegin:
		return d.begin(ctx, e.id, m)
	case contract.TypeSnapshotComplete:
		return d.end(ctx, e.id, m)
	case contract.TypeTruncate:
		return d.truncate(ctx, e)
	case contract.TypeReplay:
		return d.replay(ctx, e)
	case contract.TypeSchemaChange, contract.TypeHeartbeat: // the next rows bring their schema_id
	default:
		return Fatal(fmt.Errorf("a message of the unknown type %q; this writer is older than the worker that sent it", m.Type))
	}
	return nil
}

// target returns the table the message belongs to, created and with all its columns.
func (d *delivery) target(ctx context.Context, e entry) (*table, error) {
	m := e.msg
	cols, err := d.columns(ctx, m.SchemaID)
	if err != nil {
		return nil, err
	}
	name := m.DestSchema + "." + m.DestTable
	t := d.targets[name]
	next := &table{Target: &Target{Schema: m.DestSchema, Name: m.DestTable, Keys: m.PrimaryKeys}, steps: m.TransformSteps}
	if next.seal, err = d.people.plan(ctx, next.ref()); err != nil {
		return nil, err
	}
	changed := t == nil || !sameSteps(t.steps, m.TransformSteps) || !samePlan(t.seal, next.seal)
	if t != nil {
		next.Columns = slices.Clone(t.Columns)
	}
	for _, c := range append(slices.Clone(cols), Column{Name: Misfits, Type: String, Nullable: true}) {
		if !slices.ContainsFunc(next.Columns, func(o Column) bool { return o.Name == c.Name }) {
			next.Columns, changed = append(next.Columns, c), true
		}
	}
	if !changed {
		t.out.Mark = d.markOf(e)
		return t, nil
	}
	if len(next.Keys) == 0 {
		return nil, Fatal(fmt.Errorf("%s has no key columns", next.ref()))
	}
	if err := next.compile(t); err != nil {
		return nil, Fatal(fmt.Errorf("%s: %w", next.ref(), err))
	}
	if err := d.dest.Prepare(ctx, next.out); err != nil {
		return nil, fmt.Errorf("preparing %s: %w", next.ref(), err)
	}
	next.out.Mark = d.markOf(e)
	d.targets[name] = next
	return next, nil
}

func (d *delivery) columns(ctx context.Context, id int64) ([]Column, error) {
	if cols, ok := d.schemas[id]; ok {
		return cols, nil
	}
	var out struct {
		Columns []Column `json:"columns"`
	}
	if _, err := d.w.CP.Do(ctx, http.MethodGet, "/table-schemas/"+strconv.FormatInt(id, 10), nil, nil, &out); err != nil {
		return nil, err
	}
	d.schemas[id] = out.Columns
	return out.Columns, nil
}
