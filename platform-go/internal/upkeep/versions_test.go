package upkeep

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/lake/laketest"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/table"
)

// wantVersion is a version as a person would write it down.
type wantVersion struct {
	id, from, to int64 // to 0: current
	val, op      string
}

// stream stands for the sink: it writes changes and marks, and knows which versions they make.
type stream struct {
	t       *testing.T
	base    *laketest.Writer
	cat     catalog.Catalog
	id      table.Identifier
	entry   int
	clock   int64
	rows    []sent
	want    []wantVersion
	current map[int64]int // place in want
	loaded  map[int64]bool
}

type sent struct {
	id    int64
	val   string
	op    string
	at    int64
	order string
}

func newStream(t *testing.T, version int) *stream {
	t.Helper()
	w := laketest.New(t, version)
	base := w.Table(t)
	id := iceberg.PrimitiveTypes
	sc := iceberg.NewSchemaWithIdentifiers(0, []int{1}, iceberg.NestedField{ID: 1, Name: "id", Type: id.Int64, Required: true}, iceberg.NestedField{ID: 2, Name: "val", Type: id.String},
		iceberg.NestedField{ID: 3, Name: opColumn, Type: id.String}, iceberg.NestedField{ID: 4, Name: atColumn, Type: id.TimestampTz}, iceberg.NestedField{ID: 5, Name: orderColumn, Type: id.String})
	s := &stream{t: t, base: w, cat: base.Catalog(), id: table.Identifier{"s", "t_changes"}, clock: 1000, current: map[int64]int{}}
	if _, err := s.cat.CreateTable(context.Background(), s.id, sc, catalog.WithProperties(iceberg.Properties{"format-version": fmt.Sprint(version)})); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *stream) order() string { return fmt.Sprintf("%011d%05d", s.entry, len(s.rows)) }

func (s *stream) open(name string) *lake.Table {
	s.t.Helper()
	t, err := s.cat.LoadTable(context.Background(), table.Identifier{"s", name})
	if err != nil {
		s.t.Fatal(err)
	}
	return lake.NewTable(s.cat, t, lake.Settings{})
}

// end closes the current version of a row.
func (s *stream) end(id, at int64) {
	if n, ok := s.current[id]; ok {
		s.want[n].to = at
		delete(s.current, id)
	}
}

func (s *stream) change(op string, id int64, val string) {
	s.clock += 3
	s.rows = append(s.rows, sent{id, val, op, s.clock, s.order()})
	if s.loaded != nil {
		s.loaded[id] = true
	}
	n, there := s.current[id]
	switch {
	case op == "D":
		s.end(id, s.clock)
	case op == "L" && there && s.want[n].val == val:
	default:
		s.end(id, s.clock)
		s.current[id] = len(s.want)
		s.want = append(s.want, wantVersion{id: id, from: s.clock, val: val, op: op})
	}
}

// send appends the collected changes as one entry, n times.
func (s *stream) send(n int) {
	s.t.Helper()
	ctx := context.Background()
	for range n {
		t := s.open("t_changes")
		sc, err := table.SchemaToArrowSchema(t.Schema(), nil, true, false)
		if err != nil {
			s.t.Fatal(err)
		}
		b := array.NewRecordBuilder(memory.DefaultAllocator, sc)
		for _, r := range s.rows {
			b.Field(0).(*array.Int64Builder).Append(r.id)
			if r.op == "D" {
				b.Field(1).AppendNull()
			} else {
				b.Field(1).(*array.StringBuilder).Append(r.val)
			}
			b.Field(2).(*array.StringBuilder).Append(r.op)
			b.Field(3).(*array.TimestampBuilder).Append(arrow.Timestamp(r.at * 1000))
			b.Field(4).(*array.StringBuilder).Append(r.order)
		}
		rec := b.NewRecordBatch()
		tx := t.NewTransaction()
		delta := tx.NewRowDelta(iceberg.Properties{"cdc.epoch": "1", "cdc.safe_pos": fmt.Sprintf("[%d]", s.entry)})
		for df, err := range table.WriteRecords(ctx, t.Table, sc, func(yield func(arrow.RecordBatch, error) bool) { yield(rec, nil) }) {
			if err != nil {
				s.t.Fatal(err)
			}
			delta.AddRows(df)
		}
		if err := delta.Commit(ctx); err != nil {
			s.t.Fatal(err)
		}
		if _, err := tx.Commit(ctx); err != nil {
			s.t.Fatal(err)
		}
		b.Release()
	}
	s.entry, s.rows = s.entry+1, nil
}

