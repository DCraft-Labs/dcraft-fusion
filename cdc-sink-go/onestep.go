package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"time"

	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/catalog/rest"
	"github.com/apache/iceberg-go/table"
	"golang.org/x/sync/errgroup"
)

// errNoOneStep: the catalog commits each table on its own.
var errNoOneStep = errors.New("the catalog cannot change several tables in one step")

// oneStep is the catalog that the commits of one step see. It keeps their changes, and send gives them to the real catalog
// in one request that works for all tables or for none.
//
// Which catalogs can do that: Nessie (one Nessie commit), Polaris and other REST catalogs that offer
// "transactions/commit", and SQL catalogs (one database transaction, sqltogether.go). Glue, S3 Tables, Unity and BigLake
// offer no such request.
type oneStep struct {
	catalog.Catalog
	order   []string
	changes map[string]*table.TableCommit
	tables  map[string]*table.Table // as they look after the changes so far
}

func (s *oneStep) CommitTable(_ context.Context, id table.Identifier, reqs []table.Requirement, updates []table.Update) (table.Metadata, string, error) {
	key := catalog.NamespaceFromIdent(id)[0] + "." + catalog.ObjectNameFromIdent(id)
	t := s.tables[key]
	if t == nil {
		return nil, "", fmt.Errorf("%s is not part of this step", key)
	}
	meta, err := table.UpdateTableMetadata(t.Metadata(), updates, t.MetadataLocation())
	if err != nil {
		return nil, "", err
	}
	if c := s.changes[key]; c != nil {
		c.Updates = append(c.Updates, updates...) // what the first commit requires of the table is what counts
	} else {
		s.changes[key] = &table.TableCommit{Identifier: id, Requirements: reqs, Updates: updates}
		s.order = append(s.order, key)
	}
	return meta, t.MetadataLocation(), nil
}

// see returns the table as the next commit of this step has to see it.
func (s *oneStep) see(key string, t *table.Table) *table.Table {
	if known := s.tables[key]; known != nil {
		return known
	}
	t = table.New(t.Identifier(), t.Metadata(), t.MetadataLocation(), t.FS, s, table.WithSnapshotHistoryLimitedToRefsFrom(t))
	s.tables[key] = t
	return t
}

func (s *oneStep) send(ctx context.Context) error {
	if len(s.order) == 0 {
		return nil
	}
	cat, ok := catalog.As[catalog.TransactionalCatalog](s.Catalog)
	if !ok {
		return errNoOneStep
	}
	commits := make([]table.TableCommit, len(s.order))
	for i, key := range s.order {
		commits[i] = *s.changes[key]
	}
	err := cat.CommitTransaction(ctx, commits)
	if s.unknownRequest(ctx, err) {
		return fmt.Errorf("%w: %w", errNoOneStep, err)
	}
	return err
}

// unknownRequest reports whether the server does not know a commit of several tables. Not every server says so when it is
// asked what it can do: some answer 404, 405 or 501 to the request itself. Such an answer means that nothing was changed.
func (s *oneStep) unknownRequest(ctx context.Context, err error) bool {
	switch {
	case errors.Is(err, iceberg.ErrNotImplemented):
		return true
	case errors.Is(err, catalog.ErrNoSuchTable): // or one of the tables is really gone
		for _, key := range s.order {
			if _, err := s.LoadTable(ctx, s.changes[key].Identifier); err != nil {
				return false
			}
		}
		return true
	}
	return refusedForm(err)
}

// refusedForm: a 400, 405 or 422, but no conflict, no missing right and no failure of the server.
func refusedForm(err error) bool {
	if errors.Is(err, rest.ErrBadRequest) {
		return true
	}
	for _, other := range []error{rest.ErrForbidden, rest.ErrUnauthorized, rest.ErrAuthorizationExpired, rest.ErrServiceUnavailable, rest.ErrServerError,
		rest.ErrCommitStateUnknown, rest.ErrOAuthError, table.ErrCommitFailed} {
		if errors.Is(err, other) {
			return false
		}
	}
	return errors.Is(err, rest.ErrRESTError)
}

