package main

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

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
)

// A table can be kept with every version of its rows. The sink then also appends every change, in the shape the table has,
// to <table>_changes. A job of lakeops (platform-go/internal/upkeep/versions.go) turns those into <table>_history, where each version
// has valid_from, valid_to and is_current, and removes the changes it has used. The sink never has to look up an old row.
//
// Every change has an order: the stream entry it came in and its place there. An entry that is delivered twice gives the same
// orders again, so the job knows what it has applied. Besides the changes, it has to know about moments that concern the whole
// table. They are properties of the changes table, one each. A mark comes before the changes of the same or a higher order:
//
//	dcraft.mark.<order>.s  the changes begin here: what the table looked like (seed)
//	dcraft.mark.<order>.t  the source table was emptied
//	dcraft.mark.<order>.r  a reload is complete. Rows without a change from "from" on are gone at the source
//
// All have "at", in milliseconds.
const (
	changesSuffix = "_changes"
	historySuffix = "_history"
	markProperty  = "dcraft.mark."
	runProperty   = "dcraft.history-run" // which switching-on of the history the changes belong to
	replacedBy    = "dcraft.replaced-by" // on a table that is no longer written, because only its history is kept

	opColumn    = "_change_op"    // I, U, D, or L for a row that a load read
	atColumn    = "_change_at"    // commit time at the source
	orderColumn = "_change_order" // see changeOrder

	reloadFrom = "dcraft.changes-reload" // "<id> <order of the first snapshot_begin>", or "<id> done"
)

// History says how a table is kept. Run changes whenever somebody switches it on again.
type History struct {
	Mode string `json:"mode"` // "beside" the newest state, or "instead" of it
	Run  int64  `json:"run"`
}

func (h History) on() bool { return h.Mode == "beside" || h.Mode == "instead" }

type historyMark struct {
	At   int64  `json:"at"`
	From string `json:"from,omitempty"`
	seed
}

// seed is a snapshot. It has all that is needed to read it, because a catalog such as Nessie forgets older snapshots.
type seed struct {
	Snapshot  int64  `json:"snapshot,omitempty"`
	Sequence  int64  `json:"sequence,omitempty"`
	Manifests string `json:"manifests,omitempty"`
}

func markOf(order, kind string, m historyMark) (key, value string) {
	raw, _ := json.Marshal(m)
	return markProperty + order + "." + kind, string(raw)
}

// changeOrder writes a stream entry and a place in it so that text sorts as the stream does. It has 16 characters: Iceberg
// keeps no more of the smallest and largest text of a file, and lakeops goes by those.
func changeOrder(entry string, place int32) string {
	ms, n, _ := strings.Cut(entry, "-")
	a, _ := strconv.ParseUint(ms, 10, 48)
	b, _ := strconv.ParseUint(n, 10, 18) // its largest value when there are more in a millisecond
	var out [16]byte
	sortable(out[:8], a)
	sortable(out[8:11], b)
	sortable(out[11:], uint64(uint32(place)))
	return string(out[:])
}

func sortable(out []byte, v uint64) {
	for i := len(out) - 1; i >= 0; i-- {
		out[i] = "-0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ_abcdefghijklmnopqrstuvwxyz"[v&63]
		v >>= 6
	}
}

func (tb *TableBatch) order(e *Event) string { return changeOrder(tb.Entries[e.Task], max(e.PKOff, 0)) }

// useHistory notes on a batch how its tables are kept. The reader calls it, in stream order: from one batch on, all changes
// are there.
func (w *Writer) useHistory(b *Batch) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.settings.History) == 0 {
		return
	}
	for name, tb := range b.Tables {
		tb.history = w.settings.History[strings.ToLower(name)]
		if steps, _ := ParseSteps(tb.Steps); tb.history.Mode == "instead" && len(childSpecs(steps)) > 0 {
			tb.history.Mode = "beside" // the tables split off from it are written with it
		}
	}
	b.history = w.settings.History
}

var changeFields = []iceberg.NestedField{
	{Name: opColumn, Type: iceberg.PrimitiveTypes.String},
	{Name: atColumn, Type: iceberg.PrimitiveTypes.TimestampTz},
	{Name: orderColumn, Type: iceberg.PrimitiveTypes.String},
}

// withChangeFields adds the columns that say what happened when.
func withChangeFields(sc *iceberg.Schema) *iceberg.Schema {
	fields := slices.Clone(sc.Fields())
	next := sc.HighestFieldID()
	for _, f := range changeFields {
		next++
		f.ID = next
		fields = append(fields, f)
	}
	return iceberg.NewSchemaWithIdentifiers(0, sc.IdentifierFieldIDs, fields...)
}

