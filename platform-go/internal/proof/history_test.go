package proof

import (
	"context"
	"slices"
	"strings"
	"testing"

	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/lake/laketest"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
)

// Of a history table only the current versions are compared, and only the columns of the row.
func TestHistoryIsComparedByItsCurrentVersions(t *testing.T) {
	ctx, types := context.Background(), iceberg.PrimitiveTypes
	cat := laketest.New(t, 2).Table(t).Catalog()
	made, err := cat.CreateTable(ctx, table.Identifier{"s", "t_history"}, iceberg.NewSchema(0,
		iceberg.NestedField{ID: 1, Name: "id", Type: types.Int64, Required: true}, iceberg.NestedField{ID: 2, Name: "val", Type: types.String},
		iceberg.NestedField{ID: 3, Name: lake.IsCurrent, Type: types.Bool}, iceberg.NestedField{ID: 4, Name: lake.ChangeOp, Type: types.String}))
	if err != nil {
		t.Fatal(err)
	}
	sc, err := table.SchemaToArrowSchema(made.Schema(), nil, true, false)
	if err != nil {
		t.Fatal(err)
	}
	rec, _, err := array.RecordFromJSON(memory.DefaultAllocator, sc, strings.NewReader(`[{"id":1,"val":"old","_is_current":false,"_change_op":"I"},
		{"id":1,"val":"new","_is_current":true,"_change_op":"U"},{"id":2,"val":"gone","_is_current":false,"_change_op":"I"}]`))
	if err != nil {
		t.Fatal(err)
	}
	tx := made.NewTransaction()
	delta := tx.NewRowDelta(nil)
	for df, err := range table.WriteRecords(ctx, made, sc, func(yield func(arrow.RecordBatch, error) bool) { yield(rec, nil) }) {
		if err != nil {
			t.Fatal(err)
		}
		delta.AddRows(df)
	}
	if err := delta.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if made, err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	c := historyCopy(lake.NewTable(cat, made, lake.Settings{}))
	fields, err := c.fields()
	if err != nil {
		t.Fatal(err)
	}
	if names := slices.Collect(func(yield func(string) bool) {
		for _, f := range fields {
			yield(f.Name)
		}
	}); !slices.Equal(names, []string{"id", "val"}) {
		t.Fatalf("columns %v", names)
	}
	p, err := newPlan(fields, nil, []string{"id"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]sum{}
	if err := c.scan(ctx, p, span{}, func(r record) error { got[splitKey(r.key, 1)[0]] = r.sum; return nil }); err != nil {
		t.Fatal(err)
	}
	var h hasher
	h.value("1", false)
	h.value(p.columns[1].form.canon("new"), false)
	if len(got) != 1 || got["1"] != h.done() {
		t.Fatalf("%v", got)
	}
}
