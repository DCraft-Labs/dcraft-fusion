package upkeep

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strconv"
	"strings"

	"dcraft/platform/internal/lake"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/compute"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/table"
)

var errStop = errors.New("the receiver wants no more")

// createHistory makes the history table with the columns of the table of changes.
func createHistory(ctx context.Context, changes *lake.Table) (*lake.Table, error) {
	id := slices.Clone(changes.Identifier())
	id[len(id)-1] = strings.TrimSuffix(id[len(id)-1], changesSuffix) + historySuffix
	next := changes.Schema().HighestFieldID()
	var fields []iceberg.NestedField
	for _, f := range changes.Schema().Fields() {
		if !lake.OfHistory(f.Name) {
			fields = append(fields, f)
		}
	}
	ids := map[string]int{}
	for _, f := range []iceberg.NestedField{{Name: fromColumn, Type: iceberg.PrimitiveTypes.TimestampTz}, {Name: toColumn, Type: iceberg.PrimitiveTypes.TimestampTz},
		{Name: nowColumn, Type: iceberg.PrimitiveTypes.Bool}, {Name: opColumn, Type: iceberg.PrimitiveTypes.String}, {Name: orderColumn, Type: iceberg.PrimitiveTypes.String}} {
		next++
		f.ID, ids[f.Name] = next, next
		fields = append(fields, f)
	}
	props := iceberg.Properties{"format-version": strconv.Itoa(changes.Metadata().FormatVersion())}
	for k, value := range changes.Properties() {
		if strings.HasPrefix(k, "write.") && !strings.Contains(k, "path") && !strings.Contains(k, "location") {
			props[k] = value
		}
	}
	// Whoever asks for the current rows, or for a moment in the past, reads only those files.
	spec := iceberg.NewPartitionSpec(
		iceberg.PartitionField{SourceIDs: []int{ids[nowColumn]}, FieldID: 1000, Name: nowColumn, Transform: iceberg.IdentityTransform{}},
		iceberg.PartitionField{SourceIDs: []int{ids[toColumn]}, FieldID: 1001, Name: toColumn + "_month", Transform: iceberg.MonthTransform{}})
	t, err := changes.Catalog().CreateTable(ctx, id, iceberg.NewSchema(0, fields...), catalog.WithProperties(props), catalog.WithPartitionSpec(&spec))
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", strings.Join(id, "."), err)
	}
	return lake.NewTable(changes.Catalog(), t, changes.Settings), nil
}

// adoptColumns gives the history the columns that the table got since.
func (v *versions) adoptColumns(ctx context.Context) error {
	var want []iceberg.NestedField
	for _, f := range v.changes.Schema().Fields() {
		if !lake.OfHistory(f.Name) {
			f.Required = false
			want = append(want, f)
		}
	}
	missing := func(t *lake.Table) []columnChange { return columnChanges(t.Schema().Fields(), want, nil) }
	if len(missing(v.hist)) == 0 {
		return nil
	}
	hist, err := v.hist.Commit(ctx, func(_ context.Context, now *lake.Table, tx *table.Transaction) error {
		changes := missing(now)
		if len(changes) == 0 {
			return lake.ErrNothingToCommit
		}
		update := tx.UpdateSchema(true, false)
		for _, c := range changes {
			if c.wider {
				update.UpdateColumn(c.path, table.ColumnUpdate{FieldType: iceberg.Optional[iceberg.Type]{Valid: true, Val: c.typ}})
			} else {
				update.AddColumn(c.path, withoutIDs(c.typ), "", false, nil)
			}
		}
		return update.Commit()
	})
	if err != nil {
		return fmt.Errorf("add new columns to the history: %w", err)
	}
	v.hist = hist
	return nil
}

type columnChange struct {
	path  []string
	typ   iceberg.Type
	wider bool
}

func columnChanges(have, want []iceberg.NestedField, above []string) (out []columnChange) {
	for _, f := range want {
		at := slices.IndexFunc(have, func(h iceberg.NestedField) bool { return h.Name == f.Name })
		path := append(slices.Clone(above), f.Name)
		if at < 0 {
			out = append(out, columnChange{path: path, typ: f.Type})
			continue
		}
		switch h := have[at].Type.(type) {
		case *iceberg.StructType:
			if s, ok := f.Type.(*iceberg.StructType); ok {
				out = append(out, columnChanges(h.FieldList, s.FieldList, path)...)
			}
		case iceberg.PrimitiveType:
			if p, ok := f.Type.(iceberg.PrimitiveType); ok && !h.Equals(p) && iceberg.IsPromotionAllowed(h, p) {
				out = append(out, columnChange{path, p, true})
			}
		}
	}
	return out
}

