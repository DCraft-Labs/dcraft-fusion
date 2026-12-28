package main

// Embedded DuckDB transform engine (Arrow in, Arrow out). One Transformer owns one in-memory DuckDB, is NOT goroutine-safe,
// and serves one run: nothing of a run is left for the next one, or for another customer. Build with: -tags=duckdb_arrow

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strconv"
	"strings"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/marcboeker/go-duckdb/v2"
)

type ChildResult struct {
	Name   string
	PKCol  string
	Schema *arrow.Schema
	Recs   []arrow.RecordBatch
}

type TransformResult struct {
	Schema   *arrow.Schema
	Recs     []arrow.RecordBatch
	Children []ChildResult
}

func (r *TransformResult) Release() {
	for _, x := range r.Recs {
		x.Release()
	}
	for _, c := range r.Children {
		for _, x := range c.Recs {
			x.Release()
		}
	}
}

type Transformer struct {
	db   *sql.DB // holds the functions; closing it closes the database
	conn driver.Conn
	exec driver.ExecerContext
	ar   *duckdb.Arrow
}

func NewTransformer() (*Transformer, error) {
	return newTransformer(envInt("SINK_DUCKDB_THREADS", 1), env("SINK_DUCKDB_MEMORY", "2GB"))
}

func newTransformer(threads int, mem string) (*Transformer, error) {
	c, err := duckdb.NewConnector("?threads="+strconv.Itoa(threads)+"&memory_limit="+mem, nil)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	conn, err := c.Connect(ctx)
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	t := &Transformer{db: sql.OpenDB(c), conn: conn}
	if err := t.open(ctx); err != nil {
		t.Close()
		return nil, err
	}
	return t, nil
}

func (t *Transformer) open(ctx context.Context) (err error) {
	if t.ar, err = duckdb.NewArrowFromConn(t.conn); err != nil {
		return err
	}
	var ok bool
	if t.exec, ok = t.conn.(driver.ExecerContext); !ok {
		return fmt.Errorf("duckdb conn does not support ExecContext")
	}
	// results must not depend on the host's timezone: pin the DuckDB session to UTC (naive timestamps are UTC everywhere)
	if err := t.run(ctx, "SET TimeZone='UTC'"); err != nil {
		return fmt.Errorf("pin DuckDB timezone to UTC: %w", err)
	}
	if err := registerMasks(t.db); err != nil {
		return fmt.Errorf("register the mask functions: %w", err)
	}
	return t.lock(ctx)
}

func (t *Transformer) Close() {
	_ = t.conn.Close()
	_ = t.db.Close()
}

func (t *Transformer) run(ctx context.Context, q string) error {
	_, err := t.exec.ExecContext(ctx, q, nil)
	if err != nil {
		return fmt.Errorf("%w (sql: %s)", err, truncate(q, 300))
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func (t *Transformer) query(ctx context.Context, q string) (*arrow.Schema, []arrow.RecordBatch, error) {
	rdr, err := t.ar.QueryContext(ctx, q)
	if err != nil {
		return nil, nil, fmt.Errorf("%w (sql: %s)", err, truncate(q, 300))
	}
	defer rdr.Release()
	var recs []arrow.RecordBatch
	for rdr.Next() {
		r := rdr.RecordBatch()
		r.Retain()
		recs = append(recs, r)
	}
	if err := rdr.Err(); err != nil {
		for _, r := range recs {
			r.Release()
		}
		return nil, nil, err
	}
	return rdr.Schema(), recs, nil
}

// columnType returns the DuckDB type of col in a view/table ("" when absent).
func (t *Transformer) columnType(ctx context.Context, rel, col string) (string, error) {
	_, recs, err := t.query(ctx, fmt.Sprintf("SELECT column_type FROM (DESCRIBE SELECT * FROM %s) WHERE lower(column_name) = lower(%s)", rel, ql(col)))
	if err != nil {
		return "", err
	}
	defer releaseAll(recs)
	for _, r := range recs {
		if r.NumRows() > 0 {
			return strings.Clone(r.Column(0).ValueStr(0)), nil // copy: the Arrow buffer is released on return
		}
	}
	return "", nil
}

// identTokens returns every identifier-like token (and every double-quoted name) in an SQL fragment, lower-cased.
func identTokens(sql string, into map[string]bool) {
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			into[strings.ToLower(cur.String())] = true
			cur.Reset()
		}
	}
	inQ := false
	for _, r := range sql {
		switch {
		case r == '"':
			if inQ {
				flush()
			}
			inQ = !inQ
		case inQ || r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'):
			cur.WriteRune(r)
		default:
			flush()
		}
	}
	flush()
}

