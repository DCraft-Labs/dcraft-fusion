package jira

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/contract"
)

// The search index can be behind by minutes, so a change can appear later than its time says.
// https://developer.atlassian.com/cloud/jira/platform/search-and-reconcile/
const overlap = 10 * time.Minute

type state struct {
	Load     *loading                 `json:"load,omitempty"`
	Changed  time.Time                `json:"changed"` // the rights of changes before this were sent
	Issues   appkit.IDSet             `json:"issues"`  // what was sent, to notice deletes
	Comments appkit.IDSet             `json:"comments"`
	Projects map[string]*projectState `json:"projects"`
	People   appkit.Directory         `json:"people"`
	Rights   appkit.Pulses            `json:"rights"`
	Later    appkit.IDSet             `json:"later"`           // issues whose content must still be sent
	Doubt    appkit.IDSet             `json:"doubt"`           // issues that may be gone
	Limited  appkit.IDSet             `json:"limited"`         // issues that were sent as limited to some roles
	Plain    bool                     `json:"plain,omitempty"` // see rules.plain
}

type projectState struct {
	Mark string `json:"mark"` // of the rights that its issues were sent with
	New  bool   `json:"new,omitempty"`
	// Walk is the mark of the rights that are being sent, Page where to go on.
	Walk string `json:"walk,omitempty"`
	Page string `json:"page,omitempty"`
}

type loading struct {
	At      contract.Pos `json:"at"`
	Tables  []string     `json:"tables"`
	Done    []string     `json:"done,omitempty"` // projects
	Project string       `json:"project,omitempty"`
	Page    string       `json:"page,omitempty"`
	First   bool         `json:"first,omitempty"` // nothing was sent to anybody before
}

type reader struct {
	*source
	out      *appkit.Out
	st       state
	newWho   beside[directory]
	newRules beside[ruleset]
	who      *directory
	projects map[string]*project
	ruled    time.Time         // when projects was read
	seen     map[string]string // issue to the time of the change that was sent, within the overlap
	limits   map[uint64]string // issue to the roles it was sent as limited to, since the start
	count    *census           // a comparison that is under way
	urgent   []uint64          // issues that turned out to be limited in another way
	orphans  map[uint64]uint64 // comments whose issue was not found, to the issue
	compared time.Time         // when the last comparison began whose findings were all sent
	counted  time.Time         // the same, while they are being sent
	next     time.Time         // when the next one is due
	looked   time.Time         // when changes were read last
	saved    time.Time
	loading  bool // the rows go only to connections that are being loaded
}

func (g *source) Read(ctx context.Context, f *connect.Feed) error {
	return appkit.Explain(g.read(ctx, f))
}

