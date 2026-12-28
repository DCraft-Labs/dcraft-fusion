package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog/hadoop"
	"github.com/apache/iceberg-go/table"
)

// v3Writer writes v3 tables to a folder, without a catalog server.
func v3Writer(t *testing.T, dir string, buckets int) *Writer {
	t.Helper()
	cat, err := hadoop.NewCatalog(context.Background(), "test", dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &Writer{conn: "c", schemas: &schemas{byID: map[int64][]SourceColumn{}}, buckets: buckets, rowsBS: 100, cat: cat, version: 3,
		tables: map[string]*table.Table{}, srcSch: map[string]*arrow.Schema{}, applied: map[string]bool{}, createdBy: map[string]*loadID{}, vectors: map[string]*vectorTable{}}
}

type change struct {
	op  string
	key any // the "id" column
	val string
}

func message(t *testing.T, changes []change) string {
	t.Helper()
	type event struct {
		Op    string         `json:"op"`
		PK    map[string]any `json:"pk"`
		Pos   []int          `json:"pos"`
		After map[string]any `json:"after,omitempty"`
	}
	var events []event
	for i, c := range changes {
		e := event{Op: c.op, PK: map[string]any{"id": c.key}, Pos: []int{1, i + 1, 0}}
		if c.op != "DELETE" {
			e.After = map[string]any{"id": c.key, "val": c.val}
		}
		events = append(events, e)
	}
	b, err := json.Marshal(map[string]any{"format": 2, "type": "cdc_transform", "dest_schema": "s", "dest_table": "t",
		"primary_keys": []string{"id"}, "epoch": 1, "safe_pos": []int{1, 0, 0}, "events": events})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func apply(t *testing.T, w *Writer, changes []change) {
	t.Helper()
	prepared := prepareOnly(t, w, changes)
	for _, p := range prepared {
		if _, err := w.Commit(context.Background(), p, Mark{Epoch: 1, Pos: Pos{1, 2, 3}}); err != nil {
			t.Fatal(err)
		}
	}
}

func prepareOnly(t *testing.T, w *Writer, changes []change) []*Prepared {
	t.Helper()
	b := newBatch()
	if err := b.Add("1-1", message(t, changes)); err != nil {
		t.Fatal(err)
	}
	p, err := w.Prepare(context.Background(), b.Tables["s.t"], nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := b.Tables["s.t"].Rejected; len(r) > 0 {
		t.Fatalf("rejected: %+v", r)
	}
	return p
}

// contents reads the table through iceberg-go, which applies deletes itself.
func contents(t *testing.T, w *Writer) (rows map[string]string, tbl *table.Table) {
	t.Helper()
	return contentsOf(t, w, "s")
}

func contentsOf(t *testing.T, w *Writer, schema string) (rows map[string]string, tbl *table.Table) {
	t.Helper()
	ctx := context.Background()
	tbl, err := w.cat.LoadTable(ctx, table.Identifier{schema, "t"})
	if err != nil {
		t.Fatal(err)
	}
	return rowsOf(t, tbl), tbl
}

func rowsOf(t *testing.T, tbl *table.Table) map[string]string {
	t.Helper()
	_, recs, err := tbl.Scan().ToArrowRecords(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]string{}
	for rec, err := range recs {
		if err != nil {
			t.Fatal(err)
		}
		id, val := rec.Column(rec.Schema().FieldIndices("id")[0]), rec.Column(rec.Schema().FieldIndices("val")[0]).(*array.String)
		for i := range int(rec.NumRows()) {
			if _, twice := rows[id.ValueStr(i)]; twice {
				t.Fatalf("key %s is in the table twice", id.ValueStr(i))
			}
			rows[id.ValueStr(i)] = val.Value(i)
		}
		rec.Release()
	}
	return rows
}

type deletesOf struct{ equality, vectors, positions int }

func liveDeletes(t *testing.T, tbl *table.Table) (n deletesOf) {
	t.Helper()
	ctx := context.Background()
	fs, err := tbl.FS(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ms, err := tbl.CurrentSnapshot().Manifests(ctx, fs)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, m := range ms {
		for e, err := range m.Entries(ctx, fs, true) {
			if err != nil {
				t.Fatal(err)
			}
			switch df := e.DataFile(); {
			case table.IsDeletionVector(df):
				if seen[*df.ReferencedDataFile()] {
					t.Fatal("a data file has two deletion vectors")
				}
				seen[*df.ReferencedDataFile()] = true
				n.vectors++
			case df.ContentType() == iceberg.EntryContentEqDeletes:
				n.equality++
			case df.ContentType() == iceberg.EntryContentPosDeletes:
				n.positions++
			}
		}
	}
	return n
}

func limitKeys(t *testing.T, n int64) {
	old := vectorMemory.limit
	vectorMemory.limit = n
	t.Cleanup(func() { vectorMemory.limit = old })
}

// randomChanges changes the model and returns the same changes as one batch, each key once.
func randomChanges(r *rand.Rand, model map[string]string, n, keys, round int, key func(int) any) (out []change) {
	for _, i := range r.Perm(keys)[:n] {
		k := key(i)
		name := fmt.Sprint(k)
		_, there := model[name]
		switch {
		case there && r.IntN(4) == 0:
			out = append(out, change{op: "DELETE", key: k})
			delete(model, name)
		default:
			c := change{op: "UPDATE", key: k, val: fmt.Sprintf("v%d", round)}
			out = append(out, c)
			model[name] = c.val
		}
	}
	return out
}

func TestVectorsMatchModel(t *testing.T) {
	whole := func(i int) any { return i }
	text := func(i int) any { return fmt.Sprintf("%08x-key-%d", uint32(i)*2654435761, i) }
	for _, tc := range []struct {
		name    string
		key     func(int) any
		buckets int
		limit   int64 // keys in memory
		restart bool
	}{
		{"whole numbers", whole, 0, 1 << 20, false},
		{"buckets", whole, 4, 1 << 20, false},
		{"text", text, 4, 1 << 20, false},
		{"restarts", text, 3, 1 << 20, true},
		{"little memory", whole, 0, 1500, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limitKeys(t, vectorMemory.held.Load()+tc.limit)
			dir, r, model := t.TempDir(), rand.New(rand.NewPCG(1, 2)), map[string]string{}
			w := v3Writer(t, dir, tc.buckets)
			for round := range 25 {
				if tc.restart && round%5 == 4 {
					w = v3Writer(t, dir, tc.buckets)
				}
				apply(t, w, randomChanges(r, model, 250, 900, round, tc.key))
				got, tbl := contents(t, w)
				if !maps.Equal(got, model) {
					t.Fatalf("round %d: %d rows, want %d, or other values", round, len(got), len(model))
				}
				n := liveDeletes(t, tbl)
				if tc.limit > 10_000 && n.equality > 0 {
					t.Fatalf("round %d: %+v", round, n)
				}
				if round == 24 {
					t.Logf("deletes at the end: %+v, next row id %d", n, tbl.Metadata().(interface{ NextRowID() int64 }).NextRowID())
				}
			}
		})
	}
}

// A table larger than the limit gets equality deletes, and vectors again once there is room.
func TestVectorsFallBackAndReturn(t *testing.T) {
	w, r, model := v3Writer(t, t.TempDir(), 2), rand.New(rand.NewPCG(3, 4)), map[string]string{}
	key := func(i int) any { return i }
	seen := map[bool]bool{}
	for round := range 24 {
		if round%8 < 4 {
			limitKeys(t, vectorMemory.held.Load()+1<<20)
		} else {
			for _, v := range w.vectors {
				v.index.forgetKeys(func(*indexedFile) bool { return true })
			}
			limitKeys(t, vectorMemory.held.Load()+10)
		}
		before := 0
		if round > 0 {
			_, tbl := contents(t, w)
			before = liveDeletes(t, tbl).equality
		}
		apply(t, w, randomChanges(r, model, 200, 700, round, key))
		got, tbl := contents(t, w)
		if !maps.Equal(got, model) {
			t.Fatalf("round %d: %d rows, want %d, or other values", round, len(got), len(model))
		}
		seen[liveDeletes(t, tbl).equality > before] = true
	}
	if !seen[true] || !seen[false] {
		t.Fatalf("both ways should have been used: %v", seen)
	}
}

// Another writer commits between the preparation and the commit of a batch, and also rewrites a file.
func TestVectorsWithAnotherWriter(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	a, b := v3Writer(t, dir, 0), v3Writer(t, dir, 0)
	key := func(i int) any { return i }
	r, model := rand.New(rand.NewPCG(5, 6)), map[string]string{}
	for round := range 30 {
		w := []*Writer{a, b}[round%2] // the other one has an old view of the table
		waiting := prepareOnly(t, w, randomChanges(r, model, 100, 400, round, key))
		if round%6 == 5 { // merge files the way upkeep does, behind the back of both
			tbl, err := a.cat.LoadTable(ctx, table.Identifier{"s", "t"})
			if err != nil {
				t.Fatal(err)
			}
			tasks, err := tbl.Scan().PlanFiles(ctx)
			if err != nil {
				t.Fatal(err)
			}
			tx := tbl.NewTransaction()
			if _, err := tx.RewriteDataFiles(ctx, []table.CompactionTaskGroup{{Tasks: tasks}}, table.RewriteDataFilesOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
		}
		for _, p := range waiting {
			if _, err := w.Commit(ctx, p, Mark{Epoch: 1, Pos: Pos{1, 1, 1}}); err != nil {
				t.Fatal(err)
			}
		}
		if got, _ := contents(t, w); !maps.Equal(got, model) {
			t.Fatalf("round %d: %d rows, want %d, or other values", round, len(got), len(model))
		}
	}
}

// The same batch again after a crash changes nothing.
func TestVectorsSameBatchTwice(t *testing.T) {
	dir := t.TempDir()
	first := []change{{"INSERT", 1, "a"}, {"INSERT", 2, "b"}, {"INSERT", 3, "c"}}
	second := []change{{"UPDATE", 1, "x"}, {"DELETE", 2, ""}, {"INSERT", 4, "d"}}
	apply(t, v3Writer(t, dir, 0), first)
	apply(t, v3Writer(t, dir, 0), second)
	w := v3Writer(t, dir, 0)
	apply(t, w, second)
	got, tbl := contents(t, w)
	if want := map[string]string{"1": "x", "3": "c", "4": "d"}; !maps.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
	if s := tbl.CurrentSnapshot().Summary.Properties; s["cdc.safe_pos"] != "[1,2,3]" {
		t.Fatalf("summary: %v", s)
	}
}

func TestSnapshotBeginOpensGuard(t *testing.T) {
	g := &guards{load: &SnapshotGuard{touched: map[string]*touchedKeys{}}, truncations: Truncations{}, outside: map[string]bool{}, reloadIn: map[string]*loadID{}}
	batch := func(raws ...string) *Batch {
		b := newBatch()
		for _, raw := range raws {
			if err := b.Add("1-1", raw); err != nil {
				t.Fatal(err)
			}
		}
		g.filter("c", b)
		return b
	}
	begin := `{"format":2,"type":"snapshot_begin","connection_id":"c"}`
	loaded := func(key int) string {
		return strings.Replace(message(t, []change{{"INSERT", key, "loaded"}}), `"format"`, `"snapshot":true,"format"`, 1)
	}
	full := newBatch()
	if err := full.Add("1-1", message(t, []change{{"UPDATE", 9, "old"}})); err != nil {
		t.Fatal(err)
	}
	if err := full.Add("1-2", begin); !errors.Is(err, errNextBatch) {
		t.Fatalf("changes before the begin must stay in their own batch: %v", err)
	}
	batch(message(t, []change{{"UPDATE", 9, "old"}}))
	if c := batch(begin).guard; c.load != loadWaiting || !c.forget {
		t.Fatalf("not opened: %+v", c)
	}
	batch(message(t, []change{{"UPDATE", 1, "new"}}))
	if c := batch(begin).guard; c.forget {
		t.Fatal("the second begin forgot the changed keys")
	}
	if n := len(batch(loaded(1)).Tables["s.t"].Events); n != 0 {
		t.Fatal("a loaded row replaced a newer change")
	}
	if n := len(batch(loaded(9)).Tables["s.t"].Events); n != 1 {
		t.Fatal("a change from before the load kept a loaded row out")
	}
	if g.load.Since.After(time.Now()) || !g.load.Open {
		t.Fatal("the guard should be open")
	}
}

// Unity Catalog refuses equality deletes, bucket partitions and v2 tables. The sink must stop, not send them.
func TestUnityRules(t *testing.T) {
	w := v3Writer(t, t.TempDir(), 16)
	w.settings.Catalog = "unity"
	apply(t, w, []change{{"INSERT", 1, "a"}, {"INSERT", 2, "b"}})
	apply(t, w, []change{{"UPDATE", 1, "c"}, {"DELETE", 2, ""}})
	rows, tbl := contents(t, w)
	if !maps.Equal(rows, map[string]string{"1": "c"}) || liveDeletes(t, tbl).equality > 0 {
		t.Fatalf("rows %v, deletes %+v", rows, liveDeletes(t, tbl))
	}
	if spec := tbl.Spec(); spec.NumFields() != 0 || tbl.Properties()["write.parquet.compression-codec"] != "" {
		t.Fatal("no partitions or compression setting expected")
	}
	w.vectors = map[string]*vectorTable{}
	limitKeys(t, 0) // not what is held now: the tables of other tests may still give room
	p := prepareOnly(t, w, []change{{"UPDATE", 1, "d"}})
	if _, err := w.Commit(context.Background(), p[0], Mark{}); err == nil || !strings.Contains(err.Error(), "no equality deletes") {
		t.Fatalf("got %v", err)
	}

	old := v3Writer(t, t.TempDir(), 0)
	old.version = 2
	apply(t, old, []change{{"INSERT", 1, "a"}})
	old.forgetTables()
	old.settings.Catalog = "unity"
	if _, err := old.loadOrCreate(context.Background(), "s", "t", nil, ""); err == nil || !strings.Contains(err.Error(), "Databricks") {
		t.Fatalf("got %v", err)
	}
}