func (s *stream) set(props iceberg.Properties) {
	s.t.Helper()
	tx := s.open("t_changes").NewTransaction()
	if err := tx.SetProperties(props); err != nil {
		s.t.Fatal(err)
	}
	if _, err := tx.Commit(context.Background()); err != nil {
		s.t.Fatal(err)
	}
}

func (s *stream) mark(kind, more string) {
	s.clock += 3
	s.set(iceberg.Properties{markProperty + s.order() + "." + kind: fmt.Sprintf(`{"at":%d%s}`, s.clock, more)})
}

// begin switches the history on: the versions of the table's rows begin now.
func (s *stream) begin() {
	snap := s.base.Table(s.t).CurrentSnapshot()
	raw, _ := json.Marshal(lake.Snapshot{ID: snap.SnapshotID, Sequence: snap.SequenceNumber, Manifests: snap.ManifestList})
	s.mark("s", ","+strings.Trim(string(raw), "{}"))
	for id := range s.current {
		if s.base.Model[fmt.Sprint(id)] != s.want[s.current[id]].val {
			s.end(id, s.clock)
		}
	}
	for text, val := range s.base.Model {
		var id int64
		_, _ = fmt.Sscan(text, &id)
		if _, there := s.current[id]; !there {
			s.current[id] = len(s.want)
			s.want = append(s.want, wantVersion{id: id, from: s.clock, val: val, op: "S"})
		}
	}
}

func (s *stream) truncate() {
	s.mark("t", "")
	for id := range s.current {
		s.end(id, s.clock)
	}
	s.entry++
}

// reload reads the living rows again, of which the capture missed some changes.
func (s *stream) reload(r *rand.Rand, keys int64) (finish func()) {
	from := s.order()
	s.set(iceberg.Properties{reloadFrom: "x " + from})
	s.loaded = map[int64]bool{}
	for id := range keys {
		if n, there := s.current[id]; there && r.IntN(4) > 0 {
			s.change("L", id, s.want[n].val)
		} else if r.IntN(6) == 0 {
			s.change("L", id, "found")
		}
	}
	s.send(1)
	return func() {
		s.mark("r", fmt.Sprintf(`,"from":%q`, from))
		s.set(iceberg.Properties{reloadFrom: "x done"})
		for id := range s.current {
			if !s.loaded[id] {
				s.end(id, s.clock)
			}
		}
		s.entry++
		s.loaded = nil
	}
}

// crash stops a job at one of its commits, sometimes after the catalog has done it.
type crash struct {
	catalog.Catalog
	left  *int
	after bool
}

var errCrash = errors.New("the job was killed")

func (c crash) LoadTable(ctx context.Context, id table.Identifier) (*table.Table, error) {
	t, err := c.Catalog.LoadTable(ctx, id)
	if err != nil {
		return nil, err
	}
	return table.New(id, t.Metadata(), t.MetadataLocation(), t.FS, c), nil
}

func (c crash) CommitTable(ctx context.Context, id table.Identifier, reqs []table.Requirement, updates []table.Update) (table.Metadata, string, error) {
	if *c.left--; *c.left < 0 {
		if c.after && *c.left == -1 {
			_, _, _ = c.Catalog.CommitTable(ctx, id, reqs, updates)
		}
		return nil, "", errCrash
	}
	return c.Catalog.CommitTable(ctx, id, reqs, updates)
}

// killed runs a job that dies after some commits.
func (s *stream) killed(commits int, after bool) {
	s.t.Helper()
	whole := s.cat
	s.cat = crash{whole, &commits, after}
	defer func() { s.cat = whole }()
	if _, err := s.try(); err != nil && !errors.Is(err, errCrash) {
		s.t.Fatal(err)
	}
}