// neededColumns = source columns the steps can read: every column/parent_pk/other field plus every identifier inside
// admin SQL (expression, math_op), intersected with the schema. A superset is harmless; if a column is still missed
// the step fails to bind and Run retries once with all columns.
func neededColumns(steps []Step, schema *arrow.Schema) map[string]bool {
	toks := map[string]bool{}
	for _, st := range steps {
		for _, k := range []string{"column", "parent_pk", "output_column", "expression"} {
			identTokens(st.str(k, ""), toks)
		}
		identTokens(strings.Join(func() []string {
			o := st.object("extra", "params")
			r := []string{}
			if v, ok := o["other"].(string); ok {
				r = append(r, v)
			}
			return r
		}(), " "), toks)
	}
	need := map[string]bool{}
	for _, f := range schema.Fields() {
		if toks[strings.ToLower(f.Name)] {
			need[strings.ToLower(f.Name)] = true
		}
	}
	return need
}

// mergeBatches concatenates several record batches into one (the transform grafts columns onto a single batch).
func mergeBatches(schema *arrow.Schema, in []arrow.RecordBatch) (arrow.RecordBatch, error) {
	if len(in) == 1 {
		in[0].Retain()
		return in[0], nil
	}
	cols := make([]arrow.Array, schema.NumFields())
	var n int64
	for _, r := range in {
		n += r.NumRows()
	}
	for i := range cols {
		parts := make([]arrow.Array, len(in))
		for j, r := range in {
			parts[j] = r.Column(i)
		}
		c, err := array.Concatenate(parts, memory.DefaultAllocator)
		if err != nil {
			return nil, err
		}
		cols[i] = c
	}
	rec := array.NewRecordBatch(schema, cols, n)
	for _, c := range cols {
		c.Release()
	}
	return rec, nil
}

// Run applies the steps. Only the columns the steps reference are copied into DuckDB (a small base table); each step is
// a lazy projection layer (CREATE VIEW ... SELECT * REPLACE ...), so a pipeline is one streaming pass with no UPDATE or
// ALTER. The result contains just the changed/new columns, which are grafted onto the ORIGINAL Arrow arrays zero-copy:
// the big nested document columns never enter DuckDB. Observable behaviour (types, defaults, added-column order, errors)
// is identical to the python engine's ALTER/UPDATE sequence on its staging table.
func (t *Transformer) Run(ctx context.Context, in []arrow.RecordBatch, schema *arrow.Schema, steps []Step) (*TransformResult, error) {
	if err := t.checkSteps(ctx, steps); err != nil {
		return nil, err
	}
	res, err := t.run1(ctx, in, schema, steps, neededColumns(steps, schema))
	if err != nil && strings.Contains(err.Error(), "not found in FROM clause") || err != nil && strings.Contains(err.Error(), "Referenced column") {
		all := map[string]bool{}
		for _, f := range schema.Fields() {
			all[strings.ToLower(f.Name)] = true
		}
		return t.run1(ctx, in, schema, steps, all) // a step reads a column we did not detect: copy everything
	}
	return res, err
}

