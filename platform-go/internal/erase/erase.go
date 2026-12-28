// Package erase removes people from the lake and proves it (#3).
//
// A delete marker is not erasure: the row stays in the old file. An erase job therefore
//  1. rewrites every live file that holds the person, without their rows;
//  2. drops the manifest entries that still describe the old files;
//  3. expires exactly the snapshots that refer to those files, which ends time travel to them;
//  4. deletes the old files.
//
// It keeps no state of its own. A job that starts again looks at the table afresh.
package erase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"runtime/debug"
	"strconv"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/worker"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
)

const (
	advanceEvery = 20 * time.Second
	maxRounds    = 6 // other writers may commit between our steps
)

// Register adds this package's job handlers and starts moving open erasure requests on.
func Register(w *worker.Worker) {
	e := &eraser{cp: w.CP, lake: lake.New(w.CP)}
	w.Handle(contract.JobErase, e.guarded(e.erase))
	w.Handle(contract.JobVerifyErase, e.guarded(e.verify))
	go advance(context.Background(), w.CP)
}

// advance makes the control plane take the next step of every open erasure request.
func advance(ctx context.Context, c *cp.Client) {
	for failed := false; ; time.Sleep(advanceEvery) {
		_, err := c.Do(ctx, http.MethodPost, "/privacy/advance", nil, nil, nil)
		if err != nil && !failed {
			slog.Error("erasure requests are not moving on", "err", err)
		}
		failed = err != nil
	}
}

type eraser struct {
	cp   *cp.Client
	lake *lake.Lake
}

// task is one job on one table.
type task struct {
	*eraser
	job   *contract.Job
	who   *people
	table *lake.Table
	fs    iceio.IO
	col   *column
	files *reader
	inv   *inventory
	rows  *lake.Rows // of the files that dirtyTasks returned
}

// guarded fetches the people and keeps their values out of every error and panic.
func (e *eraser) guarded(run func(context.Context, *task) (any, error)) worker.Handler {
	return func(ctx context.Context, job *contract.Job) (result any, err error) {
		var who *people
		defer func() {
			if r := recover(); r != nil {
				result, err = nil, fmt.Errorf("panic: %v\n%s", r, debug.Stack())
			}
			err = who.hide(err)
		}()
		if who, err = fetchPeople(ctx, e.cp, job); err != nil {
			return nil, err
		}
		copies, err := e.copies(ctx, job)
		if err != nil {
			return nil, err
		}
		done := map[string]any{}
		for _, own := range copies {
			if done[*own.TableRef], err = e.one(ctx, own, who, run); err != nil {
				return nil, fmt.Errorf("%s: %w", *own.TableRef, err)
			}
		}
		if result, err = e.one(ctx, job, who, run); err != nil {
			return nil, err
		}
		return withCopies(result, done)
	}
}

func (e *eraser) one(ctx context.Context, job *contract.Job, who *people, run func(context.Context, *task) (any, error)) (any, error) {
	t := &task{eraser: e, job: job, who: who}
	var err error
	t.table, err = e.lake.ForJob(ctx, job)
	if errors.Is(err, lake.ErrNoTable) {
		// Never loaded, or dropped. The certificate says that files of a dropped table were not checked.
		return map[string]any{"found": 0, "rows_removed": 0, "table_missing": true, "folder_listed": false, "requests": who.requests(nil)}, nil
	}
	if err != nil {
		return nil, err
	}
	if t.fs, err = t.table.FS(ctx); err != nil {
		return nil, err
	}
	if _, ok := t.table.Metadata().CurrentSchema().FindFieldByNameCaseInsensitive(who.column); !ok && who.maybeMissing {
		return map[string]any{"found": 0, "rows_removed": 0, "nothing_encrypted": true, "folder_listed": true, "requests": who.requests(nil)}, nil
	}
	if t.col, err = findColumn(t.table.Metadata(), who.column); err != nil {
		return nil, err
	}
	t.files, t.inv = newReader(t.fs, who, t.col), newInventory(t.fs, who, t.col)
	return run(ctx, t)
}

