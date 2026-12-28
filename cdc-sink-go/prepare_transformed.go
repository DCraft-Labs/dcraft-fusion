package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
)

func unionArrow(newer, older *arrow.Schema) *arrow.Schema {
	fields := append([]arrow.Field(nil), newer.Fields()...)
	have := map[string]bool{}
	for _, f := range fields {
		have[strings.ToLower(f.Name)] = true
	}
	for _, f := range older.Fields() {
		if !have[strings.ToLower(f.Name)] {
			f.Nullable = true
			fields = append(fields, f)
		}
	}
	return arrow.NewSchema(fields, nil)
}

// inputSchema returns the (cached) Arrow schema the source documents are converted to before transformation. all
// looks at every document again; misfits adds the column for values that do not fit.
func (w *Writer) inputSchema(ctx context.Context, tb *TableBatch, ups []Event, steps []Step, all, misfits bool) (*arrow.Schema, error) {
	key := fmt.Sprintf("%s@%d", tb.name(), tb.SchemaID)
	w.mu.Lock()
	cached := w.srcSch[key]
	w.mu.Unlock()
	if cached != nil && !all && !misfits {
		return cached, nil
	}
	sc := cached
	if cached == nil || all {
		ice, err := w.sourceSchema(ctx, tb, ups, all)
		if err != nil {
			return nil, err
		}
		if sc, err = table.SchemaToArrowSchema(ice, nil, false, false); err != nil {
			return nil, err
		}
		if cached != nil {
			sc = unionArrow(sc, cached)
		}
	}
	have := map[string]bool{}
	for _, f := range sc.Fields() {
		have[strings.ToLower(f.Name)] = true
	}
	fields := append([]arrow.Field(nil), sc.Fields()...)
	addText := func(name string) {
		if name != "" && !have[strings.ToLower(name)] {
			fields = append(fields, arrow.Field{Name: name, Type: arrow.BinaryTypes.String, Nullable: true})
			have[strings.ToLower(name)] = true
		}
	}
	// a step may reference a column that none of the documents seen so far has (always null/missing): declare it as a
	// nullable string so the step binds instead of failing the batch
	for _, st := range steps {
		addText(st.str("column", ""))
	}
	if misfits {
		addText(misfitsColumn)
	}
	sc = arrow.NewSchema(fields, nil)
	w.mu.Lock()
	w.srcSch[key] = sc
	w.mu.Unlock()
	return sc, nil
}

func childSpecs(steps []Step) []*ChildSpec {
	var out []*ChildSpec
	for _, s := range steps {
		if s.Type == "json_flatten_child" {
			if _, c, err := StepOps(s); err == nil && c != nil {
				out = append(out, c)
			}
		}
	}
	return out
}

// transform converts the documents and runs the steps on them.
func (w *Writer) transform(ctx context.Context, tb *TableBatch, ups []Event, steps []Step, trf transformerFn, more func(arrow.RecordBatch) arrow.RecordBatch) (*TransformResult, error) {
	var tr *Transformer
	if len(steps) > 0 { // without steps only columns are encrypted
		var err error
		if tr, err = trf(); err != nil {
			return nil, fmt.Errorf("start transform engine: %w", err)
		}
		defer tr.Close()
	}
	srcSc, err := w.inputSchema(ctx, tb, ups, steps, false, false)
	if err != nil {
		return nil, err
	}
	if err := w.tokens.use(ctx, tr, steps); err != nil {
		return nil, err
	}
	var in []arrow.RecordBatch
	for attempt := 0; ; attempt++ {
		tConv := time.Now()
		in, err = BuildRecords(tb, srcSc, ups, len(ups)) // one batch: the transform grafts columns onto it
		phase(3, tConv)
		if err == nil {
			break
		}
		unknown, misfits := errors.Is(err, ErrUnknownFields), errors.Is(err, errNeedMisfits)
		if !unknown && !misfits {
			return nil, err
		}
		if attempt >= 3 {
			return nil, &badMessage{task: anyTask, err: err}
		}
		if srcSc, err = w.inputSchema(ctx, tb, ups, steps, unknown, misfits); err != nil {
			return nil, err
		}
	}
	if more != nil && len(in) > 0 {
		in[0] = more(in[0])
		srcSc = in[0].Schema()
	}
	if tr == nil {
		return w.seal.apply(ctx, tb, &TransformResult{Schema: srcSc, Recs: in})
	}
	tTr := time.Now()
	res, err := tr.Run(ctx, in, srcSc, steps)
	phase(4, tTr)
	releaseAll(in)
	if err == nil {
		return w.seal.apply(ctx, tb, res)
	}
	if ctx.Err() != nil || strings.Contains(err.Error(), "Out of Memory") {
		return nil, &transformError{err, "the transform steps ran out of time or memory"}
	}
	return nil, &badMessage{task: anyTask, err: &transformError{err, "a transform step fails on it"}}
}