// prepareChanges writes every event of a batch, also those that a later event of the batch replaces.
func (w *Writer) prepareChanges(ctx context.Context, tb *TableBatch, events []Event, direct bool, steps []Step, trf transformerFn) (*Prepared, error) {
	name := tb.Table + changesSuffix
	t, err := w.changesTable(ctx, tb, name)
	if err != nil {
		return nil, err
	}
	if t != nil { // rows whose key does not fit are set aside, as for the table itself
		kc, err := w.keyColumns(t, tb.PrimaryKeys)
		if err != nil {
			return nil, err
		}
		known := tb.Rejected
		keys, fit := w.keyRecords(tb, kc, events)
		releaseAll(keys)
		if events = fit; tb.history.Mode != "instead" {
			tb.Rejected = known
		}
	}
	var rows []arrow.RecordBatch
	defer func() { releaseAll(rows) }()
	ups := upserts(events)
	if len(ups) > 0 {
		if direct {
			t, rows, err = w.changedRows(ctx, tb, name, ups)
		} else {
			t, rows, err = w.transformedChanges(ctx, tb, name, ups, steps, trf)
		}
		if err != nil {
			return nil, err
		}
	} else if t == nil {
		return nil, nil // deletes in a table that never had a row
	}
	sc, err := w.arrowOf(t)
	if err != nil {
		return nil, err
	}
	gone := slices.DeleteFunc(slices.Clone(events), func(e Event) bool { return e.Op != 'D' })
	deletes, err := w.deletedRows(tb, t, sc, gone)
	if err != nil {
		return nil, err
	}
	rows = append(rows, deletes...)
	p := &Prepared{NS: tb.Schema, Name: name, Of: tb.Table, Run: tb.history.Run, Instead: tb.history.Mode == "instead"}
	if len(rows) == 0 {
		return p, nil
	}
	p.Order = tb.order(&events[0])
	for df, err := range table.WriteRecords(ctx, t, sc, seqRecords(rows)) {
		if err != nil {
			return nil, fmt.Errorf("write changes: %w", err)
		}
		p.DataFs = append(p.DataFs, df)
	}
	return p, nil
}

// changesTable loads the table for the changes. It is made like the table itself when that is there, and nil when neither is.
func (w *Writer) changesTable(ctx context.Context, tb *TableBatch, name string) (*table.Table, error) {
	t, err := w.loadOrCreate(ctx, tb.Schema, name, nil, "")
	if !errors.Is(err, errNoTable) {
		return t, err
	}
	of, err := w.loadOrCreate(ctx, tb.Schema, tb.Table, nil, "")
	if errors.Is(err, errNoTable) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return w.loadOrCreate(ctx, tb.Schema, name, func() (*iceberg.Schema, error) { return withChangeFields(of.Schema()), nil }, "")
}

// changedRows converts documents as prepareDirect does.
func (w *Writer) changedRows(ctx context.Context, tb *TableBatch, name string, ups []Event) (*table.Table, []arrow.RecordBatch, error) {
	t, err := w.loadOrCreate(ctx, tb.Schema, name, func() (*iceberg.Schema, error) {
		sc, err := w.sourceSchema(ctx, tb, ups, false)
		if err != nil {
			return nil, err
		}
		return withChangeFields(sc), nil
	}, "")
	if err != nil {
		return nil, nil, err
	}
	as := *tb
	as.Table = name // the declared columns are noted by table
	if t, err = w.adopt(ctx, &as, t, ups); err != nil {
		return nil, nil, err
	}
	misfits := tb.Misfits
	defer func() { tb.Misfits = misfits }() // told once, for the table itself
	for attempt := 0; ; attempt++ {
		sc, err := w.arrowOf(t)
		if err != nil {
			return nil, nil, err
		}
		recs, err := BuildRecords(tb, sc, ups, w.rowsBS)
		if err == nil {
			if tb.history.Mode == "instead" {
				misfits = tb.Misfits
			}
			for i := range recs {
				recs[i] = stampChanges(tb, recs[i], ups[i*w.rowsBS:min((i+1)*w.rowsBS, len(ups))])
			}
			return t, recs, nil
		}
		var changes []colChange
		switch {
		case errors.Is(err, ErrUnknownFields):
			all, serr := w.sourceSchema(ctx, tb, ups, true)
			if serr != nil {
				return nil, nil, serr
			}
			changes = schemaChanges(t.Schema().Fields(), all.Fields(), nil)
		case errors.Is(err, errNeedMisfits):
			changes = []colChange{{Path: []string{misfitsColumn}, Type: iceberg.PrimitiveTypes.String}}
		default:
			return nil, nil, err
		}
		if len(changes) == 0 || attempt >= 3 {
			return nil, nil, &badMessage{task: anyTask, err: err}
		}
		if t, err = w.evolve(ctx, tb.Schema, name, t, changes); err != nil {
			return nil, nil, err
		}
	}
}

