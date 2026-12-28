package files

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/files/feedtest"
)

// bucket is a store in memory.
type bucket struct {
	mu    sync.Mutex
	files map[string]object
	data  map[string][]byte
	next  int
}

func (b *bucket) put(name, text string, at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.next++
	b.files[name] = object{Name: name, Version: fmt.Sprint(b.next), Size: int64(len(text)), Modified: at}
	b.data[name] = []byte(text)
}

func (b *bucket) list(_ context.Context, prefix string, each func(object) error) error {
	b.mu.Lock()
	var all []object
	for name, o := range b.files {
		if strings.HasPrefix(name, prefix) {
			all = append(all, o)
		}
	}
	b.mu.Unlock()
	slices.SortFunc(all, func(x, y object) int { return strings.Compare(x.Name, y.Name) })
	for _, o := range all {
		if err := each(o); err != nil {
			return err
		}
	}
	return nil
}

func (b *bucket) open(_ context.Context, o object, from, length int64) (io.ReadCloser, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.files[o.Name].Version != o.Version {
		return nil, errChanged
	}
	return io.NopCloser(bytes.NewReader(b.data[o.Name][from : from+length])), nil
}

func (b *bucket) explain(doing string, err error) error { return fmt.Errorf("%s: %w", doing, err) }
func (b *bucket) Close() error                          { return nil }

func newBucket(kind string) *bucket {
	b := &bucket{files: map[string]object{}, data: map[string][]byte{}}
	connect.RegisterSource(kind, func(_ context.Context, set connect.Settings) (connect.Source, error) {
		o, err := parse(set)
		if err != nil {
			return nil, err
		}
		o.every = 200 * time.Millisecond
		return &source{o: o, st: b}, nil
	})
	return b
}

func key(name string, row int) string { return fmt.Sprintf(`{"_file":%q,"_row":%d}`, name, row) }

func TestLateAndChangedFiles(t *testing.T) {
	b := newBucket("files_test_a")
	now := time.Now()
	b.put("in/2.csv", "id,name\n1,a\n2,b\n3,c\n", now)
	b.put("in/skip.log", "nothing", now)
	run := feedtest.New(t, "files_test_a", tableSchema, map[string]any{"tables": "t = in/*.csv"}, "t")
	run.Start()
	run.Wait("the first load", func() bool { return run.Loads() == 1 && len(run.Rows("t")) == 3 })

	// Arrives later, but with an older time and an earlier name.
	b.put("in/1.csv", "id,name\n007,late\n", now.Add(-48*time.Hour))
	run.Wait("the late file", func() bool { return strings.Contains(run.Rows("t")[key("in/1.csv", 1)], `"007"`) })

	run.Stop()
	before := run.Events("t")
	b.put("in/2.csv", "id,name\n1,new\n", now.Add(-24*time.Hour)) // shorter, changed while nobody looked
	b.put("in/3.csv", "id,name\n9,z\n", now.Add(-72*time.Hour))
	run.Start()
	run.Wait("the changed file", func() bool {
		rows := run.Rows("t")
		return len(rows) == 3 && strings.Contains(rows[key("in/2.csv", 1)], "new") && rows[key("in/3.csv", 1)] != ""
	})
	time.Sleep(500 * time.Millisecond)
	if n := run.Events("t") - before; n != 4 { // one changed, two deleted, one new
		t.Fatalf("%d changes were sent after the restart, want 4", n)
	}
	if e := run.Errors(); e != "" {
		t.Fatal(e)
	}
}

func TestCrashInsideFile(t *testing.T) {
	b := newBucket("files_test_b")
	var text strings.Builder
	for i := range 3000 {
		fmt.Fprintf(&text, "{\"id\":%d,\"price\":%d.50}\n", i, i)
	}
	var packed bytes.Buffer
	z := gzip.NewWriter(&packed)
	_, _ = z.Write([]byte(text.String()))
	_ = z.Close()
	run := feedtest.New(t, "files_test_b", tableSchema, map[string]any{"tables": "t = **/*.json.gz"}, "t")
	run.Start()
	run.Wait("an empty load", func() bool { return run.Loads() == 1 })
	run.Stop()
	b.put("x/y/a.json.gz", packed.String(), time.Now())
	run.Start()
	run.Wait("all rows", func() bool { return len(run.Rows("t")) == 3000 })
	run.Crash()
	b.put("x/y/a.json.gz", packed.String(), time.Now())
	run.Start()
	run.Wait("the rows again", func() bool { return run.Events("t") >= 6000 })
	if n := len(run.Rows("t")); n != 3000 {
		t.Fatalf("%d rows, want 3000", n)
	}
}

func TestBrokenFileStops(t *testing.T) {
	b := newBucket("files_test_c")
	b.put("a.csv", "id,name\n1,a\n2\n3,secretvalue\n", time.Now())
	run := feedtest.New(t, "files_test_c", tableSchema, map[string]any{"tables": "t = *.csv"}, "t")
	run.Start()
	run.Wait("an error", func() bool { return run.Errors() != "" })
	if e := run.Errors(); !strings.Contains(e, "a.csv") || !strings.Contains(e, "line 3") || strings.Contains(e, "secretvalue") {
		t.Fatal(e)
	}
}

