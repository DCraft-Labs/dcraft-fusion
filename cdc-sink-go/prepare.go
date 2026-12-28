package main

// Prepare = everything for one table batch that can run in parallel BEFORE the ordered commit: compaction, Arrow
// conversion, optional DuckDB transformation, schema creation/drift, and writing Parquet data files + equality-delete
// files. Two paths: direct (no transform steps: documents -> table schema) and transformed (prepare_transformed.go).

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
	"github.com/valyala/fastjson"
)

// Prepared is one table's files ready to be committed in one snapshot.
type Prepared struct {
	NS, Name string
	Truncate bool // empty the table first
	DataFs   []iceberg.DataFile
	EqFs     []iceberg.DataFile
	Fresh    []iceberg.DataFile // more equality deletes: only rows from before the running reload need them
	Changed  *changedKeys       // on v3 tables instead of EqFs: the commit finds the old rows and writes deletion vectors
	Of       string             // these are the changes of that table (history.go)
	Run      int64              // History.Run
	Order    string             // of the first change, or of the message that emptied the table
	Instead  bool               // the table itself is not written
	NEvents  int                // events accounted to this table's batch (parent only)
}

type transformerFn func() (*Transformer, error) // a new, locked engine for one run

// Prepare writes the files of one table batch. Messages and rows that cannot be used end up in tb.Rejected and the
// rest is prepared without them, so only problems worth trying again (network, catalog) come back as an error.
func (w *Writer) Prepare(ctx context.Context, tb *TableBatch, trf transformerFn) ([]*Prepared, error) {
	tb.Rejected, tb.Misfits = nil, nil
	events := tb.Events
	for {
		// Rows set aside by the last round are found again by this one.
		tb.Rejected = slices.DeleteFunc(tb.Rejected, func(r Rejected) bool { return len(r.Rows) > 0 })
		out, err := w.prepare(ctx, tb, events, trf)
		var bad *badMessage
		if err == nil {
			return w.truncated(ctx, tb, out)
		}
		if !errors.As(err, &bad) {
			return nil, err
		}
		if len(events) == 0 {
			return nil, err // nothing left to blame
		}
		tasks := map[int32]string{bad.task: reasonOf(err)}
		if bad.task == anyTask {
			if tasks, err = w.findBad(ctx, tb, events, trf, reasonOf(err)); err != nil {
				return nil, err
			}
		}
		for t, reason := range tasks {
			tb.Rejected = append(tb.Rejected, Rejected{Task: t, Reason: reason})
		}
		events = slices.DeleteFunc(slices.Clone(events), func(e Event) bool { _, hit := tasks[e.Task]; return hit })
	}
}

// findBad tries the messages of a failing batch one by one, without writing files. When each one is fine alone, the
// combination is the problem and all of them are to blame.
func (w *Writer) findBad(ctx context.Context, tb *TableBatch, events []Event, trf transformerFn, reason string) (map[int32]string, error) {
	byTask := map[int32][]Event{}
	for _, e := range events {
		byTask[e.Task] = append(byTask[e.Task], e)
	}
	out := map[int32]string{}
	if len(byTask) > 1 {
		for t, evs := range byTask {
			one := *tb
			one.dry, one.Rejected = true, nil
			_, err := w.prepare(ctx, &one, evs, trf)
			var bad *badMessage
			if errors.As(err, &bad) {
				out[t] = reasonOf(err)
			} else if err != nil {
				return nil, err
			}
		}
	}
	if len(out) == 0 {
		for t := range byTask {
			out[t] = reason
		}
	}
	return out, nil
}

func (w *Writer) prepare(ctx context.Context, tb *TableBatch, events []Event, trf transformerFn) ([]*Prepared, error) {
	if len(events) == 0 {
		return nil, nil
	}
	evs := Compact(events)
	steps, err := ParseSteps(tb.Steps)
	if err != nil {
		return nil, &badMessage{task: anyTask, err: errors.New("its transform_steps cannot be read")}
	}
	direct := len(steps) == 0 && tb.Seal == nil // the one decision for the table and its history: nothing changes the rows on their way
	var changes []*Prepared                     // before the table itself, so that the first of them can note its state
	if tb.history.on() && !tb.dry {
		p, err := w.prepareChanges(ctx, tb, events, direct, steps, trf)
		if err != nil {
			return nil, err
		}
		if p != nil {
			changes = append(changes, p)
		}
		if tb.history.Mode == "instead" {
			if p != nil {
				p.NEvents = len(tb.Events)
			}
			return changes, nil
		}
	}
	var out []*Prepared
	if direct {
		out, err = w.prepareDirect(ctx, tb, evs)
	} else {
		out, err = w.prepareTransformed(ctx, tb, evs, steps, trf)
	}
	return append(changes, out...), err
}

