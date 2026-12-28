package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
	"github.com/redis/go-redis/v9"
)

// A reload must leave a table equal to its source, so rows that no longer exist there have to go. Between the table's
// snapshot_begin with "reload": true and snapshot_complete every living row is written again, by the load or by a live
// change. So a row that was written before the reload is either replaced or dead, and at the end all data files from
// before it can go.
//
// "Before" is a data sequence number: the newest one the table had just before the first row of the reload was
// committed. It is kept in the table property reloadProperty, so everybody who rewrites files can see it. Upkeep and
// erase never put rows from both sides of it into one file, and give rewritten old files a number that is not above it.
//
// The rule is to keep too much rather than remove too much:
//   - The mark does not move up while a reload is unfinished, also when the reload is restarted or asked for again: rows
//     that were loaded before the restart may not come a second time. Only a snapshot_begin of a higher epoch moves it,
//     because the source then sends every row again.
//   - Nothing is removed without snapshot_complete, and only from tables that a snapshot_begin named. Another table may be
//     in the middle of its first load, with rows from before this reload that do not come again.
//   - Nothing is removed from a table that missed rows (dead letters, lost entries) or that several connections fill.
//     People are told instead.
//
// The state is stored like the guards (guards.go): with the acknowledgement of the batch it comes from.
//
//	fusion:sink:guard:<conn>  "reload:<table>": entry ID and epoch of its snapshot_begin, and "keep"; "reload_lost"
type reloads struct {
	tables map[string]reloading // by lake table
	stored []string             // their fields in Redis
}

type reloading struct {
	id    string
	epoch uint64
	keep  bool // rows could not be written: the old ones stay

	resumed bool     // the mark was there already, so rows of this reload may be older than what this process knows
	fresh   []string // delete files that can go with the old rows (firstwrites.go)
}

const reloadProperty = "dcraft.reload" // "<id> <sequence number>", or "<id> done"

// targetsOf are the tables that messages for one table end up in: the table itself and those split off from it.
func targetsOf(name, schema, steps string) []string {
	names := []string{name}
	parsed, _ := ParseSteps(steps)
	for _, c := range childSpecs(parsed) {
		names = append(names, schema+"."+c.Table)
	}
	return names
}

// before marks tables whose reload begins with this batch.
func (r *reloads) before(ctx context.Context, w *Writer, b *Batch) error {
	if len(b.Reload) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, w.cfg.StepTimeout)
	defer cancel()
	for name, t := range b.Reload {
		running, again := r.tables[name]
		if again && t.epoch <= running.epoch {
			continue // sent again
		}
		var err error
		if t.resumed, err = w.markReload(ctx, name, t.id, again); err != nil {
			return fmt.Errorf("mark %s for its reload: %w", name, err)
		}
		if b.history[strings.ToLower(name)].on() {
			if err = w.markChanges(ctx, name, t.id, again); err != nil {
				return fmt.Errorf("mark the changes of %s for its reload: %w", name, err)
			}
		}
		r.tables[name] = t
	}
	return nil
}

// after notes rows that did not reach the lake, and ends the reloads with the batch that completes them.
func (r *reloads) after(ctx context.Context, w *Writer, s *stream, b *Batch) error {
	if len(r.tables) == 0 {
		return nil
	}
	for _, tb := range b.Tables {
		if len(tb.Rejected) > 0 {
			for _, name := range targetsOf(tb.name(), tb.Schema, tb.Steps) {
				if t, ok := r.tables[name]; ok {
					t.keep = true
					r.tables[name] = t
				}
			}
		}
	}
	if len(b.aside) > 0 { // it is not known for sure which tables these messages were about
		for name, t := range r.tables {
			t.keep = true
			r.tables[name] = t
		}
	}
	if !b.SnapshotComplete {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*w.cfg.StepTimeout) // it lists the files of every table
	defer cancel()
	lost, err := s.rdb.HGet(ctx, "fusion:sink:guard:"+s.conn, "reload_lost").Uint64()
	if err != nil && !errors.Is(err, redis.Nil) {
		return err
	}
	shared, err := w.sharedTables(ctx)
	if err != nil {
		return err
	}
	for name, t := range r.tables {
		keep := ""
		switch {
		case t.keep:
			keep = "some of its rows could not be written and were set aside"
		case lost >= entryOrder(t.id):
			keep = "messages were lost before they were written"
		case slices.Contains(shared, strings.ToLower(name)):
			keep = "other connections write to it too"
		}
		if h := b.history[strings.ToLower(name)]; h.on() {
			old, err := w.finishChanges(ctx, name, t.id, keep, b)
			if err != nil {
				return fmt.Errorf("finish the reload of the changes of %s: %w", name, err)
			}
			if h.Mode == "instead" {
				s.tellKept(name, old)
				continue
			}
			if keep == "" {
				s.tellKept(name+historySuffix, old)
			}
		}
		if keep, err = w.finishReload(ctx, name, t, keep, b.Safe); err != nil {
			return fmt.Errorf("finish the reload of %s: %w", name, err)
		}
		s.tellKept(name, keep)
	}
	return nil
}