func (g *source) read(ctx context.Context, f appkit.Feed) error {
	r := &reader{source: g, out: appkit.NewOut(f, schema), seen: map[string]string{}, limits: map[uint64]string{}, looked: time.Now()}
	if _, err := f.State(&r.st); err != nil {
		return err
	}
	if r.st.Projects == nil {
		r.st.Projects = map[string]*projectState{}
	}
	if err := g.signedIn(ctx); err != nil {
		return err
	}
	for _, t := range tables() {
		if r.out.Copied(t.Name) {
			if err := f.Schema(ctx, t); err != nil {
				return err
			}
		}
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	r.watch(ctx)
	if err := r.load(ctx); err != nil {
		return err
	}
	return r.follow(ctx)
}

func (r *reader) load(ctx context.Context) error {
	tables := r.out.Unloaded()
	if len(tables) == 0 {
		r.st.Load = nil // void, see Wanted.Loaded
		return nil
	}
	if l := r.st.Load; l == nil || !slices.Equal(l.Tables, tables) {
		if r.st.Changed.IsZero() {
			r.st.Changed = r.c.Time().Add(-overlap)
		}
		r.st.Load = &loading{At: r.out.StartLoad(contract.Pos{}), Tables: tables, First: len(r.st.Projects) == 0}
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
	if len(r.st.Projects) == 0 { // nobody has anything yet
		for _, id := range r.ids() {
			r.st.Projects[id] = &projectState{Mark: r.projects[id].mark()}
		}
	}
	for _, id := range r.ids() {
		if slices.Contains(l.Done, id) || r.st.Projects[id] == nil { // a project that appeared since: follow finds it
			continue
		}
		if l.Project != id {
			l.Project, l.Page = id, ""
		}
		if err := r.copy(ctx, id); err != nil {
			return err
		}
		l.Done = append(l.Done, id)
		if err := r.save(ctx, true); err != nil {
			return err
		}
	}
	r.st.Load = nil
	return r.out.Loaded(ctx, r.st, tables...)
}

// copy sends all issues of a project to the connections that are being loaded.
func (r *reader) copy(ctx context.Context, id string) error {
	l := r.st.Load
	for {
		list, next, err := r.page(ctx, id, []string{"*all"}, l.Page)
		if err != nil {
			return err
		}
		r.loading = true
		for _, i := range list {
			if err := r.send(ctx, i, true); err != nil {
				return err
			}
		}
		r.loading = false
		for _, t := range []string{issuesTable, commentsTable} {
			if r.out.Wants(t) {
				r.out.Progress(ctx, schema, t, r.out.Sent[t], 0)
			}
		}
		l.Page = next
		if err := r.save(ctx, false); err != nil {
			return err
		}
		// Connections that were loaded before must not wait for this load.
		if time.Since(r.looked) >= r.poll {
			if err := r.out.Aside(ctx, func() error { return r.look(ctx, time.Now().Add(r.poll/2)) }); err != nil {
				return err
			}
		}
		if next == "" {
			return nil
		}
	}
}

// page reads some issues of a project. While it waits, people and rules go on.
func (r *reader) page(ctx context.Context, project string, fields []string, token string) (list []issue, next string, err error) {
	read := func() error {
		return whilst(ctx, r.tick, func(ctx context.Context) (err error) {
			list, next, err = r.find(ctx, "project = "+project+" ORDER BY key ASC", fields, 100, token)
			return err
		})
	}
	err = read()
	if token != "" && appkit.Status(err) == http.StatusBadRequest { // a place is only good for some days
		token = ""
		err = read()
	}
	if appkit.Status(err) == http.StatusBadRequest && r.projects[project] == nil { // the project was deleted meanwhile
		return nil, "", nil
	}
	return list, next, err
}

func (r *reader) follow(ctx context.Context) error {
	r.out.Now()
	if r.projects == nil {
		if err := r.first(ctx); err != nil {
			return err
		}
	}
	for {
		r.out.Now()
		end := time.Now().Add(r.poll)
		r.match()
		if err := r.look(ctx, end); err != nil {
			return err
		}
		if err := r.save(ctx, false); err != nil {
			return err
		}
		for {
			if err := r.tick(ctx); err != nil {
				return err
			}
			left := time.Until(end)
			if left <= 0 {
				break
			}
			if err := r.newWho.crowd.Sleep(ctx, min(left, time.Second)); err != nil {
				return err
			}
		}
	}
}

// match looks for projects that are new or gone. What was in a project that is gone is compared
// at once; nobody can see it any more, because nobody may browse the project.
func (r *reader) match() {
	for id := range r.projects {
		if r.st.Projects[id] == nil {
			r.st.Projects[id] = &projectState{New: true}
		}
	}
	for id := range r.st.Projects {
		if r.projects[id] == nil {
			slog.Info("a project is gone or no longer chosen; its issues are removed")
			delete(r.st.Projects, id)
			if r.next = (time.Time{}); r.count != nil { // it asks for a project that is gone
				r.count.stop()
				r.count = nil
			}
		}
	}
}

func (r *reader) save(ctx context.Context, now bool) error {
	if !now && time.Since(r.saved) < saveEvery {
		return r.out.Flush(ctx)
	}
	for what, set := range map[string]*appkit.IDSet{"issues": &r.st.Issues, "comments": &r.st.Comments} {
		if err := set.TooLarge(what); err != nil {
			return err
		}
	}
	r.saved = time.Now()
	return r.out.Save(ctx, r.st)
}
