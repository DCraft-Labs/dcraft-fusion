package servicenow

import (
	"context"
	"slices"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/contract"
)

type state struct {
	Load    *loading                  `json:"load,omitempty"`
	Changed map[string]time.Time      `json:"changed"` // by table: changes before this were sent
	Known   map[string]*appkit.KeySet `json:"known"`   // by table: what was sent, to notice deletes
	// Large are tables with too many rows for that. Their deletes come from the list of deletes.
	Large  map[string]bool   `json:"large,omitempty"`
	Marks  map[string]string `json:"marks"` // by table: the columns that were chosen
	Who    map[string]string `json:"who"`   // by table: the rule that all rights were worked out with
	Limits map[string]limit  `json:"limits"`
	People appkit.Directory  `json:"people"`
	Rights appkit.Pulses     `json:"rights"`
	// Services is the mark of the services that read pictures and recordings, when there are any.
	// Waits holds the attachments that they did not answer for, and Texts counts them for the console.
	Services string         `json:"services,omitempty"`
	Waits    appkit.KeySet  `json:"waits"`
	Texts    map[string]int `json:"texts,omitempty"`
}

type loading struct {
	At     contract.Pos `json:"at"`
	Tables []string     `json:"tables"`
	Done   []string     `json:"done,omitempty"`
	Table  string       `json:"table,omitempty"`
	After  string       `json:"after,omitempty"` // the last row that was sent
}

type reader struct {
	g        *source
	out      *appkit.Out
	st       state
	tables   []*table
	world    *world
	crowd    *appkit.Crowd
	pic      *picture
	stale    bool // articles have conditions that no person was compared with yet
	aside    bool // live work in the middle of a first load
	used     map[string]bool
	files    map[string]map[string]bool   // article to its attachments
	seen     map[string]map[string]string // by table: rows that were sent within the overlap
	sums     map[string]uint64            // item to a sum of the rights that were sent
	due      []record                     // attachments whose text is still to be read
	unsaved  bool                         // rows are remembered that the stored state does not have yet
	faults   int
	looked   time.Time
	compared time.Time
	saved    time.Time
}

func (g *source) Read(ctx context.Context, f *connect.Feed) error {
	return appkit.Explain(g.read(ctx, f))
}

func (g *source) read(ctx context.Context, f appkit.Feed) error {
	r := &reader{g: g, out: appkit.NewOut(f, schema), world: newWorld(g), used: map[string]bool{}, seen: map[string]map[string]string{}, sums: map[string]uint64{}}
	if _, err := f.State(&r.st); err != nil {
		return err
	}
	r.st.fill()
	for _, l := range r.st.Limits {
		r.world.want(l.Roles)
	}
	all, err := g.prepare(ctx)
	if err != nil {
		return err
	}
	layouts := []connect.Table{appkit.AccessLayout(schema), appkit.PrincipalsLayout(schema)}
	for _, t := range all {
		layouts = append(layouts, t.layout())
		if t.name == articlesTable {
			layouts = append(layouts, fileLayout())
		}
		if r.out.Copied(t.name) || t.name == articlesTable && r.out.Copied(filesTable) {
			r.tables = append(r.tables, t)
		}
	}
	for _, t := range layouts {
		if r.out.Copied(t.Name) {
			if err := f.Schema(ctx, t); err != nil {
				return err
			}
		}
	}
	if err := r.fit(ctx); err != nil {
		return err
	}
	if err := r.services(ctx); err != nil {
		return err
	}
	r.crowd = &appkit.Crowd{Every: g.people, Read: r.world.read}
	if r.out.Copied(appkit.PrincipalsTable) {
		ctx, stop := context.WithCancel(ctx)
		defer stop()
		r.crowd.Start(ctx)
	}
	if err := r.load(ctx); err != nil {
		return err
	}
	return r.follow(ctx)
}

