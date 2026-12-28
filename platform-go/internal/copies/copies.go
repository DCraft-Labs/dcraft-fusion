// Package copies removes people from the copies of a table outside the lake (#3): PostgreSQL,
// warehouses and vector stores. It runs inside the connect service, because only there it can make
// sure that nothing else writes the same tables meanwhile.
//
// An erase_copy job removes the rows. A verify_copy job then reads the values that are left and
// counts how many of them are the person: a different query than the one that deleted.
package copies

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/erase"
	"dcraft/platform/internal/keys"
	"dcraft/platform/internal/outside"
	"dcraft/platform/internal/worker"
)

const (
	JobErase  = "erase_copy"
	JobVerify = "verify_copy"

	valuesAtOnce = 500 // in one delete
)

// place is one table in one destination, as the control plane describes it.
type place struct {
	Kind        string            `json:"kind"`
	Settings    connect.Settings  `json:"settings"`
	Schema      string            `json:"schema"`
	Table       string            `json:"table"`
	Keys        []string          `json:"keys"`
	Columns     []connect.Column  `json:"columns"` // as they arrive; empty when nothing was ever loaded
	Steps       []json.RawMessage `json:"steps"`
	Sealed      *keys.Plan        `json:"sealed"`      // columns that are stored encrypted
	Connections []string          `json:"connections"` // all that write to it
}

// copyOf is what a destination must be able to do.
type copyOf interface {
	connect.Eraser
	Close() error
}

type runner struct {
	cp   *cp.Client
	open func(ctx context.Context, p *place) (copyOf, error)
}

// Register adds the handlers of the jobs. The worker must run in the process that writes.
func Register(w *worker.Worker) {
	r := &runner{cp: w.CP, open: open}
	w.Handle(JobErase, r.guarded(r.erase))
	w.Handle(JobVerify, r.guarded(r.verify))
}

// Run does the jobs until ctx ends. A job under way is told to stop and given back, so that it starts
// again later; Run returns when that has happened.
func Run(ctx context.Context, c *cp.Client) {
	host, _ := os.Hostname()
	w := &worker.Worker{CP: c, Name: "connect-" + host, Lease: 2 * time.Minute, Idle: 5 * time.Second, Parallel: 2}
	Register(w)
	var also sync.WaitGroup
	also.Go(func() { outside.Run(ctx, c) }) // apart, because reading a whole topic or a large table takes long
	_ = w.Run(ctx)                          // it ends only with ctx
	also.Wait()
}

func open(ctx context.Context, p *place) (copyOf, error) {
	if p.Kind == "postgres" || p.Kind == "postgresql" {
		return openPostgres(ctx, p)
	}
	d, err := connect.OpenAs(ctx, p.Kind, p.Settings)
	if err != nil {
		return nil, err
	}
	if c, ok := d.(copyOf); ok {
		return c, nil
	}
	_ = d.Close()
	return nil, worker.Permanent(fmt.Errorf("a person cannot be erased from a destination of the type %s", p.Kind))
}

type task struct {
	job    *contract.Job
	who    erase.Person
	place  *place
	table  *connect.Target
	column connect.Column // the person's
	found  []string       // how people are written here, where only the stored values can tell
}

// result must not name the person.
type result struct {
	RowsRemoved int64      `json:"rows_removed"`
	NeverLoaded bool       `json:"never_loaded,omitempty"`
	Kind        string     `json:"kind"`
	Found       *int64     `json:"found,omitempty"`
	ValuesRead  int64      `json:"values_read,omitempty"`
	Method      string     `json:"method,omitempty"`
	CheckedAt   *time.Time `json:"checked_at,omitempty"`
	Notes       []string   `json:"notes,omitempty"`
}

