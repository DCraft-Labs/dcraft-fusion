package salesforce

import (
	"context"
	"slices"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/contract"
)

const (
	overlap = 10 * time.Minute    // a change can become visible later than its time says
	keeps   = 14 * 24 * time.Hour // Salesforce tells deletes of the last 15 days
)

var saveEvery = 10 * time.Second // shorter in tests

type state struct {
	Load    *loading                `json:"load,omitempty"`
	Objects map[string]*objectState `json:"objects"`
	People  appkit.Directory        `json:"people"`
	Rights  appkit.Pulses           `json:"rights"`
}

type objectState struct {
	Changed time.Time `json:"changed"`         // changes before this were sent
	Deleted time.Time `json:"deleted"`         // deletes before this were sent
	Shared  time.Time `json:"shared"`          // changed shares before this were sent
	Rights  time.Time `json:"rights"`          // from when on nothing is missing in the last reading of all rights
	Plan    string    `json:"plan"`            // a mark of the sharing model used then
	Fields  string    `json:"fields"`          // a mark of the layout
	Again   bool      `json:"again,omitempty"` // everything must be sent again
	Empty   bool      `json:"empty,omitempty"` // before that, the destination must be emptied
	Job     job       `json:"job,omitzero"`    // of that
}

type loading struct {
	At     contract.Pos `json:"at"`
	Tables []string     `json:"tables"`
	Done   []string     `json:"done,omitempty"`
	Object string       `json:"object,omitempty"`
	Job    job          `json:"job,omitzero"`
}

// reader follows the objects of one feed.
type reader struct {
	*source
	watch   beside[round]
	out     *appkit.Out
	st      state
	objects []*object
	next    []*object // new layouts, which are taken over between two polls
	plans   map[string]plan
	who     *people
	movers  map[string]bool    // users who got another role
	queues  map[string]*queue  // object to what is still to be sent
	tables  map[string]*shares // table of shares to what is known about it
	pass    *pass              // a reading of all rights that is under way
	sums    map[string]uint64  // record to a sum of the rights that were sent
	looked  time.Time          // when changes were read last
	saved   time.Time
}

func (g *source) Read(ctx context.Context, f *connect.Feed) error {
	return appkit.Explain(g.read(ctx, f))
}

func (g *source) read(ctx context.Context, f appkit.Feed) error {
	r := &reader{source: g, out: appkit.NewOut(f, schema), sums: map[string]uint64{}, movers: map[string]bool{},
		queues: map[string]*queue{}, tables: map[string]*shares{}, looked: time.Now()}
	if _, err := f.State(&r.st); err != nil {
		return err
	}
	if r.st.Objects == nil {
		r.st.Objects = map[string]*objectState{}
	}
	for _, t := range []connect.Table{appkit.AccessLayout(schema), appkit.PrincipalsLayout(schema)} {
		if r.out.Copied(t.Name) {
			if err := f.Schema(ctx, t); err != nil {
				return err
			}
		}
	}
	all, err := g.objects(ctx)
	if err != nil {
		return err
	}
	if err := r.layouts(ctx, all); err != nil {
		return err
	}
	if err := g.seesAll(ctx); err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	every := r.people
	if !r.out.Copied(appkit.AccessTable) && !r.out.Copied(appkit.PrincipalsTable) {
		every = time.Hour // only new fields are of interest then
	}
	w := &watcher{source: g, objects: all, described: time.Now(), lists: map[string]*list{}}
	r.watch.start(ctx, every, w.read)
	if err := r.load(ctx); err != nil {
		return err
	}
	return r.follow(ctx)
}

// layouts takes over the fields. New fields are not told as changes of the records, so after them
// everything is sent again.
func (r *reader) layouts(ctx context.Context, all []*object) error {
	r.objects = nil
	for _, o := range all {
		if r.out.Copied(o.name) {
			r.objects = append(r.objects, o)
		}
	}
	if len(r.objects) == 0 { // only rights are copied
		r.objects = all
	}
	for _, o := range r.objects {
		if r.out.Copied(o.name) {
			if err := r.out.Feed.Schema(ctx, o.table()); err != nil {
				return err
			}
		}
		if st := r.st.Objects[o.name]; st != nil && st.Fields != o.mark() {
			st.Fields, st.Again, st.Job = o.mark(), true, job{}
		}
		if r.st.Objects[o.name] != nil && r.queues[o.name] == nil {
			r.queues[o.name] = newQueue(r.st.Objects[o.name])
		}
	}
	return nil
}

// begin sets the places from which changes are read. It comes before any row is read.
func (r *reader) begin(o *object) *objectState {
	now := r.c.Time()
	st := &objectState{Changed: now.Add(-overlap), Shared: now.Add(-overlap), Deleted: now.Add(-overlap).Truncate(time.Minute), Fields: o.mark()}
	r.st.Objects[o.name], r.queues[o.name] = st, newQueue(st)
	return st
}