// transformedChanges runs the steps on every version. The steps leave columns they do not know alone, so what happened when
// goes through them.
func (w *Writer) transformedChanges(ctx context.Context, tb *TableBatch, name string, ups []Event, steps []Step, trf transformerFn) (*table.Table, []arrow.RecordBatch, error) {
	misfits := tb.Misfits
	defer func() { tb.Misfits = misfits }()
	res, err := w.transform(ctx, tb, ups, steps, trf, func(rec arrow.RecordBatch) arrow.RecordBatch { return stampChanges(tb, rec, ups) })
	if err != nil {
		return nil, nil, err
	}
	defer res.Release()
	want, err := icebergFromArrow(res.Schema, tb.PrimaryKeys)
	if err != nil {
		return nil, nil, &badMessage{task: anyTask, err: err}
	}
	for _, f := range changeFields {
		if _, ok := want.FindFieldByName(f.Name); !ok {
			return nil, nil, &badMessage{task: anyTask, err: errors.New("a transform step removes columns that the history needs")}
		}
	}
	t, err := w.loadOrCreate(ctx, tb.Schema, name, func() (*iceberg.Schema, error) { return want, nil }, "")
	if err != nil {
		return nil, nil, err
	}
	if t, err = w.evolve(ctx, tb.Schema, name, t, schemaChanges(t.Schema().Fields(), want.Fields(), nil)); err != nil {
		return nil, nil, err
	}
	sc, err := w.arrowOf(t)
	if err != nil {
		return nil, nil, err
	}
	rows, err := alignRecords(ctx, res.Recs, res.Schema, sc)
	if err != nil {
		return nil, nil, &badMessage{task: anyTask, err: err}
	}
	return t, rows, nil
}

// stampChanges replaces or adds the columns that say what happened when. It takes over the reference to rec.
func stampChanges(tb *TableBatch, rec arrow.RecordBatch, evs []Event) arrow.RecordBatch {
	defer rec.Release()
	op, at, order := array.NewStringBuilder(memory.DefaultAllocator), array.NewTimestampBuilder(memory.DefaultAllocator, arrow.FixedWidthTypes.Timestamp_us.(*arrow.TimestampType)), array.NewStringBuilder(memory.DefaultAllocator)
	for i := range evs {
		e := &evs[i]
		if kind := string(e.Op); e.Snap {
			op.Append("L")
		} else {
			op.Append(kind)
		}
		at.Append(arrow.Timestamp(cmp.Or(e.TS, time.Now().UnixMilli()) * 1000))
		order.Append(tb.order(e))
	}
	fields, cols := slices.Clone(rec.Schema().Fields()), slices.Clone(rec.Columns())
	for i, b := range []array.Builder{op, at, order} {
		col := b.NewArray()
		defer col.Release()
		b.Release()
		f := arrow.Field{Name: changeFields[i].Name, Type: col.DataType(), Nullable: true}
		if n := slices.IndexFunc(fields, func(old arrow.Field) bool { return old.Name == f.Name }); n >= 0 {
			f.Metadata = fields[n].Metadata
			fields[n], cols[n] = f, col
		} else {
			fields, cols = append(fields, f), append(cols, col)
		}
	}
	meta := rec.Schema().Metadata()
	return array.NewRecordBatch(arrow.NewSchema(fields, &meta), cols, rec.NumRows())
}

// deletedRows are rows with nothing but the key and what happened.
func (w *Writer) deletedRows(tb *TableBatch, t *table.Table, sc *arrow.Schema, gone []Event) ([]arrow.RecordBatch, error) {
	if len(gone) == 0 {
		return nil, nil
	}
	kc, err := w.keyColumns(t, tb.PrimaryKeys)
	if err != nil {
		return nil, err
	}
	keys, bad := BuildKeyRecords(tb, kc, gone, len(gone))
	defer releaseAll(keys)
	if len(bad) > 0 {
		return nil, errors.New("the key of a deleted row does not fit the table of changes")
	}
	var out []arrow.RecordBatch
	for _, rec := range keys {
		cols := make([]arrow.Array, sc.NumFields())
		for i, f := range sc.Fields() {
			if at := rec.Schema().FieldIndices(f.Name); len(at) > 0 {
				cols[i] = rec.Column(at[0])
				cols[i].Retain()
			} else {
				cols[i] = array.MakeArrayOfNull(memory.DefaultAllocator, f.Type, int(rec.NumRows()))
			}
		}
		out = append(out, stampChanges(tb, array.NewRecordBatch(sc, cols, rec.NumRows()), gone))
		for _, c := range cols {
			c.Release()
		}
	}
	return out, nil
}