// truncated marks the table, and the tables split off from it, to be emptied before the new rows go in.
func (w *Writer) truncated(ctx context.Context, tb *TableBatch, out []*Prepared) ([]*Prepared, error) {
	if !tb.Truncate {
		return out, nil
	}
	steps, _ := ParseSteps(tb.Steps)
	names := []string{tb.Table}
	if tb.history.on() {
		if t, err := w.changesTable(ctx, tb, tb.Table+changesSuffix); err != nil {
			return nil, err
		} else if t != nil && !slices.ContainsFunc(out, func(p *Prepared) bool { return p.Of != "" }) {
			out = append([]*Prepared{{NS: tb.Schema, Name: tb.Table + changesSuffix, Of: tb.Table, Run: tb.history.Run, Instead: tb.history.Mode == "instead"}}, out...)
		}
		if len(out) > 0 && out[0].Of != "" {
			out[0].Truncate, out[0].Order = true, changeOrder(tb.emptied, 0)
		}
		if tb.history.Mode == "instead" {
			names = nil
		}
	}
	for _, c := range childSpecs(steps) {
		names = append(names, c.Table)
	}
	for _, name := range names {
		i := slices.IndexFunc(out, func(p *Prepared) bool { return p.Name == name })
		if i < 0 {
			if _, err := w.loadOrCreate(ctx, tb.Schema, name, nil, ""); errors.Is(err, errNoTable) {
				continue
			} else if err != nil {
				return nil, err
			}
			out = append(out, &Prepared{NS: tb.Schema, Name: name})
			i = len(out) - 1
		}
		out[i].Truncate = true
	}
	return out, nil
}

// upserts returns the events that carry a row.
func upserts(evs []Event) []Event {
	ups := make([]Event, 0, len(evs))
	for _, e := range evs {
		if e.Op != 'D' {
			ups = append(ups, e)
		}
	}
	return ups
}

// sampleDocs parses up to max documents with fastjson (used only for schema inference, never on the hot path).
func sampleDocs(tb *TableBatch, ups []Event, max int) []*fastjson.Value {
	var docs []*fastjson.Value
	for _, e := range ups {
		v, err := (&fastjson.Parser{}).Parse(tb.after(e))
		if err == nil {
			docs = append(docs, v)
		}
		if max > 0 && len(docs) >= max {
			break
		}
	}
	return docs
}

func (w *Writer) arrowOf(t *table.Table) (*arrow.Schema, error) {
	return table.SchemaToArrowSchema(t.Schema(), nil, true, false)
}

// keyColumns finds the columns an equality delete compares. from says, per name, which primary key it takes.
func (w *Writer) keyColumns(t *table.Table, names []string) (*keyColumns, error) {
	ks, err := t.Schema().Select(false, names...)
	if err != nil {
		return nil, &badMessage{task: anyTask, err: fmt.Errorf("the table lacks a key column %q (columns: %s)", names, strings.Join(fieldNames(t.Schema()), ", "))}
	}
	kc := &keyColumns{}
	for _, f := range ks.Fields() {
		kc.ids = append(kc.ids, f.ID)
		kc.from = append(kc.from, slices.IndexFunc(names, func(n string) bool { return strings.EqualFold(n, f.Name) }))
	}
	kc.schema, err = table.SchemaToArrowSchema(ks, nil, true, false)
	return kc, err
}

// keyRecords builds the delete keys and returns the events that can be stored. The others go to tb.Rejected.
func (w *Writer) keyRecords(tb *TableBatch, kc *keyColumns, evs []Event) ([]arrow.RecordBatch, []Event) {
	recs, bad := BuildKeyRecords(tb, kc, evs, w.rowsBS)
	if len(bad) == 0 {
		return recs, evs
	}
	byTask, isBad := map[int32][]Event{}, make(map[string]bool, len(bad))
	for _, e := range bad {
		byTask[e.Task] = append(byTask[e.Task], e)
		isBad[e.PK] = true
	}
	for t, rows := range byTask {
		tb.Rejected = append(tb.Rejected, Rejected{Task: t, Rows: rows, Reason: "the key of some rows does not fit the key columns of the table"})
	}
	evs = slices.DeleteFunc(slices.Clone(evs), func(e Event) bool { return isBad[e.PK] })
	recs, _ = BuildKeyRecords(tb, kc, evs, w.rowsBS)
	return recs, evs
}

// writeFiles writes the rows of a table as data files, and its keys as equality deletes or, on a v3 table, in the form
// the commit needs for deletion vectors.
func (w *Writer) writeFiles(ctx context.Context, tb *TableBatch, name string, t *table.Table, sc *arrow.Schema, rows, keys []arrow.RecordBatch, kc *keyColumns) (*Prepared, error) {
	p := &Prepared{NS: tb.Schema, Name: name}
	if tb.dry {
		return p, nil
	}
	vectors := t.Metadata().FormatVersion() >= 3
	var copies *fileCopies
	if vectors && len(rows) > 0 {
		copies = newFileCopies()
		t = through(t, w.catalog(), copies, false)
	}
	if len(rows) > 0 {
		for df, err := range table.WriteRecords(ctx, t, sc, seqRecords(rows)) {
			if err != nil {
				return nil, fmt.Errorf("write data files: %w", err)
			}
			p.DataFs = append(p.DataFs, df)
		}
	}
	if len(keys) == 0 {
		return p, nil
	}
	var err error
	if vectors {
		p.Changed, err = newChangedKeys(ctx, t, kc, keys, p.DataFs, copies)
	} else {
		p.EqFs, err = writeEqualityDeletes(ctx, t, kc, keys)
	}
	return p, err
}