func (s *stream) job() *historyResult {
	s.t.Helper()
	res, err := s.try()
	if err != nil {
		s.t.Fatal(err)
	}
	return res
}

func (s *stream) try() (*historyResult, error) {
	s.t.Helper()
	ctx := context.Background()
	v := &versions{job: &contract.Job{ID: "j", Kind: jobHistory}, changes: s.open("t_changes"), hash: lake.NewHasher(), res: &historyResult{},
		base: func(context.Context) (*lake.Table, error) { return s.open("t"), nil }}
	if t, err := s.cat.LoadTable(ctx, table.Identifier{"s", "t_history"}); err == nil {
		v.hist = lake.NewTable(s.cat, t, lake.Settings{})
	} else if v.hist, err = createHistory(ctx, v.changes); err != nil {
		s.t.Fatal(err)
	}
	return v.res, v.run(ctx)
}

func (s *stream) check(when string) {
	s.t.Helper()
	var got []wantVersion
	_, recs, err := s.open("t_history").Scan().ToArrowRecords(context.Background())
	if err != nil {
		s.t.Fatal(err)
	}
	for rec, err := range recs {
		if err != nil {
			s.t.Fatal(err)
		}
		col := func(name string) arrow.Array { return rec.Column(rec.Schema().FieldIndices(name)[0]) }
		from, to, now := col(fromColumn).(*array.Timestamp), col(toColumn).(*array.Timestamp), col(nowColumn).(*array.Boolean)
		for i := range int(rec.NumRows()) {
			g := wantVersion{id: col("id").(*array.Int64).Value(i), val: col("val").ValueStr(i), op: col(opColumn).ValueStr(i), from: int64(from.Value(i)) / 1000}
			if to.IsValid(i) {
				g.to = int64(to.Value(i)) / 1000
			}
			if now.Value(i) != to.IsNull(i) {
				s.t.Fatalf("%s: a version is current and has an end, or neither", when)
			}
			got = append(got, g)
		}
		rec.Release()
	}
	sorted := func(l []wantVersion) []string {
		var out []string
		for _, x := range l {
			out = append(out, fmt.Sprintf("%04d %07d-%07d %s %s", x.id, x.from, x.to, x.op, x.val))
		}
		slices.Sort(out)
		return out
	}
	g, w := sorted(got), sorted(s.want)
	if !slices.Equal(g, w) {
		for i := range max(len(g), len(w)) {
			if i >= len(g) || i >= len(w) || g[i] != w[i] {
				s.t.Fatalf("%s: %d versions, want %d. The first difference:\n%q\n%q", when, len(g), len(w), g[i:min(i+3, len(g))], w[i:min(i+3, len(w))])
			}
		}
	}
}

// Whatever happens in the stream, and wherever the jobs stop, the history has exactly the versions there were.
func TestHistory(t *testing.T) {
	rows := passRows
	defer func() { passRows = rows }()
	for seed := range uint64(4) {
		version := 2 + int(seed%2)
		r := rand.New(rand.NewPCG(seed, 11))
		passRows = []int64{25, 100, rows}[seed%3]
		s := newStream(t, version)
		for range 3 {
			if err := s.base.Batch(r, 40, 80); err != nil {
				t.Fatal(err)
			}
		}
		s.begin()
		var finish func()
		for round := range 30 {
			for range 1 + r.IntN(30) {
				s.change([]string{"I", "U", "U", "D"}[r.IntN(4)], r.Int64N(80), fmt.Sprintf("v%d", r.IntN(1000)))
			}
			s.send(1 + r.IntN(5)/4)
			switch n := r.IntN(20); {
			case n == 0 && finish == nil:
				s.truncate()
			case n < 3 && finish == nil:
				finish = s.reload(r, 80)
			case n < 8 && finish != nil:
				finish()
				finish = nil
			case n == 8 && finish == nil: // off and on again, with changes in between that nobody noted
				if err := s.base.Batch(r, 40, 80); err != nil {
					t.Fatal(err)
				}
				s.begin()
			}
			if r.IntN(3) == 0 {
				s.killed(r.IntN(8), r.IntN(2) == 0)
			}
			if r.IntN(4) == 0 {
				s.job()
				s.check(fmt.Sprintf("seed %d, round %d", seed, round))
			}
		}
		if finish != nil {
			finish()
		}
		res := s.job()
		s.check(fmt.Sprintf("seed %d, end", seed))
		if res.Current != int64(len(s.current)) {
			t.Fatalf("%d current rows, want %d", res.Current, len(s.current))
		}
		left := s.open("t_changes")
		if files, _, err := left.Files(context.Background()); err != nil || len(files.Data) > 0 {
			t.Fatalf("%d files with used changes are left, %v", len(files.Data), err)
		}
		for k := range left.Properties() {
			if strings.HasPrefix(k, markProperty) {
				t.Fatalf("the mark %s is left", k)
			}
		}
		if p := s.open("t_history").Position(); p["cdc.safe_pos"] != left.Position()["cdc.safe_pos"] {
			t.Fatalf("position %v", p)
		}
	}
}

