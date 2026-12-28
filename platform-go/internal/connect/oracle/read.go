package oracle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"time"

	"dcraft/platform/internal/connect"
)

// state is what a restart needs.
type state struct {
	Database string               `json:"database"` // DBID and the SCN of the last OPEN RESETLOGS
	At       uint64               `json:"at"`       // every transaction committed up to this SCN was sent
	From     uint64               `json:"from"`     // read the log from here: transactions that are still open began here
	Tables   map[string]*progress `json:"tables"`
}

type progress struct {
	Object int64             `json:"object"`
	Types  map[string]string `json:"types"` // the columns that were copied, to notice new ones
	Keys   []string          `json:"keys"`
	Places []int             `json:"places"` // of the key columns in the rows that the log has at From
	Begin  uint64            `json:"begin"`  // SCN of the first load
	Phase  string            `json:"phase,omitempty"`
	Again  bool              `json:"again,omitempty"` // read all rows again after the first load
	After  []string          `json:"after,omitempty"` // key of the last row that was read
	Rows   int64             `json:"rows,omitempty"`
}

const busyPoll = 250 * time.Millisecond

const (
	loading = "load"  // the first load is running
	again   = "again" // all rows are read again
)

type reader struct {
	*source
	m      *miner
	f      *connect.Feed
	st     state
	order  []string // the tables of the feed
	number map[string]int
	owners []string
	wanted map[string]connect.Wanted
	known  map[string]*table
	looks  map[string]look
	taken  map[string]uint64 // SCN right after a table was described
	open   map[string]*pile  // transactions that have not ended yet
	next   uint64            // the log was read up to here, without it
	redo   uint64            // the last SCN that was seen in the log, see step
	whole  uint64            // the log up to here is complete
	extra  uint64            // rows sent right after position extraAt
	at     uint64
	nowAnd map[string]bool // tables whose first load cannot look back in time
	passed map[string]bool // tables whose definition changed in the log since Places was right
	shape  sync.RWMutex    // for known and shapes while the log is read
	shapes map[string]int  // how often a table was described, see key.Shape
	proofs map[string]*proof
	ruled  map[string]bool // tables with rules on what a login may see
	saved  time.Time
	lines  int // that the last step gave
}

func (s *source) Read(ctx context.Context, f *connect.Feed) error {
	r := &reader{source: s, m: &miner{source: s}, f: f, number: map[string]int{}, wanted: map[string]connect.Wanted{}, known: map[string]*table{},
		looks: map[string]look{}, taken: map[string]uint64{}, open: map[string]*pile{}, nowAnd: map[string]bool{}, passed: map[string]bool{},
		shapes: map[string]int{}, proofs: map[string]*proof{}, ruled: map[string]bool{}}
	defer func() {
		r.m.close()
		for _, p := range r.open {
			p.close()
		}
	}()
	if err := s.settings(ctx); err != nil {
		return err
	}
	found, err := f.State(&r.st)
	if err != nil {
		return err
	}
	for _, w := range f.Tables() {
		k := tableKey(w.Schema, w.Name)
		r.number[k] = len(r.order)
		r.order, r.wanted[k] = append(r.order, k), w
		if !slices.Contains(r.owners, w.Schema) {
			r.owners = append(r.owners, w.Schema)
		}
	}
	if len(r.order) == 0 {
		<-ctx.Done()
		return ctx.Err()
	}
	database := s.dbid + "/" + s.resetlogs
	if found && r.st.Database != database {
		return connect.Lost(errors.New("this is another database than before, or it was opened as of an earlier time (RESETLOGS). Load this source again"))
	}
	r.st.Database = database
	if err := r.begin(ctx); err != nil {
		return err
	}
	for ctx.Err() == nil {
		more, sent, err := r.step(ctx)
		if err != nil {
			return err
		}
		loaded, err := r.load(ctx)
		if err != nil {
			return err
		}
		if sent || loaded || time.Since(r.saved) > 10*time.Second {
			if err := r.save(ctx); err != nil {
				return err
			}
		}
		if !more && !loaded {
			d := s.poll
			if sent { // probably more is on its way to the log files
				d = min(d, busyPoll)
			}
			r.rest(ctx, d)
		}
	}
	return ctx.Err()
}

