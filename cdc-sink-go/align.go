package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/compute"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

func releaseAll(rs []arrow.RecordBatch) {
	for _, r := range rs {
		r.Release()
	}
}

func sameShape(a, b arrow.DataType) bool {
	switch x := a.(type) {
	case *arrow.StructType:
		y, ok := b.(*arrow.StructType)
		if !ok || x.NumFields() != y.NumFields() {
			return false
		}
		for i := range x.Fields() {
			if !strings.EqualFold(x.Field(i).Name, y.Field(i).Name) || !sameShape(x.Field(i).Type, y.Field(i).Type) {
				return false
			}
		}
		return true
	case *arrow.ListType:
		y, ok := b.(*arrow.ListType)
		return ok && sameShape(x.Elem(), y.Elem())
	}
	return arrow.TypeEqual(a, b)
}

func retype(d arrow.ArrayData, dt arrow.DataType) arrow.ArrayData {
	var kids []arrow.ArrayData
	switch t := dt.(type) {
	case *arrow.StructType:
		for i, f := range t.Fields() {
			kids = append(kids, retype(d.Children()[i], f.Type))
		}
	case *arrow.ListType:
		kids = []arrow.ArrayData{retype(d.Children()[0], t.Elem())}
	}
	return array.NewData(dt, d.Len(), d.Buffers(), kids, d.NullN(), d.Offset())
}

// alignRecords reshapes transformed Arrow batches to the destination table's Arrow schema: columns are matched by
// name (case-insensitive), missing ones become NULL, primitive type differences are cast, identical nested shapes are
// re-typed. Anything else is an error (never a silent drop).
func alignRecords(ctx context.Context, recs []arrow.RecordBatch, from, to *arrow.Schema) ([]arrow.RecordBatch, error) {
	mem := memory.DefaultAllocator
	src := map[string]int{}
	for i, f := range from.Fields() {
		src[strings.ToLower(f.Name)] = i
	}
	var out []arrow.RecordBatch
	for _, r := range recs {
		n := int(r.NumRows())
		cols := make([]arrow.Array, to.NumFields())
		for i, tf := range to.Fields() {
			j, ok := src[strings.ToLower(tf.Name)]
			if !ok {
				cols[i] = array.MakeArrayOfNull(mem, tf.Type, n)
				continue
			}
			a := r.Column(j)
			switch {
			case arrow.TypeEqual(a.DataType(), tf.Type):
				a.Retain()
				cols[i] = a
			case sameShape(a.DataType(), tf.Type):
				cols[i] = array.MakeFromData(retype(a.Data(), tf.Type))
			default:
				c, err := compute.CastToType(ctx, a, tf.Type)
				if err != nil {
					for _, x := range cols[:i] {
						x.Release()
					}
					releaseAll(out)
					// The cast error can quote a value, so it is left out.
					return nil, fmt.Errorf("column %q: some values cannot be converted from %s to the table's %s", tf.Name, a.DataType(), tf.Type)
				}
				cols[i] = c
			}
		}
		out = append(out, array.NewRecordBatch(to, cols, int64(n)))
		for _, c := range cols {
			c.Release()
		}
	}
	return out, nil
}