// withoutIDs leaves it to the table to number nested fields.
func withoutIDs(t iceberg.Type) iceberg.Type {
	switch x := t.(type) {
	case *iceberg.StructType:
		fields := slices.Clone(x.FieldList)
		for i := range fields {
			fields[i].ID, fields[i].Required, fields[i].Type = 0, false, withoutIDs(fields[i].Type)
		}
		return &iceberg.StructType{FieldList: fields}
	case *iceberg.ListType:
		return &iceberg.ListType{Element: withoutIDs(x.Element)}
	case *iceberg.MapType:
		return &iceberg.MapType{KeyType: withoutIDs(x.KeyType), ValueType: withoutIDs(x.ValueType)}
	}
	return t
}

func (v *versions) schema() (*arrow.Schema, error) {
	return table.SchemaToArrowSchemaWithOptions(v.hist.Schema(), table.ArrowSchemaOptions{IncludeFieldIDs: true, TableProperties: v.hist.Properties()})
}

// rowSchema has the columns of the table, without those that say when a version was valid.
func (v *versions) rowSchema() (*arrow.Schema, error) {
	sc, err := v.schema()
	if err != nil {
		return nil, err
	}
	return arrow.NewSchema(slices.DeleteFunc(slices.Clone(sc.Fields()), func(f arrow.Field) bool { return lake.OfHistory(f.Name) }), nil), nil
}

// align gives a batch the columns of a schema, by name. The caller releases the result, and still owns rec.
func align(ctx context.Context, rec arrow.RecordBatch, to *arrow.Schema) (arrow.RecordBatch, error) {
	cols := make([]arrow.Array, 0, to.NumFields())
	defer func() {
		for _, c := range cols {
			c.Release()
		}
	}()
	for _, f := range to.Fields() {
		at := rec.Schema().FieldIndices(f.Name)
		if len(at) == 0 {
			cols = append(cols, array.MakeArrayOfNull(memory.DefaultAllocator, f.Type, int(rec.NumRows())))
			continue
		}
		c, err := alignColumn(ctx, rec.Column(at[0]), f.Type)
		if err != nil {
			return nil, fmt.Errorf("column %q: %w", f.Name, err)
		}
		cols = append(cols, c)
	}
	return array.NewRecordBatch(to, cols, rec.NumRows()), nil
}

func alignColumn(ctx context.Context, a arrow.Array, to arrow.DataType) (arrow.Array, error) {
	if arrow.TypeEqual(a.DataType(), to, arrow.CheckMetadata()) {
		a.Retain()
		return a, nil
	}
	switch to := to.(type) {
	case *arrow.StructType:
		s, ok := a.(*array.Struct)
		if !ok {
			break
		}
		kids := make([]arrow.ArrayData, to.NumFields())
		from := s.DataType().(*arrow.StructType)
		for i, f := range to.Fields() {
			var kid arrow.Array
			if at, ok := from.FieldIdx(f.Name); ok {
				var err error
				if kid, err = alignColumn(ctx, s.Field(at), f.Type); err != nil { // Field takes the offset into account
					return nil, err
				}
			} else {
				kid = array.MakeArrayOfNull(memory.DefaultAllocator, f.Type, a.Len())
			}
			defer kid.Release()
			kids[i] = kid.Data()
		}
		if a.Data().Offset() != 0 {
			return nil, errors.New("a part of a nested column was read")
		}
		data := array.NewData(to, a.Len(), a.Data().Buffers(), kids, a.NullN(), 0)
		defer data.Release()
		return array.MakeFromData(data), nil
	case *arrow.ListType:
		l, ok := a.(*array.List)
		if !ok {
			break
		}
		kid, err := alignColumn(ctx, l.ListValues(), to.Elem())
		if err != nil {
			return nil, err
		}
		defer kid.Release()
		data := array.NewData(to, a.Len(), a.Data().Buffers(), []arrow.ArrayData{kid.Data()}, a.NullN(), a.Data().Offset())
		defer data.Release()
		return array.MakeFromData(data), nil
	}
	if a.DataType().ID() == to.ID() && a.DataType().ID() != arrow.DECIMAL128 && a.DataType().ID() != arrow.TIMESTAMP {
		return nil, fmt.Errorf("cannot turn %s into %s", a.DataType(), to)
	}
	out, err := compute.CastToType(ctx, a, to)
	if err != nil { // its text can hold a value
		return nil, fmt.Errorf("cannot turn %s into %s", a.DataType(), to)
	}
	return out, nil
}