func writeEqualityDeletes(ctx context.Context, t *table.Table, kc *keyColumns, keys []arrow.RecordBatch) ([]iceberg.DataFile, error) {
	files, err := t.NewTransaction().WriteEqualityDeletes(ctx, kc.ids, seqRecords(keys))
	if err != nil {
		return nil, fmt.Errorf("write equality deletes: %w", err)
	}
	return files, nil
}

// adopt brings a table up to a declared schema the first time a batch names it.
func (w *Writer) adopt(ctx context.Context, tb *TableBatch, t *table.Table, ups []Event) (*table.Table, error) {
	if tb.SchemaID == 0 {
		return t, nil
	}
	key := fmt.Sprintf("%s@%d", tb.name(), tb.SchemaID)
	w.mu.Lock()
	done := w.applied[key]
	w.mu.Unlock()
	if done {
		return t, nil
	}
	want, err := w.sourceSchema(ctx, tb, ups, false)
	if err != nil {
		return nil, err
	}
	if t, err = w.evolve(ctx, tb.Schema, tb.Table, t, schemaChanges(t.Schema().Fields(), want.Fields(), nil)); err != nil {
		return nil, err
	}
	w.mu.Lock()
	w.applied[key] = true
	w.mu.Unlock()
	return t, nil
}

func (w *Writer) prepareDirect(ctx context.Context, tb *TableBatch, evs []Event) ([]*Prepared, error) {
	ups := upserts(evs)
	mk := func() (*iceberg.Schema, error) {
		if len(ups) == 0 {
			return nil, errNothingToDo
		}
		w.createdBy[tb.name()] = tb.load // loadOrCreate holds the lock
		return w.sourceSchema(ctx, tb, ups, false)
	}
	t, err := w.loadOrCreate(ctx, tb.Schema, tb.Table, mk, tb.PrimaryKeys[0])
	if errors.Is(err, errNothingToDo) { // deletes for a table that does not exist: nothing to delete
		return []*Prepared{{NS: tb.Schema, Name: tb.Table, NEvents: len(tb.Events)}}, nil
	}
	if err != nil {
		return nil, err
	}
	if t, err = w.adopt(ctx, tb, t, ups); err != nil {
		return nil, err
	}
	kc, err := w.keyColumns(t, tb.PrimaryKeys)
	if err != nil {
		return nil, err
	}
	keyRecs, evs := w.keyRecords(tb, kc, evs)
	defer func() { releaseAll(keyRecs) }()
	ups = upserts(evs)
	var dataRecs []arrow.RecordBatch
	var sc *arrow.Schema
	for attempt := 0; ; attempt++ {
		if sc, err = w.arrowOf(t); err != nil {
			return nil, err
		}
		tConv := time.Now()
		dataRecs, err = BuildRecords(tb, sc, ups, w.rowsBS)
		phase(3, tConv)
		if err == nil {
			break
		}
		var changes []colChange
		switch {
		case errors.Is(err, ErrUnknownFields): // additive schema drift: look at every document of the batch
			all, serr := w.sourceSchema(ctx, tb, ups, true)
			if serr != nil {
				return nil, serr
			}
			changes = schemaChanges(t.Schema().Fields(), all.Fields(), nil)
		case errors.Is(err, errNeedMisfits):
			changes = []colChange{{Path: []string{misfitsColumn}, Type: iceberg.PrimitiveTypes.String}}
		default:
			return nil, err
		}
		if len(changes) == 0 || attempt >= 3 {
			return nil, &badMessage{task: anyTask, err: err}
		}
		if t, err = w.evolve(ctx, tb.Schema, tb.Table, t, changes); err != nil {
			return nil, err
		}
	}
	defer releaseAll(dataRecs)
	var fresh []arrow.RecordBatch
	if t.Metadata().FormatVersion() < 3 {
		keyRecs, fresh = w.deleteKeys(tb, kc, evs, keyRecs)
		defer releaseAll(fresh)
	}
	tW := time.Now()
	p, err := w.writeFiles(ctx, tb, tb.Table, t, sc, dataRecs, keyRecs, kc)
	if err == nil && len(fresh) > 0 && !tb.dry {
		p.Fresh, err = writeEqualityDeletes(ctx, t, kc, fresh)
	}
	phase(5, tW)
	if err != nil {
		return nil, err
	}
	p.NEvents = len(tb.Events)
	return []*Prepared{p}, nil
}