// inOneStep reports whether changes have to wait for the end of their transaction.
func (w *Writer) inOneStep() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.settings.OneStep && !w.noOneStep
}

// commitOneStep makes the changes of all jobs visible together. When another writer changed one of the tables first,
// nothing was written, and all of them are staged again on the newest state.
func commitOneStep(ctx context.Context, w *Writer, jobs []*job, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	inCommit.Add(1)
	defer inCommit.Add(-1)
	t0 := time.Now()
	for attempt := 0; ; attempt++ {
		w.step = &oneStep{Catalog: w.catalog(), changes: map[string]*table.TableCommit{}, tables: map[string]*table.Table{}}
		step := w.step
		err := w.stage(ctx, jobs)
		w.step = nil
		if err == nil {
			err = step.send(ctx)
		}
		if err == nil {
			w.reload(ctx, step)
			events := 0
			for _, j := range jobs {
				for _, p := range j.prepared {
					events += p.NEvents
				}
			}
			totEvents.Add(int64(events))
			totCommits.Add(1)
			totCommitNs.Add(time.Since(t0).Nanoseconds())
			return nil
		}
		for key := range step.tables {
			w.forgetVectors(key)
			w.forgetTable(key)
		}
		if errors.Is(err, errNoOneStep) || attempt >= 9 || !lostRace(err) {
			return fmt.Errorf("commit %d tables in one step: %w", len(step.order), err)
		}
		time.Sleep(rand.N(time.Duration(attempt+1) * 20 * time.Millisecond))
	}
}

func (w *Writer) stage(ctx context.Context, jobs []*job) error {
	for _, j := range jobs {
		for _, p := range j.prepared {
			if _, err := w.Commit(ctx, p, j.Safe); err != nil {
				return fmt.Errorf("%s.%s: %w", p.NS, p.Name, err)
			}
		}
	}
	return nil
}

// reload gets the tables as the catalog wrote them. One that cannot be read now is read when it is needed.
func (w *Writer) reload(ctx context.Context, step *oneStep) {
	var g errgroup.Group
	g.SetLimit(8)
	for _, key := range step.order {
		w.forgetTable(key)
		g.Go(func() error {
			t, err := step.LoadTable(ctx, step.changes[key].Identifier)
			if err != nil {
				log.Printf("%s: read again after a commit: %v", key, err)
				return nil
			}
			w.mu.Lock()
			w.tables[key] = t
			w.mu.Unlock()
			return nil
		})
	}
	_ = g.Wait()
}

func (w *Writer) forgetTable(key string) {
	w.mu.Lock()
	delete(w.tables, key)
	w.mu.Unlock()
}

// forgetVectors: the index was brought up to date with a commit that did not happen.
func (w *Writer) forgetVectors(key string) {
	v := w.vectors[key]
	if v == nil || v.index == nil {
		return
	}
	v.index.mu.Lock()
	v.index.forgetKeys(func(*indexedFile) bool { return true })
	v.index.mu.Unlock()
	delete(w.vectors, key)
}

// beforeStep notes what the lake is about to show. After a crash it must not show less (together.floor), and by then nobody
// may know whether the commit worked.
func (s *stream) beforeStep(ctx context.Context, cut Mark) error {
	state, _ := guardKeys(s.conn)
	if err := s.rdb.HSet(ctx, state, "cut", cut.String()).Err(); err != nil {
		return fmt.Errorf("note the step in Redis: %w", err)
	}
	return nil
}

// giveUpOneStep goes on with one commit per table until the settings are read again.
func (s *stream) giveUpOneStep(w *Writer) {
	w.mu.Lock()
	w.noOneStep = true
	w.mu.Unlock()
	s.alerts.raise("sink_one_step", "warning", "Tables cannot be changed in one step",
		"This connection is set to show the changes of one transaction in all tables at once, but the catalog of its destination has no such commit. The tables are written one after another, so for a moment one can be ahead of another. Nothing is lost.", 1)
}