func (s *state) fill() {
	if s.Changed == nil {
		s.Changed = map[string]time.Time{}
	}
	if s.Known == nil {
		s.Known = map[string]*appkit.KeySet{}
	}
	if s.Large == nil {
		s.Large = map[string]bool{}
	}
	if s.Marks == nil {
		s.Marks = map[string]string{}
	}
	if s.Who == nil {
		s.Who = map[string]string{}
	}
	if s.Limits == nil {
		s.Limits = map[string]limit{}
	}
}

// fit empties tables whose choice of columns changed. The rows that were copied before can hold
// columns that the people of the new rule must not see, so they go before any new right arrives.
// The first comparison finds that all rows are missing and sends them again.
func (r *reader) fit(ctx context.Context) error {
	for _, t := range r.tables {
		if old := r.st.Marks[t.name]; old != "" && old != t.mark() {
			if err := r.out.Empty(ctx, t.name); err != nil {
				return err
			}
			delete(r.st.Known, t.name)
			delete(r.st.Large, t.name)
			r.st.Load = nil
		}
		r.st.Marks[t.name] = t.mark()
	}
	return nil
}

// send sends rows of a table and who may see them.
func (r *reader) send(ctx context.Context, t *table, list []record, content bool) error {
	if t.name == articlesTable {
		return r.articles(ctx, t, list, content)
	}
	if content {
		if err := r.announce(ctx, t, list); err != nil {
			return err
		}
	}
	for _, one := range list {
		if err := r.grant(ctx, t.name, one.id(), t.access(r.g, one)); err != nil {
			return err
		}
		if content && r.out.Wants(t.name) {
			if err := r.out.Put(ctx, t.name, t.row(one)); err != nil {
				return err
			}
			if err := r.note(t, one.id(), sent); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *reader) content(t *table) ask {
	a := t.ask()
	a.fields, a.display, a.size = t.fields(true), true, 250
	if t.name == articlesTable {
		a.size = 50 // so many attachments are asked for in one address
	}
	return a
}

func (r *reader) load(ctx context.Context) error {
	tables := r.out.Unloaded()
	if len(tables) == 0 {
		r.st.Load = nil // void, see Wanted.Loaded
		return nil
	}
	if l := r.st.Load; l == nil || !slices.Equal(l.Tables, tables) {
		r.st.Load = &loading{At: r.out.StartLoad(contract.Pos{}), Tables: tables}
		for _, t := range r.tables {
			for _, name := range []string{t.name, filesTable, "deletes of " + t.name} {
				if r.st.Changed[name].IsZero() {
					r.st.Changed[name] = r.g.c.Time().Add(-overlap)
				}
			}
		}
		if err := r.out.Save(ctx, r.st); err != nil {
			return err
		}
	} else {
		r.out.StartLoad(l.At)
	}
	for _, name := range tables {
		delete(r.st.Who, name) // when the table of rights is already loaded, these rows get theirs in the first comparison
	}
	l := r.st.Load
	r.looked = time.Now()
	if err := r.gather(ctx); err != nil {
		return err
	}
	if r.out.Wants(appkit.PrincipalsTable) {
		for r.pic == nil {
			if err := r.meet(ctx); err != nil {
				return err
			}
			if r.pic == nil {
				if err := r.crowd.Sleep(ctx, time.Second); err != nil {
					return err
				}
			}
		}
	}
	for _, t := range r.tables {
		if slices.Contains(l.Done, t.name) || !r.out.Wants(t.name) && !r.out.Wants(appkit.AccessTable) && !(t.name == articlesTable && r.out.Wants(filesTable)) {
			continue
		}
		if l.Table != t.name {
			if err := r.list(ctx, t); err != nil {
				return err
			}
			l.Table, l.After = t.name, ""
			if err := r.save(ctx, true); err != nil {
				return err
			}
		}
		err := r.g.rows(ctx, r.content(t), l.After, func(page []record) error {
			if err := r.send(ctx, t, page, true); err != nil {
				return err
			}
			for _, name := range tables {
				r.out.Progress(ctx, schema, name, r.out.Sent[name], 0)
			}
			l.After = page[len(page)-1].id()
			if err := r.between(ctx); err != nil {
				return err
			}
			return r.save(ctx, false)
		})
		if err != nil {
			return err
		}
		l.Done = append(l.Done, t.name)
		if err := r.save(ctx, true); err != nil {
			return err
		}
	}
	r.st.Load = nil
	return r.out.Loaded(ctx, r.st, tables...)
}

// gather looks which conditions articles have, so that people are compared with all of them at
// once and not again after every page.
func (r *reader) gather(ctx context.Context) error {
	for _, t := range r.tables {
		if t.name != articlesTable || !r.out.Copied(appkit.PrincipalsTable) {
			continue
		}
		a := t.ask()
		a.fields = t.fields(false)
		if err := r.g.rows(ctx, a, "", func(list []record) error {
			for _, one := range list {
				r.articleAccess(one)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// between does what must not wait for the end of long work.
func (r *reader) between(ctx context.Context) error {
	if err := r.tick(ctx); err != nil || time.Since(r.looked) < r.g.poll {
		return err
	}
	return r.live(ctx, func() error { return r.look(ctx) })
}

func (r *reader) live(ctx context.Context, work func() error) error {
	before := r.aside
	defer func() { r.aside = before }()
	r.aside = true
	return r.out.Aside(ctx, work)
}

// meet sends people at the start of a first load.
func (r *reader) meet(ctx context.Context) error {
	_, _, ok, err := r.crowd.Take()
	if err != nil || !ok {
		return err
	}
	r.pic, r.stale = r.world.take(), false
	return r.st.People.Sync(ctx, r.out, r.pic.principals(r.g, r.st.Limits))
}

// tick sends people and what they may read as soon as they were read. It is called in the middle
// of all long work.
func (r *reader) tick(ctx context.Context) error {
	_, from, ok, err := r.crowd.Take()
	if err != nil {
		return err
	}
	if ok {
		r.pic = r.world.take()
	}
	if !ok && (!r.stale || r.pic == nil || r.loading()) {
		return nil
	}
	r.stale = false
	return r.live(ctx, func() error {
		if err := r.st.People.Sync(ctx, r.out, r.pic.principals(r.g, r.st.Limits)); err != nil {
			return err
		}
		if err := r.out.Flush(ctx); err != nil {
			return err
		}
		if ok {
			if r.st.Rights.People == nil {
				r.st.Rights.People = &appkit.Pulse{}
			}
			r.st.Rights.People.Done(from)
		}
		return nil
	})
}

func (r *reader) follow(ctx context.Context) error {
	for {
		r.out.Now()
		if err := r.look(ctx); err != nil {
			return err
		}
		if time.Since(r.compared) > r.g.compare { // after a start this is due: rights may have changed while nobody looked
			r.compared = time.Now()
			clear(r.used)
			if _, err := r.g.probeAll(ctx); err != nil { // the login can have lost a role
				return err
			}
			for _, t := range r.tables {
				if err := r.compareAll(ctx, t, true); err != nil {
					return err
				}
			}
			for id := range r.st.Limits {
				if !r.used[id] {
					delete(r.st.Limits, id)
					r.stale = true
				}
			}
		}
		if err := r.downloads(ctx); err != nil {
			return err
		}
		if err := r.save(ctx, false); err != nil {
			return err
		}
		for {
			if err := r.tick(ctx); err != nil {
				return err
			}
			left := time.Until(r.looked.Add(r.g.poll))
			if left <= 0 {
				break
			}
			if err := r.crowd.Sleep(ctx, left); err != nil {
				return err
			}
		}
	}
}

// gone says which of these rows no longer exist. Rows that are only hidden from this login are an error.
func (r *reader) gone(ctx context.Context, table string, ids []string) ([]string, error) {
	there := map[string]bool{}
	err := r.g.byID(ctx, ask{table: table, fields: []string{"sys_id"}}, ids, func(list []record) error {
		for _, one := range list {
			there[one.id()] = true
		}
		return nil
	})
	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return there[id] }), err
}