func (r *runner) guarded(run func(context.Context, *task) (*result, error)) worker.Handler {
	return func(ctx context.Context, job *contract.Job) (out any, err error) {
		var who erase.Person
		defer func() {
			if v := recover(); v != nil {
				out, err = nil, fmt.Errorf("panic: %v\n%s", v, debug.Stack())
			}
			if err != nil {
				if connect.IsFatal(err) {
					err = worker.Permanent(err)
				}
				err = who.Hide(err)
			}
		}()
		if job.TableRef == nil {
			return nil, worker.Permanent(errors.New("the job names no table"))
		}
		if who, err = erase.FetchPerson(ctx, r.cp, job); err != nil {
			return nil, err
		}
		t := &task{job: job, who: who, place: &place{}}
		code, err := r.cp.Do(ctx, http.MethodGet, fmt.Sprintf("/privacy/jobs/%s/copy?attempt=%d", job.ID, job.Attempt), nil, nil, t.place)
		if err != nil {
			if code >= 400 && code < 500 {
				err = worker.Permanent(err)
			}
			return nil, err
		}
		if len(t.place.Columns) == 0 {
			// No column list was ever registered, so no row was ever sent there.
			none := int64(0)
			return &result{NeverLoaded: true, Kind: t.place.Kind, Found: &none}, nil
		}
		if t.table, err = connect.Shape(t.place.Schema, t.place.Table, t.place.Keys, t.place.Columns, t.place.Steps, t.place.Sealed); err != nil {
			return nil, worker.Permanent(err)
		}
		at := slices.IndexFunc(t.table.Columns, func(c connect.Column) bool { return same(c.Name, who.Column()) })
		if at < 0 {
			return nil, worker.Permanent(fmt.Errorf("the table has no column %q, so nobody can be found by it", who.Column()))
		}
		if t.column = t.table.Columns[at]; connect.IsNumber(t.column.Type) {
			if err := who.CheckNumbers(); err != nil {
				return nil, err
			}
		}
		res, err := run(ctx, t)
		if err != nil {
			return nil, t.hide(err)
		}
		res.Kind = t.place.Kind
		return res, nil
	}
}

// alone opens the destination and runs do while no writer of this table works.
func (r *runner) alone(ctx context.Context, t *task, do func(ctx context.Context, c copyOf) error) error {
	return connect.Alone(ctx, t.place.Connections, func(ctx context.Context) (err error) {
		c, err := r.open(ctx, t.place)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, c.Close()) }()
		if d, ok := c.(interface {
			Prepare(context.Context, *connect.Target) error
		}); ok && t.who.ColumnMayBeMissing() {
			if err := d.Prepare(ctx, t.table); err != nil { // adds the column, as the writer will with its next row
				return err
			}
		}
		return do(ctx, c)
	})
}

func (r *runner) remove(ctx context.Context, t *task) (rows int64, notes []string, err error) {
	err = r.alone(ctx, t, func(ctx context.Context, c copyOf) error {
		// We may have waited for the writer. A legal hold can have been placed since.
		now, err := erase.FetchPerson(ctx, r.cp, t.job)
		if err != nil {
			return err
		}
		if !now.Same(t.who) {
			return errors.New("the job is no longer about the same people, so it starts again")
		}
		values, err := t.values(ctx, c)
		if err != nil {
			return err
		}
		for part := range slices.Chunk(values, valuesAtOnce) {
			n, err := c.Erase(ctx, t.table, t.who.Column(), part)
			rows += n
			if n > 0 { // also when it failed half way: these rows are gone
				for _, id := range t.who.Requests() { // one; only jobs of the lake are shared
					err = errors.Join(err, erase.Record(ctx, r.cp, t.job, id, "rows_removed", map[string]any{"rows": n, "kind": t.place.Kind}))
				}
			}
			if err != nil {
				return err
			}
		}
		if n, ok := c.(interface{ Notes() []string }); ok {
			notes = n.Notes()
		}
		return nil
	})
	return rows, notes, err
}

func (r *runner) erase(ctx context.Context, t *task) (*result, error) {
	rows, notes, err := r.remove(ctx, t)
	if err != nil {
		return nil, err
	}
	return &result{RowsRemoved: rows, Notes: notes}, nil
}