// write writes the new versions, and those that end now as they are from now on.
func (v *versions) write(ctx context.Context, src *source, when func(file int, pos int64) span, ended []closing) (added []iceberg.DataFile, err error) {
	schema, err := v.schema()
	if err != nil {
		return nil, err
	}
	for df, err := range table.WriteRecords(ctx, v.hist.Table, schema, v.records(ctx, schema, src, when, ended), table.WithMaxWriteWorkers(2)) {
		if err != nil {
			return nil, fmt.Errorf("write versions: %w", err) // orphan removal finds what was written
		}
		added = append(added, df)
	}
	return added, nil
}

func (v *versions) records(ctx context.Context, schema *arrow.Schema, src *source, when func(file int, pos int64) span, ended []closing) iter.Seq2[arrow.RecordBatch, error] {
	return func(yield func(arrow.RecordBatch, error) bool) {
		pass := func(rec arrow.RecordBatch, first int64, seed *mark, of func(pos int64) span) error {
			out, err := stampVersions(ctx, rec, schema, first, seed, of)
			if err != nil || out == nil {
				return err
			}
			if !yield(out, nil) {
				return errStop
			}
			return nil
		}
		err := func() error {
			if src != nil {
				for n, task := range src.tasks {
					err := src.t.Raw(ctx, task.File, nil, func(rec arrow.RecordBatch, first int64) error {
						return pass(rec, first, src.seed, func(pos int64) span { return when(n, pos) })
					})
					if err != nil {
						return err
					}
				}
			}
			for _, c := range ended {
				err := v.hist.Raw(ctx, c.file, nil, func(rec arrow.RecordBatch, first int64) error {
					return pass(rec, first, nil, func(pos int64) span {
						if !c.rows.Contains(uint64(pos)) {
							return span{from: noVersion}
						}
						return span{keepFrom, c.to(pos)}
					})
				})
				if err != nil {
					return err
				}
			}
			return nil
		}()
		if err != nil && !errors.Is(err, errStop) {
			yield(nil, err)
		}
	}
}

const keepFrom = noVersion + 1 // valid_from stays as it is

// stampVersions picks the rows of a batch that are versions and says when they were valid. Nil: there are none.
func stampVersions(ctx context.Context, rec arrow.RecordBatch, schema *arrow.Schema, first int64, seed *mark, of func(pos int64) span) (arrow.RecordBatch, error) {
	pick, from, to, now := array.NewBooleanBuilder(memory.DefaultAllocator), array.NewTimestampBuilder(memory.DefaultAllocator, arrow.FixedWidthTypes.Timestamp_us.(*arrow.TimestampType)),
		array.NewTimestampBuilder(memory.DefaultAllocator, arrow.FixedWidthTypes.Timestamp_us.(*arrow.TimestampType)), array.NewBooleanBuilder(memory.DefaultAllocator)
	op, order := array.NewStringBuilder(memory.DefaultAllocator), array.NewStringBuilder(memory.DefaultAllocator)
	picked, same := 0, false
	for i := range int(rec.NumRows()) {
		s := of(first + int64(i))
		pick.Append(s.from != noVersion)
		if s.from == noVersion {
			continue
		}
		picked++
		same = same || s.from == keepFrom
		from.Append(arrow.Timestamp(s.from))
		if now.Append(s.to == open); s.to == open {
			to.AppendNull()
		} else {
			to.Append(arrow.Timestamp(s.to))
		}
		if seed != nil {
			op.Append("S")
			order.Append(seed.order())
		}
	}
	made := map[string]arrow.Array{toColumn: to.NewArray(), nowColumn: now.NewArray()}
	if start := from.NewArray(); same {
		start.Release()
	} else {
		made[fromColumn] = start
	}
	if seed != nil {
		made[opColumn], made[orderColumn] = op.NewArray(), order.NewArray()
	}
	mask := pick.NewArray()
	defer func() {
		mask.Release()
		for _, a := range made {
			a.Release()
		}
	}()
	if picked == 0 {
		return nil, nil
	}
	if picked < int(rec.NumRows()) {
		var err error
		if rec, err = compute.FilterRecordBatch(ctx, rec, mask, compute.DefaultFilterOptions()); err != nil {
			return nil, err
		}
		defer rec.Release()
	}
	var fields []arrow.Field
	var cols []arrow.Array
	for i, f := range rec.Schema().Fields() {
		if _, ours := made[f.Name]; !ours {
			fields, cols = append(fields, f), append(cols, rec.Column(i))
		}
	}
	for name, a := range made {
		fields, cols = append(fields, arrow.Field{Name: name, Type: a.DataType(), Nullable: true}), append(cols, a)
	}
	whole := array.NewRecordBatch(arrow.NewSchema(fields, nil), cols, int64(picked))
	defer whole.Release()
	return align(ctx, whole, schema)
}