func TestNamedKeysNewestFileWins(t *testing.T) {
	b := newBucket("files_test_d")
	now := time.Now()
	b.put("a.csv", "id;amount\n1;5,00\n", now)
	b.put("b.csv", "id;amount\n1;4.00\n2;1.00\n", now.Add(-time.Hour))
	run := feedtest.New(t, "files_test_d", tableSchema, map[string]any{"tables": "t = *.csv", "key_fields": "t: id",
		"csv_delimiter": ";", "column_types": "t: id long, amount decimal(10,2)"}, "t")
	run.Start()
	run.Wait("the load", func() bool { return run.Loads() == 1 })
	rows := run.Rows("t")
	if len(rows) != 2 || rows[`{"id":1}`] != `{"amount":"5,00","id":1}` {
		t.Fatal(rows)
	}
}

// Above exactFiles only groups are saved. New files must still be told apart after a restart.
func TestIndexGroups(t *testing.T) {
	x := &index{files: map[uint64]seen{}}
	var all []listed
	for i := range 100_000 {
		f := listed{id: idOf(fmt.Sprint("file", i)), ver: uint64(i + 1), modified: int64(i)}
		all = append(all, f)
		x.files[f.id] = seen{ver: f.ver, rows: 10}
	}
	gone := idOf("gone")
	x.files[gone] = seen{ver: 5, rows: 7, gone: true}
	raw, _ := json.Marshal(x.save())
	if len(raw) > 400<<10 {
		t.Fatalf("the state has %d bytes", len(raw))
	}
	late := listed{id: idOf("late"), ver: 1, modified: -5}
	fresh := listed{id: idOf("fresh"), ver: 1, modified: 1 << 40}
	changed := all[500]
	all[500].ver = 999_999_999
	all = append(all, late, fresh)
	var st indexState
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	y, err := loadIndex(&st)
	if err != nil {
		t.Fatal(err)
	}
	if err := y.resolve(all); err != nil {
		t.Fatal(err)
	}
	again := 0
	for _, f := range all {
		if y.files[f.id].ver != f.ver {
			again++
		}
	}
	for _, id := range []uint64{late.id, fresh.id, changed.id} {
		if k := y.files[id]; k.ver == 1 || k.ver == 999_999_999 {
			t.Fatalf("a file that was never read counts as read: %+v", k)
		}
	}
	if y.files[changed.id].rows != 10 || y.files[gone].rows != 7 {
		t.Fatal("the number of rows to delete was forgotten")
	}
	if again > 40 { // the three, and the others in the group of the changed one
		t.Fatalf("%d files are read again", again)
	}
}

func TestParquet(t *testing.T) {
	schema := arrow.NewSchema([]arrow.Field{{Name: "id", Type: arrow.PrimitiveTypes.Int64}, {Name: "price", Type: &arrow.Decimal128Type{Precision: 9, Scale: 2}, Nullable: true},
		{Name: "at", Type: &arrow.TimestampType{Unit: arrow.Microsecond, TimeZone: "UTC"}}, {Name: "tags", Type: arrow.ListOf(arrow.BinaryTypes.String)}}, nil)
	rb := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	for i := range 2500 {
		rb.Field(0).(*array.Int64Builder).Append(int64(i))
		if i == 1 {
			rb.Field(1).AppendNull()
		} else {
			rb.Field(1).(*array.Decimal128Builder).Append(decimal128.FromI64(-1990))
		}
		rb.Field(2).(*array.TimestampBuilder).Append(1798131600123456)
		l := rb.Field(3).(*array.ListBuilder)
		l.Append(true)
		l.ValueBuilder().(*array.StringBuilder).Append("x")
	}
	var out bytes.Buffer
	w, err := pqarrow.NewFileWriter(schema, &out, parquet.NewWriterProperties(), pqarrow.DefaultWriterProps())
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Write(rb.NewRecordBatch()); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	b := &bucket{files: map[string]object{}, data: map[string][]byte{}}
	b.put("a.parquet", out.String(), time.Now())
	c, err := openParquet(context.Background(), b, b.files["a.parquet"], "")
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()
	if err := c.skip(1); err != nil {
		t.Fatal(err)
	}
	n, text := 1, ""
	for ; ; n++ {
		row, _, err := c.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if n <= 2 {
			raw, _ := json.Marshal(row)
			text += string(raw)
		}
	}
	want := `{"at":"2026-12-24T17:00:00.123456Z","id":1,"price":null,"tags":["x"]}{"at":"2026-12-24T17:00:00.123456Z","id":2,"price":"-19.90","tags":["x"]}`
	if n != 2500 || text != want {
		t.Fatalf("%d rows, %s", n, text)
	}
	if c.cols[1].Type != connect.Decimal || *c.cols[1].Scale != 2 || c.cols[2].Type != connect.Timestamptz {
		t.Fatal(c.cols)
	}
}
