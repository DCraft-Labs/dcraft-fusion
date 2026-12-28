package upkeep

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/worker"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
)

// A table can be kept with every version of its rows. The sink appends all changes to <table>_changes
// (cdc-sink-go/history.go explains that table and its marks). This job turns them into <table>_history, which has the
// columns of the table and these:
//
//	_valid_from, _valid_to  when the row looked like this, by the commit times of the source. _valid_to is empty for the current version
//	_is_current             whether it is the current version
//	_change_op              what made the version: I insert, U update, L read by a load, S it was there when the history began
//	_change_order           sorts versions of one row that have the same times
//
// Every commit moves the history from one moment of the change stream to a later one, which the table property upToProperty
// names, so readers never see half of a change. Changes up to it are removed from <table>_changes afterwards. A job that dies
// in between, or a sink that writes the same changes twice, does no harm: what is not after that moment is skipped.
//
// Memory does not depend on the size of the table: a pass takes at most passRows changes and reads the keys of the
// current versions as a stream.
const (
	jobHistory = "history"

	changesSuffix = lake.ChangesSuffix
	historySuffix = lake.HistorySuffix
	markProperty  = "dcraft.mark."
	reloadFrom    = "dcraft.changes-reload"
	upToProperty  = "dcraft.history-up-to"
	timeProperty  = "dcraft.history-time" // of the newest change in the history, in milliseconds
	seedProperty  = "dcraft.history-seed" // "<place of the mark> <files done> <fresh>"

	opColumn    = lake.ChangeOp
	atColumn    = lake.ChangeAt
	orderColumn = lake.ChangeOrder
	fromColumn  = lake.ValidFrom
	toColumn    = lake.ValidTo
	nowColumn   = lake.IsCurrent
)

var (
	passRows    int64 = 4_000_000 // about 100 bytes of memory each
	historyTime       = 10 * time.Minute
)

type historyResult struct {
	Changes  int64    `json:"changes"`
	Versions int64    `json:"versions_added"`
	Closed   int64    `json:"versions_closed"`
	Passes   int      `json:"passes"`
	Current  int64    `json:"current_rows"`
	UpTo     int64    `json:"up_to_ms,omitempty"` // time of the newest change that is in the history
	More     bool     `json:"more"`               // changes are left: run again
	Notes    []string `json:"notes,omitempty"`
}

type versions struct {
	job           *contract.Job
	changes, hist *lake.Table
	base          func(context.Context) (*lake.Table, error) // the table itself
	keys          []string
	hash          lake.Hasher
	upTo          string
	res           *historyResult
}

// mark is a moment that concerns the whole table.
type mark struct {
	at       string // place in the stream, see place
	property string
	At       int64  `json:"at"`
	From     string `json:"from"`
	lake.Snapshot
}

func (m *mark) kind() byte    { return m.at[len(m.at)-1] }
func (m *mark) order() string { return m.at[:len(m.at)-2] }

// before is the place after all changes that come before the mark.
func (m *mark) before() string { return m.order() + "!" }

// place makes orders of changes and of marks comparable: a mark comes before the change with the same order.
func place(order string) string { return order + "~" }

func (h *handlers) keepHistory(ctx context.Context, job *contract.Job) (any, error) {
	if job.TableRef == nil || job.DestinationID == nil || !strings.HasSuffix(*job.TableRef, historySuffix) {
		return nil, permanentf("the job names no history table")
	}
	ref := strings.TrimSuffix(*job.TableRef, historySuffix)
	open := func(name string) func(context.Context) (*lake.Table, error) {
		return func(ctx context.Context) (*lake.Table, error) { return h.lake.Table(ctx, *job.DestinationID, name) }
	}
	res := &historyResult{}
	changes, err := open(ref + changesSuffix)(ctx)
	if errors.Is(err, lake.ErrNoTable) {
		res.Notes = append(res.Notes, "nothing has changed since the history was switched on")
		return res, nil
	}
	if err != nil {
		return nil, err
	}
	if changes.Settings.CleansItself() {
		return nil, permanentf("this catalog (%s) merges files by itself, so the changes in them lose their order", changes.Settings.Catalog)
	}
	v := &versions{job: job, changes: changes, base: open(ref), hash: lake.NewHasher(), res: res}
	if v.hist, err = open(ref + historySuffix)(ctx); errors.Is(err, lake.ErrNoTable) {
		v.hist, err = createHistory(ctx, changes)
	}
	if err != nil {
		return nil, err
	}
	if err := v.run(ctx); err != nil {
		return res, err
	}
	return res, h.trimChanges(ctx, v)
}