// commitChanges appends the changes, and with the first of them notes what the table looked like before.
func (w *Writer) commitChanges(ctx context.Context, p *Prepared, at Mark) (time.Duration, error) {
	return w.commit(ctx, p, func(t *table.Table, tx *table.Transaction) error {
		if len(p.DataFs) == 0 && !p.Truncate {
			return errNothingToDo
		}
		props, now := iceberg.Properties{}, cmp.Or(at.TS, time.Now().UnixMilli())
		if t.Properties()[runProperty] != strconv.FormatInt(p.Run, 10) {
			seed, current, err := w.seed(ctx, p)
			if err != nil {
				return err
			}
			if current {
				key, value := markOf(p.Order, "s", historyMark{At: now, seed: seed})
				props[key] = value
			}
			props[runProperty] = strconv.FormatInt(p.Run, 10)
		}
		if p.Truncate {
			key, value := markOf(p.Order, "t", historyMark{At: now})
			props[key] = value
		}
		if len(props) > 0 {
			if err := tx.SetProperties(props); err != nil {
				return err
			}
		}
		if len(p.DataFs) == 0 {
			return nil
		}
		return tx.NewRowDelta(w.summary(t, at)).AddRows(p.DataFs...).Commit(ctx)
	})
}

// seed is the state of the table that the first change follows on. It is not current when the table was not written for a
// while, because only its history was kept: then the history knows more than the table, until the table is loaded again.
// When only the history is kept from now on, that is noted on the table.
func (w *Writer) seed(ctx context.Context, p *Prepared) (s seed, current bool, err error) {
	t, err := w.loadOrCreate(ctx, p.NS, p.Of, nil, "")
	if errors.Is(err, errNoTable) {
		return seed{}, true, nil
	}
	if err != nil {
		return seed{}, false, err
	}
	if w.step != nil {
		t = w.step.see(p.NS+"."+p.Of, t)
	}
	if t.Properties()[replacedBy] != "" {
		return seed{}, false, nil
	}
	if p.Instead {
		_, err := w.commit(ctx, &Prepared{NS: p.NS, Name: p.Of}, func(_ *table.Table, tx *table.Transaction) error {
			return tx.SetProperties(iceberg.Properties{replacedBy: p.Of + historySuffix})
		})
		if err != nil {
			return seed{}, false, err
		}
	}
	if snap := t.CurrentSnapshot(); snap != nil {
		s = seed{Snapshot: snap.SnapshotID, Sequence: snap.SequenceNumber, Manifests: snap.ManifestList}
	}
	return s, true, nil
}

// markChanges notes where a reload begins. The place does not move while a reload is unfinished: see reload.go.
func (w *Writer) markChanges(ctx context.Context, name, reload string, anew bool) error {
	return w.changeTable(ctx, name+changesSuffix, func(t *table.Table) ([]table.Update, error) {
		id, from, _ := strings.Cut(t.Properties()[reloadFrom], " ")
		if id == reload {
			return nil, nil
		}
		if from == "" || from == "done" || anew {
			from = changeOrder(reload, 0)
		}
		return []table.Update{table.NewSetPropertiesUpdate(iceberg.Properties{reloadFrom: reload + " " + from})}, nil
	})
}

// finishChanges notes that a reload is complete. keep says why rows without a change must not count as gone.
// It returns why the history keeps them.
func (w *Writer) finishChanges(ctx context.Context, name, reload, keep string, b *Batch) (string, error) {
	err := w.changeTable(ctx, name+changesSuffix, func(t *table.Table) ([]table.Update, error) {
		id, from, _ := strings.Cut(t.Properties()[reloadFrom], " ")
		if id == reload && from == "done" {
			return nil, nil
		}
		props := iceberg.Properties{reloadFrom: reload + " done"}
		if id != reload && keep == "" {
			keep = "its history was switched on during the reload"
		}
		if keep == "" {
			key, value := markOf(changeOrder(b.IDs[len(b.IDs)-1], 0), "r", historyMark{At: cmp.Or(b.Safe.TS, time.Now().UnixMilli()), From: from})
			props[key] = value
		}
		return []table.Update{table.NewSetPropertiesUpdate(props)}, nil
	})
	return keep, err
}