func (r *runner) verify(ctx context.Context, t *task) (*result, error) {
	var found, read int64
	listed := false
	err := r.alone(ctx, t, func(ctx context.Context, c copyOf) error {
		l, ok := c.(connect.Lister)
		if !ok {
			return nil
		}
		listed = true
		err := l.Values(ctx, t.table, t.who.Column(), func(v string) error {
			read++
			if t.isPerson(v) {
				found++
			}
			return nil
		})
		if read == 0 && connect.IsFatal(err) {
			// This column cannot be listed, for example because a vector store keeps only a hash of it.
			// If something else is wrong, the second erasure below says so.
			listed, err = false, nil
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	method := "every value left in the person column was read and compared"
	if !listed {
		method = "the erasure was run a second time and had to find nothing"
		if found, _, err = r.remove(ctx, t); err != nil {
			return nil, err
		}
	}
	at := time.Now().UTC()
	return &result{Found: &found, ValuesRead: read, Method: method, CheckedAt: &at}, nil
}

// values are the texts to erase by. The destination compares the text of a column, which tells little about bytes and
// numbers with a fraction, and nothing about people of whom only the hash is left: then the stored values are read first.
func (t *task) values(ctx context.Context, c copyOf) ([]string, error) {
	values := t.who.Values()
	if t.column.Type == connect.Decimal && t.column.Scale != nil {
		for _, v := range t.who.Values() { // 7 may stand there as 7.00, for a destination that cannot list its values
			whole, part, _ := strings.Cut(v, ".")
			if n := *t.column.Scale - len(part); n > 0 {
				values = append(values, whole+"."+part+strings.Repeat("0", n))
			}
		}
	}
	if !t.who.OnlyHashes() && !slices.Contains([]string{connect.Binary, connect.Decimal, connect.Float, connect.Double}, t.column.Type) {
		return values, nil
	}
	l, ok := c.(connect.Lister)
	if !ok {
		if !t.who.OnlyHashes() {
			return values, nil
		}
		return nil, worker.Permanent(fmt.Errorf("people who were erased before cannot be found again in a destination of the type %s, because it cannot list "+
			"the values of a column. Load this table again instead", t.place.Kind))
	}
	read := false
	err := l.Values(ctx, t.table, t.who.Column(), func(v string) error {
		read = true
		if t.isPerson(v) {
			t.found = append(t.found, v)
		}
		return nil
	})
	if err != nil && (read || t.who.OnlyHashes() || !connect.IsFatal(err)) {
		return nil, err
	}
	slices.Sort(t.found)
	return append(values, slices.Compact(t.found)...), nil
}

// isPerson compares a stored value, given as text, with the people of the job.
func (t *task) isPerson(stored string) bool {
	if t.column.Type != connect.Binary {
		return t.who.Is(connect.PersonTexts(t.column.Type, stored))
	}
	return slices.ContainsFunc(bytesOf(stored), func(b []byte) bool { return t.who.Is(connect.PersonTexts(connect.Binary, b)) })
}

// bytesOf reads the text that a destination gives for a binary value: the bytes themselves, hex, base64 or [1 2 3].
func bytesOf(text string) [][]byte {
	out := [][]byte{[]byte(text)}
	if b, err := hex.DecodeString(strings.TrimPrefix(text, `\x`)); err == nil {
		out = append(out, b)
	}
	if b, err := base64.StdEncoding.DecodeString(text); err == nil {
		out = append(out, b)
	}
	if inner, ok := strings.CutPrefix(text, "["); ok && strings.HasSuffix(inner, "]") {
		var b []byte
		for _, n := range strings.Fields(strings.TrimSuffix(inner, "]")) {
			one, err := strconv.ParseUint(n, 10, 8)
			if err != nil {
				return out
			}
			b = append(b, byte(one))
		}
		out = append(out, b)
	}
	return out
}

// hide keeps the people out of an error, also those whose name was only found in the table.
func (t *task) hide(err error) error {
	for _, v := range t.found {
		if err == nil {
			break
		}
		if strings.Contains(strings.ToLower(err.Error()), strings.ToLower(v)) {
			return hidden{err}
		}
	}
	return err
}

type hidden struct{ cause error }

func (h hidden) Error() string { return "failed; the details are left out because they name a person" }
func (h hidden) Unwrap() error { return h.cause }

func same(a, b string) bool { return strings.EqualFold(a, b) }
