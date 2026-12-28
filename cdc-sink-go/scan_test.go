package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
)

func task(table string, events ...string) string {
	return fmt.Sprintf(`{"type":"cdc_transform","connection_id":"c","events":[%s],"transform_steps":[],"dest_schema":"s","dest_table":"%s","primary_key":"_id","destination":{"a":"}"},"source":"x"}`, strings.Join(events, ","), table)
}

func TestParseAndCompact(t *testing.T) {
	raws := []string{
		task("t1", `{"op":"INSERT","before":null,"after":{"_id":"a","n":1,"s":"x\"y}"},"pk":{"_id":"a"}}`, `{"op":"UPDATE","before":null,"after":{"_id":"a","n":2,"s":"z"},"pk":{"_id":"a"}}`),
		task("t2", `{"op":"INSERT","before":null,"after":{"_id":5,"n":1},"pk":{"_id":5}}`),
		task("t1", `{"op":"DELETE","before":null,"after":null,"pk":{"_id":"b"}}`, `{"op":"INSERT","before":null,"after":{"_id":"b","n":9},"pk":{"_id":"b"}}`, `{"op":"DELETE","before":null,"after":null,"pk":{"_id":"b"}}`),
	}
	tbs, _, err := ParseTasks(raws)
	if err != nil {
		t.Fatal(err)
	}
	if len(tbs) != 2 || len(tbs["s.t1"].Events) != 5 || len(tbs["s.t2"].Events) != 1 {
		t.Fatalf("bad split: %d tables", len(tbs))
	}
	got := Compact(tbs["s.t1"].Events)
	if len(got) != 2 || got[0].Op != 'U' || got[1].Op != 'D' || got[1].PK != `"b"` {
		t.Fatalf("bad compaction: %+v", got)
	}
	if tbs["s.t2"].Events[0].PK != "5" {
		t.Fatalf("int pk token: %q", tbs["s.t2"].Events[0].PK)
	}
}

func TestConvertNestedAndTypes(t *testing.T) {
	doc := `{"_id":"a","n":7,"f":1.5,"b":true,"ts":"2024-03-05T10:11:12.345Z","s":"he said \"hi\" é","obj":{"x":1,"y":[1,2,3],"z":null},"tags":["p","q"],"extra":{"k":[1,{"a":2}]}}`
	raws := []string{task("t", `{"op":"INSERT","before":null,"after":`+doc+`,"pk":{"_id":"a"}}`, `{"op":"INSERT","before":null,"after":{"_id":"c","obj":null},"pk":{"_id":"c"}}`)}
	tbs, _, err := ParseTasks(raws)
	if err != nil {
		t.Fatal(err)
	}
	tb := tbs["s.t"]
	sc := arrow.NewSchema([]arrow.Field{
		{Name: "_id", Type: arrow.BinaryTypes.String},
		{Name: "n", Type: arrow.PrimitiveTypes.Int64, Nullable: true},
		{Name: "f", Type: arrow.PrimitiveTypes.Float64, Nullable: true},
		{Name: "b", Type: arrow.FixedWidthTypes.Boolean, Nullable: true},
		{Name: "ts", Type: arrow.FixedWidthTypes.Timestamp_us, Nullable: true},
		{Name: "s", Type: arrow.BinaryTypes.String, Nullable: true},
		{Name: "obj", Type: arrow.StructOf(arrow.Field{Name: "x", Type: arrow.PrimitiveTypes.Int64, Nullable: true}, arrow.Field{Name: "y", Type: arrow.ListOf(arrow.PrimitiveTypes.Int64), Nullable: true}, arrow.Field{Name: "z", Type: arrow.BinaryTypes.String, Nullable: true}), Nullable: true},
		{Name: "tags", Type: arrow.ListOf(arrow.BinaryTypes.String), Nullable: true},
		{Name: "extra", Type: arrow.BinaryTypes.String, Nullable: true}, // object into a string column = JSON text
		{Name: "absent", Type: arrow.PrimitiveTypes.Int64, Nullable: true},
	}, nil)
	recs, err := BuildRecords(tb, sc, tb.Events, 100)
	if err != nil {
		t.Fatal(err)
	}
	r := recs[0]
	if r.NumRows() != 2 {
		t.Fatalf("rows %d", r.NumRows())
	}
	if got := r.Column(1).(*array.Int64).Value(0); got != 7 {
		t.Fatalf("n=%d", got)
	}
	if got := int64(r.Column(4).(*array.Timestamp).Value(0)); got != 1709633472345000 {
		t.Fatalf("ts=%d", got)
	}
	if got := r.Column(5).(*array.String).Value(0); got != `he said "hi" é` {
		t.Fatalf("s=%q", got)
	}
	obj := r.Column(6).(*array.Struct)
	if obj.IsNull(0) || !obj.IsNull(1) || obj.Field(0).(*array.Int64).Value(0) != 1 || !obj.Field(2).IsNull(0) {
		t.Fatal("struct values/nulls wrong")
	}
	if l := obj.Field(1).(*array.List); l.Len() != 2 || l.ListValues().Len() != 3 {
		t.Fatalf("nested list len=%d values=%d", l.Len(), l.ListValues().Len())
	}
	if got := r.Column(8).(*array.String).Value(0); got != `{"k":[1,{"a":2}]}` {
		t.Fatalf("extra=%q", got)
	}
	if !r.Column(9).IsNull(0) || !r.Column(9).IsNull(1) {
		t.Fatal("absent column must be null")
	}
	if r.Column(0).(*array.String).Value(1) != "c" || !r.Column(5).IsNull(1) {
		t.Fatal("second row wrong")
	}
}