func (s *stream) tellKept(name, keep string) {
	if keep == "" {
		return
	}
	s.alerts.raise("sink_reload_kept", "warning", "Rows deleted at the source may still be in "+name,
		fmt.Sprintf("The reload of %s is written, but rows from before it were not removed: %s. Solve that and reload the table again.", name, keep), 1)
}

// store adds the state to the transaction that acknowledges the batch.
func (r *reloads) store(ctx context.Context, p redis.Pipeliner, conn string, b *Batch) {
	key := "fusion:sink:guard:" + conn
	if b.SnapshotComplete && len(r.stored) > 0 {
		p.HDel(ctx, key, r.stored...)
	}
	if b.SnapshotComplete || len(r.tables) == 0 {
		return
	}
	var set []any
	for name, t := range r.tables {
		v := fmt.Sprintf("%s %d", t.id, t.epoch)
		if t.keep {
			v += " keep"
		}
		set = append(set, "reload:"+name, v)
	}
	p.HSet(ctx, key, set...)
}

// acknowledged follows a successful store.
func (r *reloads) acknowledged(b *Batch) {
	if b.SnapshotComplete {
		clear(r.tables)
	}
	r.stored = r.stored[:0]
	for name := range r.tables {
		r.stored = append(r.stored, "reload:"+name)
	}
}

func restoreReloads(saved map[string]string) *reloads {
	r := &reloads{tables: map[string]reloading{}}
	for field, v := range saved {
		if name, ok := strings.CutPrefix(field, "reload:"); ok {
			var t reloading
			v, t.keep = strings.CutSuffix(v, " keep")
			_, _ = fmt.Sscan(v, &t.id, &t.epoch)
			r.tables[name], r.stored = t, append(r.stored, field)
		}
	}
	return r
}

// reloadMark reads the property. open is false when no reload is unfinished.
func reloadMark(props iceberg.Properties) (id string, before int64, open bool) {
	id, rest, _ := strings.Cut(props[reloadProperty], " ")
	before, err := strconv.ParseInt(rest, 10, 64)
	return id, before, err == nil
}

// markReload writes down which files are from before the reload. The commit fails when somebody adds a snapshot at the
// same time, so whoever reads the table after it sees the mark, and whoever read it earlier writes files with older numbers.
// It reports whether the mark was there already.
func (w *Writer) markReload(ctx context.Context, name, reload string, anew bool) (already bool, err error) {
	err = w.changeTable(ctx, name, func(t *table.Table) ([]table.Update, error) {
		id, before, open := reloadMark(t.Properties())
		if id == reload {
			already = true
			return nil, nil // marked before a restart, or even finished
		}
		if !open || anew {
			before = t.Metadata().LastSequenceNumber()
		}
		props := iceberg.Properties{reloadProperty: fmt.Sprintf("%s %d", reload, before)}
		if t.Properties()[replacedBy] != "" {
			props[replacedBy] = "" // it is written again, and right at the end of the reload
		}
		return []table.Update{table.NewSetPropertiesUpdate(props)}, nil
	})
	return already, err
}