func (w *Writer) prepareTransformed(ctx context.Context, tb *TableBatch, evs []Event, steps []Step, trf transformerFn) ([]*Prepared, error) {
	children := childSpecs(steps)
	if len(children) > 0 && len(tb.PrimaryKeys) > 1 {
		return nil, &badMessage{task: anyTask, err: errors.New("json_flatten_child does not support tables with several key columns")}
	}
	ups := upserts(evs)
	if len(ups) == 0 {
		return w.prepareDeletesOnly(ctx, tb, evs, children)
	}
	res, err := w.transform(ctx, tb, ups, steps, trf, nil)
	if err != nil {
		return nil, err
	}
	defer func() { res.Release() }()
	want, err := icebergFromArrow(res.Schema, tb.PrimaryKeys)
	if err != nil {
		return nil, &badMessage{task: anyTask, err: err}
	}
	t, err := w.loadOrCreate(ctx, tb.Schema, tb.Table, func() (*iceberg.Schema, error) { return want, nil }, tb.PrimaryKeys[0])
	if err != nil {
		return nil, err
	}
	kc, err := w.keyColumns(t, tb.PrimaryKeys)
	if err != nil {
		return nil, err
	}
	keyRecs, fit := w.keyRecords(tb, kc, evs)
	defer func() { releaseAll(keyRecs) }()
	if len(fit) < len(evs) { // rows whose key does not fit are already in the result: do it again without them
		evs = fit
		if ups = upserts(evs); len(ups) == 0 {
			return w.prepareDeletesOnly(ctx, tb, evs, children)
		}
		res.Release()
		if res, err = w.transform(ctx, tb, ups, steps, trf, nil); err != nil {
			res = &TransformResult{}
			return nil, err
		}
	}
	out, err := w.storeRows(ctx, tb, tb.Table, want, res.Recs, res.Schema, keyRecs, kc)
	if err != nil {
		return nil, err
	}
	out.NEvents = len(tb.Events)
	all := []*Prepared{out}

	// child tables (json_flatten_child): replace the children of every parent in this batch
	for _, ch := range res.Children {
		want, err := icebergFromArrow(ch.Schema, nil)
		if err != nil {
			return nil, &badMessage{task: anyTask, err: err}
		}
		ct, err := w.loadOrCreate(ctx, tb.Schema, ch.Name, func() (*iceberg.Schema, error) { return want, nil }, ch.PKCol)
		if err != nil {
			return nil, err
		}
		keys, ckc, err := w.childKeys(tb, ct, ch.PKCol, evs)
		if err != nil {
			return nil, err
		}
		p, err := w.storeRows(ctx, tb, ch.Name, want, ch.Recs, ch.Schema, keys, ckc)
		releaseAll(keys)
		if err != nil {
			return nil, err
		}
		all = append(all, p)
	}
	return all, nil
}

// storeRows brings an existing table up to the schema of transformed rows and writes them with their delete keys.
func (w *Writer) storeRows(ctx context.Context, tb *TableBatch, name string, want *iceberg.Schema, recs []arrow.RecordBatch, from *arrow.Schema, keys []arrow.RecordBatch, kc *keyColumns) (*Prepared, error) {
	t, err := w.loadOrCreate(ctx, tb.Schema, name, nil, "")
	if err != nil {
		return nil, err
	}
	if t, err = w.evolve(ctx, tb.Schema, name, t, schemaChanges(t.Schema().Fields(), want.Fields(), nil)); err != nil {
		return nil, err
	}
	sc, err := w.arrowOf(t)
	if err != nil {
		return nil, err
	}
	rows, err := alignRecords(ctx, recs, from, sc)
	if err != nil {
		return nil, &badMessage{task: anyTask, err: err}
	}
	defer releaseAll(rows)
	tW := time.Now()
	p, err := w.writeFiles(ctx, tb, name, t, sc, rows, keys, kc)
	phase(5, tW)
	return p, err
}

// childKeys are the delete keys of a child table: the key of the parent, in the child's own column.
func (w *Writer) childKeys(tb *TableBatch, t *table.Table, col string, evs []Event) ([]arrow.RecordBatch, *keyColumns, error) {
	kc, err := w.keyColumns(t, []string{col})
	if err != nil {
		return nil, nil, err
	}
	keys, bad := BuildKeyRecords(tb, kc, evs, w.rowsBS)
	if len(bad) > 0 {
		return nil, nil, &badMessage{task: anyTask, err: fmt.Errorf("the key of some rows does not fit column %q of the child table", col)}
	}
	return keys, kc, nil
}

// prepareDeletesOnly: a batch with only deletes needs no transformation; it deletes the parent keys and, for
// json_flatten_child pipelines, the children of those parents. Tables that do not exist yet have nothing to delete.
func (w *Writer) prepareDeletesOnly(ctx context.Context, tb *TableBatch, evs []Event, children []*ChildSpec) ([]*Prepared, error) {
	parent := &Prepared{NS: tb.Schema, Name: tb.Table}
	t, err := w.loadOrCreate(ctx, tb.Schema, tb.Table, nil, "")
	if err == nil {
		kc, err := w.keyColumns(t, tb.PrimaryKeys)
		if err != nil {
			return nil, err
		}
		var keys []arrow.RecordBatch
		keys, evs = w.keyRecords(tb, kc, evs)
		parent, err = w.writeFiles(ctx, tb, tb.Table, t, nil, nil, keys, kc)
		releaseAll(keys)
		if err != nil {
			return nil, err
		}
	} else if !errors.Is(err, errNoTable) {
		return nil, err
	}
	parent.NEvents = len(tb.Events)
	out := []*Prepared{parent}
	for _, c := range children {
		ct, err := w.loadOrCreate(ctx, tb.Schema, c.Table, nil, "")
		if errors.Is(err, errNoTable) {
			continue
		}
		if err != nil {
			return nil, err
		}
		keys, kc, err := w.childKeys(tb, ct, c.PKCol, evs)
		if err != nil {
			return nil, err
		}
		p, err := w.writeFiles(ctx, tb, c.Table, ct, nil, nil, keys, kc)
		releaseAll(keys)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}