// Rows that got new columns, and nested ones, keep their values in the history.
func TestHistoryFollowsColumns(t *testing.T) {
	ctx := context.Background()
	s := newStream(t, 2)
	s.change("I", 1, "a")
	s.send(1)
	s.job()
	tx := s.open("t_changes").NewTransaction()
	person := &iceberg.StructType{FieldList: []iceberg.NestedField{{Name: "town", Type: iceberg.PrimitiveTypes.String}, {Name: "tags", Type: &iceberg.ListType{Element: iceberg.PrimitiveTypes.String}}}}
	if err := tx.UpdateSchema(true, false).AddColumn([]string{"person"}, person, "", false, nil).Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	now := s.open("t_changes")
	sc, err := table.SchemaToArrowSchema(now.Schema(), nil, true, false)
	if err != nil {
		t.Fatal(err)
	}
	for i, text := range []string{
		`[{"id":1,"val":"b","_change_op":"U","_change_at":"2026-01-01T00:00:00Z","_change_order":"0000000000900001","person":{"town":"Bonn","tags":["x","y"]}}]`,
		`[{"id":1,"val":"b","_change_op":"L","_change_at":"2026-01-01T00:00:01Z","_change_order":"0000000000900002","person":{"town":"Bonn","tags":["x","y"]}},
		  {"id":2,"val":"c","_change_op":"L","_change_at":"2026-01-01T00:00:01Z","_change_order":"0000000000900003","person":{"tags":["z"]}}]`,
		`[{"id":1,"val":"b","_change_op":"L","_change_at":"2026-01-01T00:00:02Z","_change_order":"0000000000900004","person":{"town":"Bonn","tags":["x"]}}]`,
	} {
		rec, _, err := array.RecordFromJSON(memory.DefaultAllocator, sc, strings.NewReader(text))
		if err != nil {
			t.Fatal(err)
		}
		tx, now := s.open("t_changes").NewTransaction(), s.open("t_changes")
		delta := tx.NewRowDelta(nil)
		for df, err := range table.WriteRecords(ctx, now.Table, sc, func(yield func(arrow.RecordBatch, error) bool) { yield(rec, nil) }) {
			if err != nil {
				t.Fatal(err)
			}
			delta.AddRows(df)
		}
		if err := delta.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		res := s.job()
		if want := []int64{1, 1, 1}[i]; res.Versions != want {
			t.Fatalf("part %d made %d versions, want %d", i, res.Versions, want)
		}
	}
	_, recs, err := s.open("t_history").Scan().ToArrowRecords(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rec, err := range recs {
		if err != nil {
			t.Fatal(err)
		}
		for i := range int(rec.NumRows()) {
			got = append(got, fmt.Sprint(rec.Column(0).ValueStr(i), rec.Column(rec.Schema().FieldIndices("person")[0]).ValueStr(i)))
		}
	}
	slices.Sort(got)
	if want := []string{`1(null)`, `1{"tags":["x","y"],"town":"Bonn"}`, `1{"tags":["x"],"town":"Bonn"}`, `2{"tags":["z"],"town":null}`}; !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
}
