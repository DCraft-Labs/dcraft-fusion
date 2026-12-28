package proof

import (
	"context"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/lake/laketest"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
)

// The scan must leave out rows that a delete file or a deletion vector removed.
func TestScanAppliesDeletes(t *testing.T) {
	ctx := context.Background()
	for _, version := range []int{2, 3} {
		w, r := laketest.New(t, version), rand.New(rand.NewPCG(4, uint64(version)))
		for range 5 {
			if err := w.Batch(r, 150, 300); err != nil {
				t.Fatal(err)
			}
		}
		tbl := w.Table(t)
		fields, err := lakeFields(tbl.Schema())
		if err != nil {
			t.Fatal(err)
		}
		p, err := newPlan(fields, nil, []string{"id"}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]sum{}
		if err := (&lakeRows{t: tbl}).scan(ctx, p, span{}, func(r record) error { got[splitKey(r.key, 1)[0]] = r.sum; return nil }); err != nil {
			t.Fatal(err)
		}
		if len(got) != len(w.Model) {
			t.Fatalf("format %d: %d rows, want %d", version, len(got), len(w.Model))
		}
		var h hasher
		for id, val := range w.Model {
			h.value(id, false)
			h.value(p.columns[1].form.canon(val), false)
			if got[id] != h.done() {
				t.Fatalf("format %d: row %s differs", version, id)
			}
		}
	}
}

func TestFormatThreeTypes(t *testing.T) {
	sc := iceberg.NewSchema(0,
		iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64, Required: true},
		iceberg.NestedField{ID: 2, Name: "at", Type: iceberg.PrimitiveTypes.TimestampNs},
		iceberg.NestedField{ID: 3, Name: "free", Type: iceberg.VariantType{}},
		iceberg.NestedField{ID: 4, Name: "list", Type: &iceberg.ListType{ElementID: 5, Element: iceberg.VariantType{}}},
		iceberg.NestedField{ID: 6, Name: "nothing", Type: iceberg.PrimitiveTypes.Unknown})
	fields, err := lakeFields(sc)
	if err != nil {
		t.Fatal(err)
	}
	p, err := newPlan(fields, nil, []string{"id"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if names := strings.Join(p.names(), ","); names != "id,at" || len(p.skipped) != 3 {
		t.Fatalf("compared %s, skipped %+v", names, p.skipped)
	}
	b := array.NewTimestampBuilder(memory.DefaultAllocator, &arrow.TimestampType{Unit: arrow.Nanosecond})
	b.Append(1_700_000_000_123_456_789)
	text, _, err := lakeText(b.NewArray(), 0, fMoment)
	if err != nil || text != fMoment.canon("2023-11-14 22:13:20.123456") {
		t.Fatalf("%s, %v", text, err)
	}
}

// Rows that the lake deletes because of their age count on neither side.
func TestRowsBeyondTheLimit(t *testing.T) {
	fields := []arrow.Field{{Name: "id", Type: arrow.PrimitiveTypes.Int64}, {Name: "At", Type: arrow.FixedWidthTypes.Timestamp_us}, {Name: "note", Type: arrow.BinaryTypes.String}}
	p, err := newPlan(fields, nil, []string{"id"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.limit(nil); err != nil || p.aged != -1 {
		t.Fatal(err, p.aged)
	}
	for _, name := range []string{"note", "gone"} { // not a time, not there
		if p.limit(&retention{Column: name}) == nil {
			t.Fatalf("the column %s tells no age", name)
		}
	}
	before := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	if err := p.limit(&retention{Column: "at", Before: before}); err != nil {
		t.Fatal(err)
	}
	b := array.NewRecordBuilder(memory.DefaultAllocator, arrow.NewSchema(fields, nil))
	for i, at := range []time.Time{before.Add(-time.Microsecond), before, before.Add(time.Hour)} {
		b.Field(0).(*array.Int64Builder).Append(int64(i))
		b.Field(1).(*array.TimestampBuilder).Append(arrow.Timestamp(at.UnixMicro()))
		b.Field(2).(*array.StringBuilder).Append("n")
	}
	b.Field(0).(*array.Int64Builder).Append(3)
	b.Field(1).AppendNull() // never deleted
	b.Field(2).AppendNull()
	var got []string
	if err := readBatch(b.NewRecordBatch(), p, func(r record) error { got = append(got, r.key); return nil }); err != nil || strings.Join(got, " ") != "1 2 3" {
		t.Fatal(got, err)
	}
	c := comparison{plan: p, out: &result{}}
	var sum tally
	c.count(record{key: "0", old: true}, &sum)
	c.count(record{key: "1"}, &sum)
	if c.out.SourceRows != 1 || c.old != 1 || sum.rows != 1 {
		t.Fatal(c.out, c.old, sum)
	}
}