func TestMicros(t *testing.T) {
	for in, want := range map[string]int64{
		"1970-01-01T00:00:00Z": 0, "2024-03-05T10:11:12.345Z": 1709633472345000, "2024-03-05T10:11:12.123456Z": 1709633472123456,
		"2024-03-05T10:11:12+01:00": 1709629872000000, "2024-03-05": 1709596800000000,
	} {
		got, err := parseMicros(in)
		if err != nil || got != want {
			t.Fatalf("%s -> %d (%v), want %d", in, got, err, want)
		}
	}
}

func snapTask(table string, events ...string) string {
	return strings.Replace(task(table, events...), `"type":"cdc_transform"`, `"type":"cdc_transform","snapshot":true`, 1)
}

func TestSnapshotFlagAndMarker(t *testing.T) {
	raws := []string{
		snapTask("t", `{"op":"INSERT","before":null,"after":{"_id":1,"v":"snap"},"pk":{"_id":1}}`),
		task("t", `{"op":"UPDATE","before":null,"after":{"_id":1,"v":"cdc"},"pk":{"_id":1}}`),
		`{"type":"snapshot_complete","connection_id":"c"}`,
	}
	tbs, complete, err := ParseTasks(raws)
	if err != nil || !complete {
		t.Fatalf("err=%v complete=%v", err, complete)
	}
	ev := tbs["s.t"].Events
	if len(ev) != 2 || !ev[0].Snap || ev[1].Snap {
		t.Fatalf("snap flags wrong: %+v", ev)
	}
}

func TestCompactCDCBeatsSnapshotInAnyOrder(t *testing.T) {
	mk := func(pk string, snap bool, op byte) Event { return Event{Op: op, PK: pk, Snap: snap} }
	// CDC update first, stale snapshot row later -> CDC wins
	got := Compact([]Event{mk("1", false, 'U'), mk("1", true, 'I')})
	if len(got) != 1 || got[0].Snap {
		t.Fatalf("stale snapshot row overrode CDC: %+v", got)
	}
	// CDC delete, then a snapshot row for the same key (read before the delete) -> stays deleted
	got = Compact([]Event{mk("2", false, 'D'), mk("2", true, 'I')})
	if len(got) != 1 || got[0].Op != 'D' {
		t.Fatalf("deleted key resurrected by snapshot: %+v", got)
	}
	// two snapshot rows: last wins; two CDC events: last wins
	got = Compact([]Event{mk("3", true, 'I'), mk("3", true, 'U'), mk("4", false, 'I'), mk("4", false, 'D')})
	if len(got) != 2 || got[0].Op != 'U' || got[1].Op != 'D' {
		t.Fatalf("same-class ordering: %+v", got)
	}
}

func TestSnapshotGuardAcrossBatches(t *testing.T) {
	g := NewSnapshotGuard()
	cdc, _, _ := ParseTasks([]string{task("t", `{"op":"DELETE","before":null,"after":null,"pk":{"_id":7}}`, `{"op":"UPDATE","before":null,"after":{"_id":8,"v":1},"pk":{"_id":8}}`)})
	g.Filter(cdc) // batch 1: CDC touches 7 and 8
	snap, _, _ := ParseTasks([]string{snapTask("t",
		`{"op":"INSERT","before":null,"after":{"_id":7,"v":"stale"},"pk":{"_id":7}}`,
		`{"op":"INSERT","before":null,"after":{"_id":8,"v":"stale"},"pk":{"_id":8}}`,
		`{"op":"INSERT","before":null,"after":{"_id":9,"v":"fresh"},"pk":{"_id":9}}`)})
	g.Filter(snap) // batch 2: snapshot rows for 7 and 8 must be dropped, 9 kept
	if ev := snap["s.t"].Events; len(ev) != 1 || ev[0].PK != "9" || g.Dropped != 2 {
		t.Fatalf("guard kept %+v dropped=%d", ev, g.Dropped)
	}
	g.Close()
	again, _, _ := ParseTasks([]string{snapTask("t", `{"op":"INSERT","before":null,"after":{"_id":7,"v":"late"},"pk":{"_id":7}}`)})
	g.Filter(again)
	if len(again["s.t"].Events) != 1 {
		t.Fatal("after the marker the guard must not drop anything")
	}
}

func TestUnknownFieldsAreReportedNotDropped(t *testing.T) {
	raws := []string{task("t", `{"op":"INSERT","before":null,"after":{"_id":"a","known":1,"brand_new":2},"pk":{"_id":"a"}}`)}
	tbs, _, _ := ParseTasks(raws)
	tb := tbs["s.t"]
	sc := arrow.NewSchema([]arrow.Field{{Name: "_id", Type: arrow.BinaryTypes.String}, {Name: "known", Type: arrow.PrimitiveTypes.Int64, Nullable: true}}, nil)
	if _, err := BuildRecords(tb, sc, tb.Events, 10); err != ErrUnknownFields {
		t.Fatalf("expected ErrUnknownFields (schema drift), got %v", err)
	}
}