func (r *reader) rest(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// begin decides from where the log is needed, and saves it before the first row is sent: another
// start after a restart would hide deletes in between.
func (r *reader) begin(ctx context.Context) error {
	if r.st.Tables == nil {
		r.st.Tables = map[string]*progress{}
	}
	for k := range r.st.Tables {
		if _, ok := r.wanted[k]; !ok {
			delete(r.st.Tables, k) // when it comes back, its changes were not followed in between
		}
	}
	for k, p := range r.st.Tables {
		p.settle(r.wanted[k].Loaded, r.st.At)
	}
	var fresh []string
	for _, k := range r.order {
		if r.st.Tables[k] == nil {
			fresh = append(fresh, k)
		}
	}
	if len(fresh) > 0 {
		// Transactions that are open now began at or after from. What they changed before the
		// load began is only in the log.
		from, begin, err := r.start(ctx)
		if err != nil {
			return err
		}
		if r.st.From == 0 {
			r.st.From, r.st.At = from, begin
		}
		r.st.From = min(r.st.From, from)
		for _, k := range fresh {
			p := &progress{Begin: begin, Phase: loading}
			if r.wanted[k].Loaded {
				// It was copied before, then left out for a while. Its changes in between are gone.
				p.Phase = again
			}
			r.st.Tables[k] = p
		}
	}
	r.next = r.st.From
	if err := r.refresh(ctx); err != nil {
		return err
	}
	return r.save(ctx)
}

// start returns the SCN for a first load, and from where the log has every change that such a
// load does not show.
func (r *reader) start(ctx context.Context) (from, begin uint64, err error) {
	if from, err = r.now(ctx); err != nil {
		return 0, 0, err
	}
	var oldest string
	err = r.data.QueryRowContext(ctx, `SELECT NVL(TO_CHAR(MIN(CASE WHEN START_SCN > 0 THEN START_SCN ELSE TIMESTAMP_TO_SCN(START_DATE - 1 / 1440) END)), '-') FROM V$TRANSACTION`).Scan(&oldest)
	if err != nil {
		return 0, 0, explain(err)
	}
	if oldest != "-" {
		n, err := scn(oldest)
		if err != nil {
			return 0, 0, err
		}
		from = min(from, n)
	}
	begin, err = r.now(ctx)
	return from, begin, err
}

// settle compares what was saved with what the base knows about the first load.
func (p *progress) settle(loaded bool, at uint64) {
	switch {
	case loaded && p.Phase == loading:
		p.finish() // it had finished, only this was not saved any more
	case !loaded && p.Phase != loading:
		// Another connection wants the table too. Its first load begins here.
		p.Again = p.Again || p.Phase == again
		p.Phase, p.Begin, p.After, p.Rows = loading, at, nil, 0
	}
}

// finish ends a pass over all rows of the table.
func (p *progress) finish() {
	p.Phase, p.After, p.Rows = "", nil, 0
	if p.Again {
		p.Phase, p.Again = again, false
	}
}

// repeat asks for a pass over all rows. During a first load it comes afterwards: a loaded row does
// not replace one that has changed since the load began.
func (p *progress) repeat() {
	if p.Phase == loading {
		p.Again = true
		return
	}
	p.Phase, p.After, p.Rows = again, nil, 0
}

func (r *reader) save(ctx context.Context) error {
	r.saved = time.Now()
	r.st.From = r.oldest(r.next)
	if err := r.f.Save(ctx, r.st, safe(r.st.At)); err != nil {
		return err
	}
	r.tell(ctx)
	return nil
}

// oldest is where the first of the open transactions began.
func (r *reader) oldest(from uint64) uint64 {
	for _, p := range r.open {
		from = min(from, p.first)
	}
	return from
}

// refresh describes the tables that are new or changed since the last look.
func (r *reader) refresh(ctx context.Context) error {
	looks, err := r.glance(ctx, r.owners)
	if err != nil {
		return err
	}
	if err := r.rules(ctx); err != nil {
		return err
	}
	for _, k := range r.order {
		w, p, l := r.wanted[k], r.st.Tables[k], looks[k]
		if l.id == 0 {
			return connect.Fatal(fmt.Errorf("the table %s.%s does not exist any more, or the login may not see it. Run: GRANT SELECT ON %s.%s TO %s",
				w.Schema, w.Name, quote(w.Schema), quote(w.Name), r.grantee()))
		}
		if p.Object != 0 && p.Object != l.id {
			return connect.Lost(fmt.Errorf("%s.%s was dropped and created again. Load this source again", w.Schema, w.Name))
		}
		if t := r.known[k]; t != nil && !l.fresh && r.looks[k] == l {
			if r.oldest(r.next) > r.taken[k] { // the log has passed every change of the table so far
				p.Places, r.passed[k] = t.places(), false
			}
			continue
		}
		if err := r.describe(ctx, k); err != nil {
			return err
		}
		r.looks[k] = l
	}
	return nil
}

func (r *reader) describe(ctx context.Context, k string) error {
	w, p := r.wanted[k], r.st.Tables[k]
	all, err := r.tables(ctx, w.Schema, w.Name)
	if err != nil {
		return err
	}
	t := all[k]
	if t == nil {
		return fmt.Errorf("the table %s.%s changed while it was looked at", w.Schema, w.Name)
	}
	if err := t.usable(r.source); err != nil {
		return err
	}
	if r.taken[k], err = r.now(ctx); err != nil {
		return err
	}
	before := r.known[k]
	r.known[k] = t
	r.shapes[k]++
	if p.Object = t.id; p.Places == nil {
		p.Places = t.places()
	}
	shape := t.describe()
	types, fresh, same := map[string]string{}, false, before != nil && len(shape.Columns) == len(p.Types)
	for _, c := range shape.Columns {
		types[c.Name] = c.Type
		changed := p.Types != nil && p.Types[c.Name] != c.Type
		fresh, same = fresh || changed, same && !changed
	}
	if p.Keys != nil && !slices.Equal(p.Keys, t.keys) {
		return connect.Lost(fmt.Errorf("the key of %s changed. Load this source again", t))
	}
	if err := r.wanted[k].OnlyOwnKeys(t.keys); err != nil {
		return err
	}
	p.Keys = t.keys
	if same {
		return nil
	}
	if err := r.f.Schema(ctx, shape); err != nil {
		return err
	}
	if p.Types = types; fresh {
		p.repeat() // the log does not show what the new column holds in the rows that are there
		slog.Info("the columns changed, all rows are read again", "table", t.String())
	}
	return nil
}

// step sends the changes of the next part of the log. more tells that there is more to read
// right now.
func (r *reader) step(ctx context.Context) (more, sent bool, err error) {
	last, err := r.written(ctx)
	if err != nil {
		return false, false, err
	}
	if last > r.redo { // Oracle has written again since, so everything up to the former SCN is there
		r.whole, r.redo = r.redo, last
	}
	if r.whole < r.next {
		return false, false, nil
	}
	if err := r.refresh(ctx); err != nil {
		return false, false, err
	}
	files, to, err := r.logs(ctx, r.next, r.whole)
	if err != nil {
		return false, false, err
	}
	w, sent, err := r.stream(ctx, files, to)
	if err != nil {
		return false, false, err
	}
	r.next = to + 1
	r.st.At = max(r.st.At, to)
	for _, k := range w.reset { // emptied, so the load must not look back to before that
		if p := r.st.Tables[k]; p.Phase == loading {
			p.Begin = r.st.At
		}
	}
	return to < r.whole, sent, nil
}

func decimal(n uint64) string { return strconv.FormatUint(n, 10) }