func (t *Transformer) run1(ctx context.Context, in []arrow.RecordBatch, schema *arrow.Schema, steps []Step, need map[string]bool) (*TransformResult, error) {
	orig, err := mergeBatches(schema, in)
	if err != nil {
		return nil, err
	}
	defer orig.Release()
	// choose the columns DuckDB needs and hand it a record with just those (zero-copy selection on the Go side: the
	// Arrow stream binding does not support projection pushdown)
	have := map[string]string{} // lower(name) -> actual name
	var subFields []arrow.Field
	var subCols []arrow.Array
	pick := func(i int) {
		f := schema.Field(i)
		subFields = append(subFields, f)
		subCols = append(subCols, orig.Column(i))
		have[strings.ToLower(f.Name)] = f.Name
	}
	for i, f := range schema.Fields() {
		if need[strings.ToLower(f.Name)] {
			pick(i)
		}
	}
	if len(subFields) == 0 && schema.NumFields() > 0 {
		pick(0) // keep the row count
	}
	subSchema := arrow.NewSchema(subFields, nil)
	sub := array.NewRecordBatch(subSchema, subCols, orig.NumRows())
	defer sub.Release()
	rdr, err := array.NewRecordReader(subSchema, []arrow.RecordBatch{sub})
	if err != nil {
		return nil, err
	}
	defer rdr.Release()
	release, err := t.ar.RegisterView(rdr, "rows_view")
	if err != nil {
		return nil, err
	}
	err = t.run(ctx, "CREATE OR REPLACE TABLE base AS SELECT * FROM rows_view")
	release()
	if err != nil {
		return nil, err
	}
	cur := "base"
	layer := 0
	var touched []string // columns written by steps, in first-write order
	seen := map[string]bool{}
	type pendingChild struct {
		spec *ChildSpec
		rel  string
	}
	var children []pendingChild
	for _, st := range steps {
		ops, child, err := StepOps(st)
		if err != nil {
			return nil, err
		}
		for _, op := range ops {
			layer++
			next := fmt.Sprintf("layer_%d", layer)
			var q string
			actual, exists := have[strings.ToLower(op.Col)]
			if !exists && !op.InPlace {
				if op.NewType != "" {
					q = fmt.Sprintf("CREATE OR REPLACE VIEW %s AS SELECT *, %s AS %s FROM %s", next, castTo(op.Expr, op.NewType), qi(op.Col), cur)
				} else {
					q = fmt.Sprintf("CREATE OR REPLACE VIEW %s AS SELECT *, (%s) AS %s FROM %s", next, op.Expr, qi(op.Col), cur)
				}
				have[strings.ToLower(op.Col)] = op.Col
				actual = op.Col
			} else {
				typ := op.NewType
				if !op.Force {
					if typ, err = t.columnType(ctx, cur, op.Col); err != nil {
						return nil, fmt.Errorf("step %q: %w", st.Type, err)
					}
					if typ == "" {
						typ = op.NewType
					}
				}
				if !exists {
					actual = op.Col
				}
				q = fmt.Sprintf("CREATE OR REPLACE VIEW %s AS SELECT * REPLACE (%s AS %s) FROM %s", next, castTo(op.Expr, typ), qi(actual), cur)
			}
			if err := t.run(ctx, q); err != nil {
				return nil, fmt.Errorf("step %q: %w", st.Type, err)
			}
			if !seen[strings.ToLower(actual)] {
				seen[strings.ToLower(actual)] = true
				touched = append(touched, actual)
			}
			cur = next
		}
		if child != nil {
			children = append(children, pendingChild{child, cur})
		}
	}

	// computed columns only, then graft them onto the original arrays
	var computed *arrow.Schema
	var crecs []arrow.RecordBatch
	if len(touched) > 0 {
		qs := make([]string, len(touched))
		for i, c := range touched {
			qs[i] = qi(c)
		}
		if computed, crecs, err = t.query(ctx, "SELECT "+strings.Join(qs, ", ")+" FROM "+cur); err != nil {
			return nil, fmt.Errorf("transform: %w", err)
		}
	}
	defer releaseAll(crecs)
	n := int(orig.NumRows())
	ccols := map[string]arrow.Array{}
	var cfields = map[string]arrow.Field{}
	var cfs []arrow.Field
	if computed != nil {
		cfs = computed.Fields()
	}
	for i, f := range cfs {
		parts := make([]arrow.Array, len(crecs))
		for j, r := range crecs {
			parts[j] = r.Column(i)
		}
		var col arrow.Array
		if len(parts) == 1 {
			parts[0].Retain()
			col = parts[0]
		} else if len(parts) == 0 {
			col = array.MakeArrayOfNull(memory.DefaultAllocator, f.Type, 0)
		} else if col, err = array.Concatenate(parts, memory.DefaultAllocator); err != nil {
			return nil, err
		}
		if col.Len() != n {
			col.Release()
			return nil, fmt.Errorf("transform returned %d rows for %d input rows", col.Len(), n)
		}
		ccols[strings.ToLower(f.Name)] = col
		cfields[strings.ToLower(f.Name)] = f
	}
	var fields []arrow.Field
	var cols []arrow.Array
	used := map[string]bool{}
	for i, f := range schema.Fields() {
		if c, ok := ccols[strings.ToLower(f.Name)]; ok {
			nf := cfields[strings.ToLower(f.Name)]
			nf.Name, nf.Nullable = f.Name, true
			fields, cols = append(fields, nf), append(cols, c)
			used[strings.ToLower(f.Name)] = true
		} else {
			fields, cols = append(fields, f), append(cols, orig.Column(i))
			orig.Column(i).Retain()
		}
	}
	for _, name := range touched {
		if used[strings.ToLower(name)] {
			continue
		}
		f := cfields[strings.ToLower(name)]
		f.Nullable = true
		fields, cols = append(fields, f), append(cols, ccols[strings.ToLower(name)])
	}
	outSc := arrow.NewSchema(fields, nil)
	rec := array.NewRecordBatch(outSc, cols, int64(n))
	for _, c := range cols {
		c.Release()
	}
	res := &TransformResult{Schema: outSc, Recs: []arrow.RecordBatch{rec}}
	for _, c := range children {
		sc, recs, err := t.query(ctx, strings.ReplaceAll(c.spec.SQL, "{{cur}}", c.rel))
		if err != nil {
			res.Release()
			return nil, fmt.Errorf("json_flatten_child %q: %w", c.spec.Table, err)
		}
		res.Children = append(res.Children, ChildResult{Name: c.spec.Table, PKCol: c.spec.PKCol, Schema: sc, Recs: recs})
	}
	return res, nil
}
