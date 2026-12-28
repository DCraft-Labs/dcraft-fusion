package delta

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RoaringBitmap/roaring/v2/roaring64"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"gocloud.dev/blob"
	"gocloud.dev/blob/fileblob"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse/trial"
)

// rows reads the newest version of a table from the storage, as a list, so a key that is there
// twice is seen.
func rows(t *testing.T, d *destination, target *connect.Target) []map[string]string {
	t.Helper()
	ctx := context.Background()
	b, err := d.folder(target.Schema + "/" + target.Name + "/")
	if err != nil {
		t.Fatal(err)
	}
	x := &table{b: b}
	if err := x.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	var out []map[string]string
	for _, p := range x.snap.paths() {
		f := x.snap.files[p]
		hidden, err := f.DeletionVector.read(ctx, b)
		if err != nil {
			t.Fatal(err)
		}
		n := uint64(0)
		err = scan(ctx, b, f, x.schema, func(rec arrow.RecordBatch) error {
			for i := range int(rec.NumRows()) {
				if !hidden.Contains(n) {
					row := map[string]string{}
					for _, c := range target.Columns {
						row[c.Name] = shown(rec.Column(place(x.schema, c.Name)), i)
					}
					out = append(out, row)
				}
				n++
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if n != uint64(f.facts().NumRecords) {
			t.Fatalf("%s has %d rows, its statistics say %d", p, n, f.facts().NumRecords)
		}
	}
	return out
}

func shown(c arrow.Array, i int) string {
	if c.IsNull(i) {
		return "NULL"
	}
	if b, ok := c.(*array.Binary); ok {
		return fmt.Sprintf("%x", b.Value(i))
	}
	return c.ValueStr(i)
}

func byID(t *testing.T, list []map[string]string) map[string]map[string]string {
	t.Helper()
	out := map[string]map[string]string{}
	for _, r := range list {
		if out[r["id"]] != nil {
			t.Fatalf("the key %s is there twice", r["id"])
		}
		out[r["id"]] = r
	}
	return out
}

var want = map[string]string{"id": "1", "Part `x": "a'\\b", "ok": "true", "small": "-7", "f": "1.5", "d": "0.1", "price": "-19.9",
	"big": "1234567890123456789012345678.0123456789", "day": "2026-12-24", "at": "2026-12-24T10:15:30.123456", "atz": "2026-12-24T10:15:30.123456Z",
	"clock": "10:15:30.5", "mail": "one", "raw": "00ff0a", "doc": `{"a":{"b":[1,"ü\n"]}}`, "list": "[1,2]", connect.Misfits: "NULL"}

func TestTrial(t *testing.T) {
	dir := t.TempDir()
	open := func() connect.Destination {
		d, err := start(func() (*blob.Bucket, error) {
			return fileblob.OpenBucket(dir, &fileblob.Options{NoTempDir: true, Metadata: fileblob.MetadataDontWrite})
		}, dir, 7, 0)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	look := open().(*destination)
	defer look.Close()
	trial.Run(t, open, "dw", "kunden", func(t *testing.T, target *connect.Target) map[string]map[string]string {
		return byID(t, rows(t, look, target))
	}, want)
}

func simple(name string) *connect.Target {
	return &connect.Target{Schema: "dw", Name: name, Keys: []string{"id"}, Columns: []connect.Column{{Name: "id", Type: connect.Long}, {Name: "mail", Type: connect.String}}}
}

func row(id int, mail string) connect.Row {
	return connect.Row{Key: []any{int64(id)}, Values: []any{int64(id), mail}}
}

func gone1(id int) connect.Row { return connect.Row{Key: []any{int64(id)}, Delete: true} }

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func mails(t *testing.T, d *destination, target *connect.Target) map[string]string {
	t.Helper()
	out := map[string]string{}
	for id, r := range byID(t, rows(t, d, target)) {
		out[id] = r["mail"]
	}
	return out
}

// Several writers change the same table at the same time, partly the same rows.
func TestManyWriters(t *testing.T) { manyWriters(t, newRAM().destination, 25) }

func manyWriters(t *testing.T, open func() *destination, batches int) {
	target, ctx := simple("shared"), context.Background()
	const writers = 5
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			d := open()
			defer d.Close()
			if err := d.Prepare(ctx, target); err != nil {
				t.Error(err)
			}
			for n := range batches {
				list := []connect.Row{row(1000*(w+1)+n, fmt.Sprint(w)), row(1, fmt.Sprint("shared ", w)), gone1(1000*(w+1) + n - 1)}
				if err := d.Apply(ctx, target, list); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	d := open()
	defer d.Close()
	got := mails(t, d, target)
	if !strings.HasPrefix(got["1"], "shared ") {
		t.Errorf("the shared row is %q", got["1"])
	}
	delete(got, "1")
	expect := map[string]string{}
	for w := range writers {
		expect[fmt.Sprint(1000*(w+1)+batches-1)] = fmt.Sprint(w)
	}
	if !reflect.DeepEqual(got, expect) {
		t.Errorf("there is %v, wanted %v", got, expect)
	}
}

// Every single call to the storage fails once, before or after it did its work. The batch is then
// sent again to a new destination, as the base does it.
func TestCrashAnywhere(t *testing.T) {
	batches := [][]connect.Row{{row(1, "a"), row(2, "b"), row(3, "c")}, {row(1, "A"), gone1(2)}, {row(2, "again"), row(4, "d"), gone1(3)}}
	for n := range 22 {
		batches = append(batches, []connect.Row{row(10+n, "x"), row(1, fmt.Sprint("A", n)), gone1(9 + n)})
	}
	expect := map[string]string{"1": "A21", "2": "again", "4": "d", "31": "x"}
	ctx, target := context.Background(), simple("t")
	run := func(failAt int, after bool) int {
		m := newRAM()
		m.failAt, m.after = failAt, after
		d := m.destination()
		again := func(step func() error) {
			t.Helper()
			for try := 0; ; try++ {
				err := step()
				if err == nil {
					return
				}
				if try > 1 || !strings.Contains(err.Error(), "broken") && !strings.Contains(err.Error(), "gone") {
					t.Fatalf("call %d (after %v): %v", failAt, after, err)
				}
				_ = d.Close()
				d = m.destination()
			}
		}
		for _, list := range batches {
			again(func() error {
				if err := d.Prepare(ctx, target); err != nil {
					return err
				}
				return d.Apply(ctx, target, list)
			})
		}
		calls := m.calls
		m.failAt = 0
		if got := mails(t, d, target); !reflect.DeepEqual(got, expect) {
			t.Fatalf("call %d (after %v): there is %v, wanted %v", failAt, after, got, expect)
		}
		_ = d.Close()
		return calls
	}
	all := run(0, false)
	for n := 1; n <= all; n++ {
		run(n, false)
		run(n, true)
	}
	t.Logf("%d calls failed in both ways", all)
}

func TestTidy(t *testing.T) {
	m, target, ctx := newRAM(), simple("small"), context.Background()
	d := m.destination()
	defer d.Close()
	ok(t, d.Prepare(ctx, target))
	expect := map[string]string{}
	for n := 1; n <= 100; n++ {
		ok(t, d.Apply(ctx, target, []connect.Row{row(n, fmt.Sprint(n)), row(n/2, "half")}))
		expect[fmt.Sprint(n)] = fmt.Sprint(n)
		expect[fmt.Sprint(n/2)] = "half"
	}
	if got := mails(t, d, target); !reflect.DeepEqual(got, expect) {
		t.Fatalf("there is %v", got)
	}
	x, err := d.table(target)
	ok(t, err)
	if len(x.snap.files) > 40 || len(m.names(".checkpoint.parquet")) < 3 {
		t.Errorf("%d files and %d checkpoints", len(x.snap.files), len(m.names(".checkpoint.parquet")))
	}

	// The state read from a checkpoint is the state read from the log alone.
	b, _ := d.folder("dw/small/")
	fromCheckpoint, err := load(ctx, b)
	ok(t, err)
	plain := empty()
	ok(t, plain.follow(ctx, b))
	plain.clean(time.Now().Add(-time.Hour).UnixMilli())
	if fromCheckpoint.checkpoint < 60 || !reflect.DeepEqual(text1(t, fromCheckpoint), text1(t, plain)) {
		t.Errorf("the checkpoint %d gives another state than the log", fromCheckpoint.checkpoint)
	}
	ok(t, b.Delete(ctx, logDir+"_last_checkpoint"))
	searched, err := load(ctx, b)
	ok(t, err)
	if !reflect.DeepEqual(text1(t, searched), text1(t, plain)) || searched.checkpoint < 60 {
		t.Error("without _last_checkpoint the state is another one")
	}

	// Nothing is deleted before its time, and everything unneeded afterwards.
	before := len(m.names(""))
	ok(t, d.cleanAll(ctx, time.Now().Add(25*time.Hour)))
	if now := len(m.names("")); now != before-1+1 && now != before {
		t.Errorf("%d objects became %d too early", before, now)
	}
	for k, o := range m.objects { // a day later than the note about the last cleaning
		if strings.HasSuffix(k, "cleaned") {
			o.ModTime = o.ModTime.Add(-48 * time.Hour)
		}
	}
	ok(t, d.cleanAll(ctx, time.Now().Add(8*24*time.Hour)))
	if data := m.names("part-"); len(data) != len(x.snap.files) {
		t.Errorf("%d data files are left for %d that are used", len(data), len(x.snap.files))
	}
	if entries := m.names(".json"); len(entries) > 45 {
		t.Errorf("%d log entries are left", len(entries))
	}
	if got := mails(t, d, target); !reflect.DeepEqual(got, expect) {
		t.Fatalf("after the cleaning there is %v", got)
	}

	// A writer that slept through this must not write a version that was deleted.
	ok(t, d.Apply(ctx, target, []connect.Row{row(7, "still fine")}))
	old := m.destination()
	defer old.Close()
	y, err := old.table(target)
	ok(t, err)
	y.snap = empty()
	y.snap.version, y.snap.protocol, y.snap.meta = 3, x.snap.protocol, x.snap.meta
	ok(t, y.check())
	ok(t, old.Apply(ctx, target, []connect.Row{row(8, "late")}))
	expect["7"], expect["8"] = "still fine", "late"
	if got := mails(t, d, target); !reflect.DeepEqual(got, expect) {
		t.Fatalf("after the late writer there is %v", got)
	}
}

// text1 is the state of a table without the change marks, which a checkpoint does not keep.
func text1(t *testing.T, s *snapshot) []string {
	var out []string
	for _, a := range s.all() {
		if a.Remove != nil {
			a.Remove.PartitionValues = nil
		}
		raw, err := json.Marshal(a)
		ok(t, err)
		out = append(out, string(raw))
	}
	slices.Sort(out)
	return out
}

func TestEraseRemovesTheBytes(t *testing.T) {
	m, target, ctx := newRAM(), simple("people"), context.Background()
	d := m.destination()
	defer d.Close()
	ok(t, d.Prepare(ctx, target))
	ok(t, d.Apply(ctx, target, []connect.Row{row(1, "anna@example.com"), row(2, "bob@example.com")}))
	ok(t, d.Apply(ctx, target, []connect.Row{row(1, "new@example.com")})) // the old row is only hidden
	n, err := d.Erase(ctx, target, "mail", []string{" ANNA@example.com"})
	ok(t, err)
	if n != 0 {
		t.Errorf("%d visible rows were erased", n)
	}
	ok(t, d.cleanAll(ctx, time.Now().Add(9*24*time.Hour)))
	for _, k := range m.names("") {
		if strings.Contains(string(m.bodies[k]), "anna@") {
			t.Errorf("%s still holds the person", k)
		}
	}
	if got := mails(t, d, target); !maps.Equal(got, map[string]string{"1": "new@example.com", "2": "bob@example.com"}) {
		t.Errorf("there is %v", got)
	}
}

func TestRefusals(t *testing.T) {
	ctx := context.Background()
	careless := newRAM()
	careless.careless = true
	d := careless.destination()
	var fatal error
	if fatal = d.Prepare(ctx, simple("t")); fatal == nil || !strings.Contains(fatal.Error(), "If-None-Match") {
		t.Errorf("a storage without conditions gives %v", fatal)
	}
	if left := careless.names(""); len(left) != 0 {
		t.Errorf("the check leaves %v", left)
	}
	_ = d.Close()

	for what, change := range map[string]func(*protocol, *metaData){
		"columnMapping": func(p *protocol, _ *metaData) {
			p.ReaderFeatures, p.WriterFeatures = append(p.ReaderFeatures, "columnMapping"), append(p.WriterFeatures, "columnMapping")
		},
		"changeDataFeed":   func(p *protocol, _ *metaData) { p.WriterFeatures = append(p.WriterFeatures, "changeDataFeed") },
		"append-only":      func(_ *protocol, m *metaData) { m.Configuration["delta.appendOnly"] = ptr("true") },
		"partitions":       func(_ *protocol, m *metaData) { m.PartitionColumns = []string{"mail"} },
		"deletion vectors": func(p *protocol, _ *metaData) { *p = protocol{MinReaderVersion: 1, MinWriterVersion: 2} },
		"a type or a rule": func(_ *protocol, m *metaData) {
			m.SchemaString = strings.Replace(m.SchemaString, `"string"`, `{"type":"array","elementType":"string","containsNull":true}`, 1)
		},
	} {
		m := newRAM()
		actions, err := create(simple("t"), 7)
		ok(t, err)
		change(actions[0].Protocol, actions[1].MetaData)
		b, _ := m.open()
		done, err := empty().commit(ctx, blob.PrefixedBucket(b, "dw/t/"), "CREATE", actions)
		if err != nil || !done {
			t.Fatal(done, err)
		}
		d := m.destination()
		if err := d.Prepare(ctx, simple("t")); err == nil || !strings.Contains(err.Error(), what) {
			t.Errorf("%s: %v", what, err)
		}
		_ = d.Close()
	}

	for _, bad := range []*connect.Target{simple("../x"), simple("a/b"), simple(""), simple("_x"), {Schema: "dw", Name: "t"},
		{Schema: "dw", Name: "t", Keys: []string{"a b"}, Columns: []connect.Column{{Name: "a b"}, {Name: "A_B"}}}} {
		if usable(bad) == nil {
			t.Errorf("%s.%s was accepted", bad.Schema, bad.Name)
		}
	}
	for _, set := range []connect.Settings{{}, {"bucket": "b"}, {"bucket": "b", "storage": "ftp"}, {"bucket": "b", "folder": "a/../b", "sign_in": own},
		{"bucket": "b", "storage": "Google Cloud Storage", "sign_in": "access key"}, {"bucket": "b", "storage": "Azure Blob Storage", "account": "x.evil.example", "sign_in": own},
		{"bucket": "b", "storage": "Azure Blob Storage", "account": "abc", "endpoint": "http://plain.example", "sign_in": own},
		{"bucket": "b", "sign_in": own, "endpoint": "file:///etc"}, {"bucket": "b", "sign_in": own, "keep_days": 0}} {
		if d, err := open(ctx, set); err == nil {
			t.Errorf("%v was accepted", set)
			_ = d.Close()
		}
	}
}

// The examples of the protocol text.
func TestVectorsOfTheProtocol(t *testing.T) {
	// The inline example is in the older form with another magic number. The bitmap in it is the same.
	old, err := fromZ85("wi5b=000010000siXQKl0rr91000f55c8Xg0@@D72lkbi5=-{L")
	ok(t, err)
	m := newRAM()
	b, _ := m.open()
	list, err := writeVectors(context.Background(), b, []*roaring64.Bitmap{roaring64.BitmapOf(1 << 33), roaring64.BitmapOf(3, 4, 7, 11, 18, 29)})
	ok(t, err)
	file := m.bodies[m.names("deletion_vector_")[0]]
	at := int(*list[1].Offset) + 4 + 4 + 8 + 4 // size, magic, count of buckets, bucket
	if !bytes.Equal(old[12:], file[at:len(file)-4]) || list[1].Cardinality != 6 {
		t.Errorf("the bitmap is %x, wanted %x", file[at:len(file)-4], old[12:])
	}
	for i, wanted := range [][]uint64{{1 << 33}, {3, 4, 7, 11, 18, 29}} {
		set, err := list[i].read(context.Background(), b)
		ok(t, err)
		if got := set.ToArray(); !slices.Equal(got, wanted) {
			t.Errorf("the vector holds %v", got)
		}
	}
	file[at] ^= 1
	if _, err := list[1].read(context.Background(), b); err == nil {
		t.Error("a damaged vector was read")
	}
	if _, err := (&vector{StorageType: "i", PathOrInlineDv: toZ85(old), SizeInBytes: 40, Cardinality: 6}).read(context.Background(), nil); err == nil {
		t.Error("a vector in an unknown form was read")
	}
	v := &vector{StorageType: "u", PathOrInlineDv: "ab^-aqEH.-t@S}K{vb[*k^"}
	if name, err := v.name(); err != nil || name != "ab/deletion_vector_d2c639aa-8816-431a-aaf6-d3fe2512ff61.bin" {
		t.Errorf("the name is %s, %v", name, err)
	}
}

func TestDroppedTable(t *testing.T) {
	m, target, ctx := newRAM(), simple("t"), context.Background()
	d := m.destination()
	defer d.Close()
	ok(t, d.Prepare(ctx, target))
	ok(t, d.Apply(ctx, target, []connect.Row{row(1, "a")}))
	clear(m.bodies)
	clear(m.objects)
	if err := d.Apply(ctx, target, []connect.Row{row(2, "b")}); err == nil || errors.Is(err, errLost) || !strings.Contains(err.Error(), "gone") {
		t.Errorf("a dropped table gives %v", err)
	}
	if left := m.names(".json"); len(left) != 0 {
		t.Errorf("a version was written into a dropped table: %v", left)
	}
}

// Parquet keeps a row group in memory until it is full, so a large file must have several.
func TestRowGroups(t *testing.T) {
	m, target, ctx := newRAM(), simple("wide"), context.Background()
	d := m.destination()
	defer d.Close()
	ok(t, d.Prepare(ctx, target))
	var files []*addFile
	x, err := d.table(target)
	ok(t, err)
	random := rand.New(rand.NewPCG(1, 2))
	for n := range 5 {
		var list []connect.Row
		for i := range 2000 {
			raw := make([]byte, 10_000)
			for k := range raw {
				raw[k] = byte('a' + random.IntN(26))
			}
			list = append(list, row(n*2000+i, string(raw)))
		}
		f, err := x.store(ctx, target, list)
		ok(t, err)
		files = append(files, f)
	}
	one, err := x.rewrite(ctx, target, files, nil, false)
	ok(t, err)
	r, err := openParquet(bytes.NewReader(m.bodies["dw/wide/"+one.Path]))
	ok(t, err)
	if n := r.ParquetReader().NumRowGroups(); one.Size > 60e6 && n < 2 || n > 5 || r.ParquetReader().NumRows() != 10_000 {
		t.Errorf("%d bytes have %d row groups and %d rows", one.Size, n, r.ParquetReader().NumRows())
	}
	t.Logf("%d bytes in %d row groups", one.Size, r.ParquetReader().NumRowGroups())
}