// changeTable commits updates that depend on the table being exactly as it was loaded.
func (w *Writer) changeTable(ctx context.Context, name string, change func(*table.Table) ([]table.Update, error)) error {
	ns, tbl, _ := strings.Cut(name, ".")
	for attempt := 0; ; attempt++ {
		w.forget(ns, tbl)
		t, err := w.loadOrCreate(ctx, ns, tbl, nil, "")
		if errors.Is(err, errNoTable) {
			return nil
		}
		if err != nil {
			return err
		}
		updates, err := change(t)
		if err != nil || len(updates) == 0 {
			return err
		}
		var at *int64
		if snap := t.CurrentSnapshot(); snap != nil {
			at = &snap.SnapshotID
		}
		_, _, err = w.catalog().CommitTable(ctx, t.Identifier(),
			[]table.Requirement{table.AssertTableUUID(t.Metadata().TableUUID()), table.AssertRefSnapshotID(table.MainBranch, at)}, updates)
		w.forget(ns, tbl)
		if err == nil || attempt >= 19 || !lostRace(err) {
			return err
		}
		time.Sleep(rand.N(time.Duration(attempt+1) * 20 * time.Millisecond))
	}
}

// alone reports whether every snapshot since the reload began came from this connection or from our own upkeep. Another
// program may have merged old rows into files that look new. Each of our commits carries a mark in its summary only if the
// one before it did, so the newest snapshot answers for all: a catalog such as Nessie shows no older ones.
func (w *Writer) alone(t *table.Table, before int64) bool {
	snap := t.CurrentSnapshot()
	if snap == nil || snap.SequenceNumber <= before {
		return true
	}
	if snap.Summary == nil {
		return false
	}
	at, conn, _ := strings.Cut(snap.Summary.Properties[reloadProperty], " ")
	return at == strconv.FormatInt(before, 10) && (conn == "" || conn == w.conn)
}

// finishReload removes the files from before the reload, unless keep says why not, and closes the mark in the same
// commit. It returns why rows were kept.
func (w *Writer) finishReload(ctx context.Context, name string, r reloading, keep string, at Mark) (string, error) {
	reload := r.id
	ns, tbl, _ := strings.Cut(name, ".")
	files, rows := 0, int64(0)
	var deletes []iceberg.DataFile
	w.forget(ns, tbl)
	_, err := w.commit(ctx, &Prepared{NS: ns, Name: tbl}, func(t *table.Table, tx *table.Transaction) error {
		id, before, open := reloadMark(t.Properties())
		if id != reload || !open {
			return errNothingToDo // already finished, before a restart
		}
		if err := tx.SetProperties(iceberg.Properties{reloadProperty: reload + " done"}); err != nil {
			return err
		}
		if keep == "" && !w.alone(t, before) {
			keep = "something else wrote to it during the reload, so old and new rows cannot be told apart"
		}
		if keep != "" || t.CurrentSnapshot() == nil {
			return nil
		}
		old, err := filesUpTo(ctx, t, before)
		if err != nil {
			return err
		}
		if deletes, err = deadAfter(ctx, t, before, r.fresh); err != nil || len(old)+len(deletes) == 0 {
			return err
		}
		files, rows = len(old), 0
		for _, df := range old {
			rows += df.Count()
		}
		gone := tx.NewRewrite(w.summary(t, at))
		for _, df := range append(old, deletes...) {
			gone.DeleteFile(df)
		}
		return gone.Commit(ctx)
	})
	if errors.Is(err, errNoTable) {
		return "", nil
	}
	if err == nil && files+len(deletes) > 0 {
		log.Printf("%s: reload finished; %d files from before it were removed (they held %d rows, most of them replaced), and %d delete files", name, files, rows, len(deletes))
	}
	return keep, err
}

// filesUpTo lists the data files whose rows are not newer than a sequence number.
func filesUpTo(ctx context.Context, t *table.Table, seq int64) (out []iceberg.DataFile, err error) {
	store, err := t.FS(ctx)
	if err != nil {
		return nil, err
	}
	manifests, err := t.CurrentSnapshot().Manifests(ctx, store)
	if err != nil {
		return nil, err
	}
	for _, m := range manifests {
		if m.ManifestContent() != iceberg.ManifestContentData {
			continue
		}
		for e, err := range m.Entries(ctx, store, true) {
			if err != nil {
				return nil, err
			}
			if e.DataSequenceNumber() <= seq {
				out = append(out, e.DataFile())
			}
		}
	}
	return out, nil
}

// sharedTables asks the control plane which lake tables this connection does not fill alone.
func (w *Writer) sharedTables(ctx context.Context) ([]string, error) {
	s, err := loadSettings(ctx, w.cfg, w.cp, w.conn)
	if err == nil {
		w.choose(s) // the control plane now counts on it
	}
	return s.SharedTables, err
}