// stillAllowed asks again whether a legal hold or a closed request forbids the erasure.
func (t *task) stillAllowed(ctx context.Context) error {
	now, err := fetchPeople(ctx, t.cp, t.job)
	if err == nil && !now.same(t.who) {
		// A hold protects one of several people now. The next attempt goes on without them.
		return errors.New("the job is no longer about the same people, so it starts again")
	}
	return err
}

// record writes a step to the ledger, once for every request that shares this job.
func (t *task) record(ctx context.Context, action string, facts map[string]any) error {
	return t.recordRows(ctx, action, nil, facts)
}

// recordRows also says how many of the rows belonged to each request.
func (t *task) recordRows(ctx context.Context, action string, rows map[int]int64, facts map[string]any) error {
	var failed error
	requests := t.who.requests(rows)
	for id, n := range requests {
		own := maps.Clone(facts)
		if rows != nil {
			own["rows"] = n
		}
		if len(requests) > 1 {
			own["requests_in_this_rewrite"] = len(requests)
		}
		failed = errors.Join(failed, Record(ctx, t.cp, t.job, id, action, own))
	}
	return failed
}

func (t *task) reload(ctx context.Context) (err error) {
	t.table, err = t.table.Reload(ctx)
	return err
}

// outcome is the job result. It must not name the person: no values, no folder names.
type outcome struct {
	RowsRemoved      int64             `json:"rows_removed"`
	FilesRewritten   int               `json:"files_rewritten"`
	DeletesRewritten int               `json:"delete_files_rewritten"`
	SnapshotsExpired []string          `json:"snapshots_expired"`
	OldestExpired    *time.Time        `json:"oldest_expired,omitempty"`
	NewestExpired    *time.Time        `json:"newest_expired,omitempty"`
	RefsRemoved      []string          `json:"refs_removed"`
	FilesDeleted     int               `json:"files_deleted"`
	ManifestsDeleted int               `json:"manifests_deleted"`
	FolderListed     bool              `json:"folder_listed"`
	FolderUnreadable int               `json:"folder_unreadable"`
	Position         map[string]string `json:"position,omitempty"`
	Requests         map[string]int64  `json:"requests"` // rows removed for each
}

// erase does the whole work for one table.
func (e *eraser) erase(ctx context.Context, t *task) (any, error) {
	md := t.table.Metadata()
	// Nessie says this of every table, because other branches may use the files. refuseNessieRefs looks at those.
	if !table.IsGCEnabled(md.Properties()) && t.table.Settings.Catalog != "nessie" {
		return nil, worker.Permanent(errors.New("the table has gc.enabled=false, so its files may belong to other tables and must not be deleted"))
	}
	if t.table.Settings.Catalog == "nessie" && !t.table.Settings.HasKeys() {
		return nil, worker.Permanent(errors.New("nothing was changed: old files can only be found by listing the table's folder, and Nessie does not sign " +
			"that request. Enter storage keys or a role for this destination and start the erasure again"))
	}
	out := &outcome{SnapshotsExpired: []string{}, RefsRemoved: []string{}, Requests: t.who.requests(nil)}
	if at := t.table.Position(); at != nil {
		out.Position = map[string]string{"epoch": at[contract.SummaryEpoch], "pos": at[contract.SummarySafePos]}
	}
	if err := t.refuseRefs(ctx); err != nil {
		return nil, err
	}
	if _, err := t.refuseNessieRefs(ctx); err != nil {
		return nil, err
	}
	for round := 0; ; round++ {
		if round == maxRounds {
			return nil, errors.New("other writers kept bringing the old files back")
		}
		if err := t.rewriteData(ctx, out); err != nil {
			return nil, err
		}
		if err := t.rewriteDeletes(ctx, out); err != nil {
			return nil, err
		}
		if err := t.dropTombstones(ctx); err != nil {
			return nil, err
		}
		if t.table.Settings.CleansItself() {
			return out, t.waitForCatalog(ctx)
		}
		done, err := t.expire(ctx, out)
		if err != nil {
			return nil, err
		}
		if done {
			break
		}
	}
	return out, t.deleteFiles(ctx, out)
}

func ids(list []int64) []string {
	out := make([]string, len(list))
	for i, id := range list {
		out[i] = strconv.FormatInt(id, 10) // too large for a JSON number in a browser
	}
	return out
}