func (r *reader) load(ctx context.Context) error {
	tables := r.out.Unloaded()
	if len(tables) == 0 {
		r.st.Load = nil // void, see Wanted.Loaded
		return nil
	}
	if l := r.st.Load; l == nil || !slices.Equal(l.Tables, tables) {
		for _, o := range r.objects {
			if r.st.Objects[o.name] == nil {
				r.begin(o)
			}
		}
		r.st.Load = &loading{At: r.out.StartLoad(contract.Pos{}), Tables: tables}
		if err := r.out.Save(ctx, r.st); err != nil {
			return err
		}
	} else {
		r.out.StartLoad(l.At)
	}
	if err := r.first(ctx); err != nil {
		return err
	}
	l := r.st.Load
	for _, o := range r.objects {
		if slices.Contains(l.Done, o.name) || r.st.Objects[o.name] == nil {
			continue
		}
		if l.Object != o.name {
			l.Object, l.Job = o.name, job{}
		}
		if r.out.Wants(appkit.AccessTable) && l.Job.ID == "" {
			if err := r.rightsOf(ctx, o); err != nil {
				return err
			}
		}
		if r.out.Wants(o.name) {
			if err := r.copy(ctx, o, &l.Job); err != nil {
				return err
			}
		}
		l.Done = append(l.Done, o.name)
		if err := r.out.Save(ctx, r.st); err != nil {
			return err
		}
	}
	r.st.Load = nil
	r.settle()
	return r.out.Loaded(ctx, r.st, tables...)
}

// copy sends every record of an object. Records that were sent as a change meanwhile are newer
// than the ones that arrive here, so they are left out.
func (r *reader) copy(ctx context.Context, o *object, j *job) error {
	n, between := int64(0), func() error { return r.between(ctx) }
	return r.scan(ctx, o.name, o.names(), j, func() error { return r.save(ctx, true) }, between, func(rec record) error {
		if n++; n%5000 == 0 {
			r.out.Progress(ctx, schema, o.name, n, 0)
		}
		if n%500 == 0 {
			if err := between(); err != nil {
				return err
			}
		}
		if r.queues[o.name].sent[rec["Id"]] {
			return nil
		}
		return r.out.Put(ctx, o.name, o.row(rec))
	})
}

// between is called in the middle of long work: people, changes and removed rights do not wait
// for its end, also not those of connections that were loaded before.
func (r *reader) between(ctx context.Context) error {
	if err := r.tick(ctx); err != nil {
		return err
	}
	if time.Since(r.looked) < r.poll || r.budget.wait() > 0 {
		return nil
	}
	return r.out.Aside(ctx, func() error { return r.look(ctx, time.Now().Add(r.poll/2)) })
}

func (r *reader) follow(ctx context.Context) error {
	r.out.Now()
	if r.who == nil {
		if err := r.first(ctx); err != nil {
			return err
		}
	}
	for {
		r.out.Now()
		end := time.Now().Add(r.poll)
		if r.next != nil {
			all := r.next
			r.next = nil
			if err := r.layouts(ctx, all); err != nil {
				return err
			}
			r.arrange()
		}
		for _, o := range r.objects {
			if r.st.Objects[o.name] == nil { // it was added to a table that is loaded: only its rights are wanted
				r.begin(o).Again = true
				r.arrange()
			}
		}
		if err := r.look(ctx, end); err != nil {
			return err
		}
		if err := r.again(ctx); err != nil {
			return err
		}
		if err := r.save(ctx, false); err != nil {
			return err
		}
		// The rest of the time belongs to the comparison of all rights.
		for {
			if err := r.tick(ctx); err != nil {
				return err
			}
			left := max(time.Until(end), r.budget.wait())
			if left <= 0 {
				break
			}
			if err := r.compareAll(ctx, min(left, time.Second)); err != nil {
				return err
			}
		}
	}
}

// again sends objects once more whose fields changed, or whose deletes were missed.
func (r *reader) again(ctx context.Context) error {
	for _, o := range slices.Clone(r.objects) {
		st := r.st.Objects[o.name]
		if st == nil || !st.Again {
			continue
		}
		if st.Empty {
			if err := r.out.Empty(ctx, o.name, appkit.AccessTable); err != nil {
				return err
			}
			r.sums = map[string]uint64{}
			r.drop()                           // a comparison that already sent rows
			for _, one := range r.st.Objects { // rights of all objects share a table
				one.Rights = time.Time{}
			}
			st.Empty = false
			if err := r.save(ctx, true); err != nil {
				return err
			}
		}
		if r.out.Copied(appkit.AccessTable) && st.Job.ID == "" {
			if err := r.rightsOf(ctx, o); err != nil {
				return err
			}
		}
		if r.out.Copied(o.name) {
			if err := r.copy(ctx, o, &st.Job); err != nil {
				return err
			}
		}
		if r.st.Objects[o.name] != st { // its deletes were missed meanwhile: it starts again
			continue
		}
		st.Again = false
		if err := r.save(ctx, true); err != nil {
			return err
		}
	}
	return nil
}

func (r *reader) save(ctx context.Context, now bool) error {
	if !now && time.Since(r.saved) < saveEvery {
		return r.out.Flush(ctx)
	}
	r.saved = time.Now()
	r.settle()
	return r.out.Save(ctx, r.st)
}