// run applies changes and marks in the order of the stream until none are left or the time is over.
func (v *versions) run(ctx context.Context) error {
	for _, id := range v.changes.Schema().IdentifierFieldIDs {
		if f, ok := v.changes.Schema().FindFieldByID(id); ok {
			v.keys = append(v.keys, f.Name)
		}
	}
	if len(v.keys) == 0 {
		return permanentf("the table of changes has no key")
	}
	if err := v.dropApplied(ctx); err != nil { // a job that died may have left some
		return err
	}
	start := time.Now()
	for budget := passRows; ; {
		if err := v.adoptColumns(ctx); err != nil {
			return err
		}
		v.upTo = v.hist.Properties()[upToProperty]
		todo, err := v.next(ctx, budget)
		if err != nil {
			return err
		}
		if todo == nil {
			break
		}
		if time.Since(start) > historyTime {
			v.res.More = true
			break
		}
		before := v.upTo
		if err := v.apply(ctx, todo); err != nil {
			return err
		}
		v.res.Passes++
		if err := v.dropApplied(ctx); err != nil {
			return err
		}
		if budget = passRows; v.hist.Properties()[upToProperty] == before && todo.mark == nil {
			budget = 2 * todo.rows // the files overlap: take more of them at a time
		}
	}
	files, _, err := v.hist.Files(ctx)
	if err != nil {
		return err
	}
	for _, e := range files.Data {
		if v.hist.HasCurrent(e.DataFile()) {
			v.res.Current += e.DataFile().Count()
		}
	}
	for _, list := range files.PerFile {
		for _, d := range list {
			v.res.Current -= d.Count()
		}
	}
	v.res.UpTo, _ = strconv.ParseInt(v.hist.Properties()[timeProperty], 10, 64)
	return nil
}

// work is one pass: changes from some files, or a mark.
type work struct {
	files []*changeFile
	upTo  string // changes before this place
	rows  int64
	mark  *mark
	last  bool // no changes are left after it
}

// changeFile is a data file with changes. Its orders lie between low and high.
type changeFile struct {
	task      table.FileScanTask
	low, high string
}

func (v *versions) changeFiles(ctx context.Context) ([]*changeFile, error) {
	files, _, err := v.changes.Files(ctx)
	if err != nil {
		return nil, err
	}
	if len(files.Equality) > 0 {
		return nil, permanentf("something else wrote equality deletes to the table of changes")
	}
	field, ok := v.changes.Schema().FindFieldByName(orderColumn)
	if !ok {
		return nil, permanentf("the table of changes has no column %s", orderColumn)
	}
	var out []*changeFile
	for _, task := range files.Tasks() {
		low, high := task.File.LowerBoundValues()[field.ID], task.File.UpperBoundValues()[field.ID]
		if len(low) == 0 || len(high) == 0 {
			return nil, permanentf("a file in the table of changes does not tell which changes it holds")
		}
		out = append(out, &changeFile{task: task, low: string(low), high: string(high)})
	}
	slices.SortFunc(out, func(a, b *changeFile) int { return cmp.Compare(a.low, b.low) })
	return out, nil
}

func (v *versions) marks() (out []*mark, err error) {
	for k, raw := range v.changes.Properties() {
		at, ok := strings.CutPrefix(k, markProperty)
		if !ok || raw == "" {
			continue
		}
		m := &mark{at: at, property: k}
		if err := json.Unmarshal([]byte(raw), m); err != nil || !strings.HasSuffix(at, ".s") && !strings.HasSuffix(at, ".t") && !strings.HasSuffix(at, ".r") {
			return nil, permanentf("the property %s of the table of changes cannot be read", k)
		}
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b *mark) int { return cmp.Compare(a.at, b.at) })
	return out, nil
}

// next chooses what to do. Nil: everything is done.
func (v *versions) next(ctx context.Context, budget int64) (*work, error) {
	files, err := v.changeFiles(ctx)
	if err != nil {
		return nil, err
	}
	marks, err := v.marks()
	if err != nil {
		return nil, err
	}
	marks = slices.DeleteFunc(marks, func(m *mark) bool { return m.at <= v.upTo })
	files = slices.DeleteFunc(files, func(f *changeFile) bool { return place(f.high) <= v.upTo })
	w := &work{}
	limit := "~"
	if len(marks) > 0 {
		if limit = marks[0].before(); v.upTo >= limit {
			return &work{mark: marks[0], last: len(marks) == 1 && len(files) == 0}, nil
		}
	}
	w.upTo, w.last = limit, len(marks) == 0
	for _, f := range files {
		if place(f.low) >= w.upTo {
			w.last = false
			break
		}
		if n := f.task.File.Count(); w.rows > 0 && w.rows+n > budget {
			w.upTo, w.last = f.low, false
			break
		}
		w.files, w.rows = append(w.files, f), w.rows+f.task.File.Count()
	}
	if len(w.files) > 0 {
		if w.last {
			w.upTo = ""
			for _, f := range w.files {
				w.upTo = max(w.upTo, place(f.high))
			}
		}
		return w, nil
	}
	if len(marks) > 0 {
		return &work{mark: marks[0], last: len(marks) == 1 && len(files) == 0}, nil
	}
	return nil, nil
}

func (v *versions) apply(ctx context.Context, w *work) error {
	if w.mark == nil {
		p, err := v.changesPass(ctx, w)
		if err != nil {
			return err
		}
		return v.commit(ctx, p)
	}
	m := w.mark
	switch m.kind() {
	case 't':
		return v.closeUpTo(ctx, m, nil, w.last)
	case 'r':
		return v.reloaded(ctx, m, w.last)
	default:
		return v.begin(ctx, m, w.last)
	}
}

// reloaded closes the versions of rows that a complete reload did not find.
func (v *versions) reloaded(ctx context.Context, m *mark, last bool) error {
	files, err := v.changeFiles(ctx)
	if err != nil {
		return err
	}
	files = slices.DeleteFunc(files, func(f *changeFile) bool { return f.high < m.From || place(f.low) > m.at })
	seen := &keySet{t: v.changes, within: func(order string) bool { return order >= m.From && place(order) < m.at }}
	for _, f := range files {
		seen.tasks = append(seen.tasks, f.task)
	}
	return v.closeUpTo(ctx, m, seen, last)
}

func (v *versions) closeUpTo(ctx context.Context, m *mark, keep *keySet, last bool) error {
	p, err := v.closeAll(ctx, m.At, keep)
	if err != nil {
		return err
	}
	p.upTo, p.last = m.at, last
	return v.commit(ctx, p)
}

// dropApplied removes changes that are in the history. Those of an unfinished reload stay until it is complete:
// they tell which rows the source still has.
func (v *versions) dropApplied(ctx context.Context) error {
	upTo := v.hist.Properties()[upToProperty]
	changes, err := v.changes.Commit(ctx, func(ctx context.Context, now *lake.Table, tx *table.Transaction) error {
		look := &versions{changes: now}
		files, err := look.changeFiles(ctx)
		if err != nil {
			return err
		}
		marks, err := look.marks()
		if err != nil {
			return err
		}
		keep := "~"
		if _, from, _ := strings.Cut(now.Properties()[reloadFrom], " "); from != "" && from != "done" {
			keep = from
		}
		var gone []string
		for _, m := range marks {
			if m.at <= upTo {
				gone = append(gone, m.property)
			} else if m.From != "" {
				keep = min(keep, m.From)
			}
		}
		var old []iceberg.DataFile
		for _, f := range files {
			if place(f.high) <= upTo && f.high < keep {
				old = append(append(old, f.task.File), f.task.DeleteFiles...)
			}
		}
		if len(old)+len(gone) == 0 {
			return lake.ErrNothingToCommit
		}
		if len(gone) > 0 {
			if err := tx.RemoveProperties(gone); err != nil {
				return err
			}
		}
		if len(old) == 0 {
			return nil
		}
		rewrite, listed := tx.NewRewrite(now.Stamp(v.job)), map[string]bool{}
		for _, f := range old {
			if !listed[f.FilePath()] {
				listed[f.FilePath()] = true
				rewrite.DeleteFile(f)
			}
		}
		return rewrite.Commit(ctx)
	})
	if err != nil {
		return fmt.Errorf("remove changes that are in the history: %w", err)
	}
	v.changes = changes
	return nil
}

// trimChanges drops the old snapshots of the table of changes, and with them the files of changes that were used.
func (h *handlers) trimChanges(ctx context.Context, v *versions) error {
	if v.changes.Settings.Catalog == "nessie" || len(v.changes.Metadata().Snapshots()) < trimFrom {
		return nil
	}
	_, err := v.changes.Commit(ctx, func(ctx context.Context, now *lake.Table, tx *table.Transaction) error {
		if at := now.Position(); at != nil && !contains(now.Properties(), at) {
			if err := tx.SetProperties(at); err != nil {
				return err
			}
		}
		return tx.ExpireSnapshotsWithContext(ctx, table.WithOlderThan(time.Hour), table.WithRetainLast(2))
	})
	if err != nil {
		return fmt.Errorf("drop old snapshots of the changes: %w", err)
	}
	return nil
}

const trimFrom = 50

var errSeedGone = worker.Permanent(errors.New("the files of the table from the moment the history was switched on are gone, so its beginning cannot be written: switch the history off and on again"))
