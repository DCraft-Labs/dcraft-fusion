package delta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/RoaringBitmap/roaring/v2/roaring64"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/compute"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"dcraft/platform/internal/connect"
)

var _ connect.ArrowReader = (*destination)(nil)

func (d *destination) Named(column string) string { return name(column) }

// looked is a table that is only read. Writers of any tool may have made it.
func (d *destination) looked(ctx context.Context, schema, table string) (*snapshot, func() error, scanner, error) {
	if !folder.MatchString(schema) || !folder.MatchString(table) {
		return nil, nil, nil, connect.Fatal(fmt.Errorf("the name %s.%s cannot be a folder of this destination", schema, table))
	}
	b, err := d.folder(schema + "/" + table + "/")
	if err != nil {
		return nil, nil, nil, err
	}
	s, err := load(ctx, b)
	if err != nil {
		_ = b.Close()
		return nil, nil, nil, err
	}
	read := func(ctx context.Context, f *addFile, want *arrow.Schema, each func(arrow.RecordBatch) error) error {
		return visible(ctx, f, func(each func(arrow.RecordBatch) error) error { return scan(ctx, b, f, want, each) },
			func(v *vector) (*roaring64.Bitmap, error) { return v.read(ctx, b) }, each)
	}
	return s, b.Close, read, nil
}

type scanner func(ctx context.Context, f *addFile, want *arrow.Schema, each func(arrow.RecordBatch) error) error

// visible leaves out the rows that a deletion vector hides.
func visible(ctx context.Context, f *addFile, scan func(func(arrow.RecordBatch) error) error, load func(*vector) (*roaring64.Bitmap, error), each func(arrow.RecordBatch) error) error {
	if f.DeletionVector == nil {
		return scan(each)
	}
	hide, err := load(f.DeletionVector)
	if err != nil {
		return err
	}
	n := uint64(0)
	return scan(func(rec arrow.RecordBatch) error {
		from := n
		n += uint64(rec.NumRows())
		b := array.NewBooleanBuilder(memory.DefaultAllocator)
		defer b.Release()
		for i := range uint64(rec.NumRows()) {
			b.Append(!hide.Contains(from + i))
		}
		keep, err := compute.FilterRecordBatch(ctx, rec, b.NewArray(), compute.DefaultFilterOptions())
		if err != nil {
			return errors.New("rows of a data file cannot be left out")
		}
		defer keep.Release()
		return each(keep)
	})
}

// legible refuses tables whose files alone do not show the rows.
func (s *snapshot) legible() ([]field, error) {
	p, m := s.protocol, s.meta
	if p == nil || m == nil {
		return nil, connect.Fatal(errors.New("the log of the Delta table is not complete"))
	}
	for _, f := range p.ReaderFeatures {
		if !slices.Contains(canRead, f) {
			return nil, connect.Fatal(fmt.Errorf("the Delta table uses %s, which this service cannot read", f))
		}
	}
	if mode := m.Configuration.get("delta.columnMapping.mode"); mode != "" && mode != "none" || p.MinReaderVersion > 3 {
		return nil, connect.Fatal(errors.New("the Delta table renames its columns in the files (column mapping), which this service cannot read"))
	}
	if len(m.PartitionColumns) > 0 || m.Format.Provider != "parquet" {
		return nil, connect.Fatal(errors.New("the Delta table has partitions, which this service cannot read"))
	}
	var schema struct {
		Fields []field `json:"fields"`
	}
	if json.Unmarshal([]byte(m.SchemaString), &schema) != nil || len(schema.Fields) == 0 {
		return nil, connect.Fatal(errors.New("the schema of the Delta table cannot be read"))
	}
	return schema.Fields, nil
}

func (d *destination) Stored(ctx context.Context, schema, table string) (*connect.Stored, error) {
	s, done, _, err := d.looked(ctx, schema, table)
	if err != nil {
		return nil, err
	}
	defer done()
	if s.version < 0 {
		return nil, nil
	}
	fields, err := s.legible()
	if err != nil {
		return nil, err
	}
	out := &connect.Stored{Schema: schema, Name: table}
	for _, f := range fields {
		one := connect.StoredColumn{Native: f.kind()}
		if one.Name = f.Name; one.Native == "" {
			one.Native = "nested"
		}
		one.Type = map[arrow.Type]string{arrow.BOOL: connect.Boolean, arrow.INT8: connect.Int, arrow.INT16: connect.Int, arrow.INT32: connect.Int,
			arrow.INT64: connect.Long, arrow.FLOAT32: connect.Float, arrow.FLOAT64: connect.Double, arrow.DATE32: connect.Date,
			arrow.BINARY: connect.Binary, arrow.STRING: connect.String, arrow.TIMESTAMP: connect.Timestamp}[id(f)]
		if t, ok := arrowOf(f.kind()).(*arrow.Decimal128Type); ok {
			p, s := int(t.Precision), int(t.Scale)
			one.Type, one.Precision, one.Scale = connect.Decimal, &p, &s
		}
		if f.kind() == "timestamp" {
			one.Type = connect.Timestamptz
		}
		out.Columns = append(out.Columns, one)
	}
	return out, nil
}

func id(f field) arrow.Type {
	if t := arrowOf(f.kind()); t != nil {
		return t.ID()
	}
	return arrow.NULL
}

func (d *destination) Shape(t *connect.Stored) *arrow.Schema {
	var out []arrow.Field
	for _, c := range t.Columns {
		if at := arrowOf(c.Native); at != nil {
			out = append(out, nullable(c.Name, at))
		}
	}
	return arrow.NewSchema(out, nil)
}

// ReadBatches gives all rows: the files are not sorted by key.
func (d *destination) ReadBatches(ctx context.Context, r connect.Reading, each func(arrow.RecordBatch) error) error {
	s, done, read, err := d.looked(ctx, r.Table.Schema, r.Table.Name)
	if err != nil {
		return err
	}
	defer done()
	if s.version < 0 {
		return connect.Fatal(fmt.Errorf("there is no Delta table %s.%s", r.Table.Schema, r.Table.Name))
	}
	want := d.Shape(&connect.Stored{Columns: r.Columns})
	for _, p := range s.paths() {
		if err := read(ctx, s.files[p], want, each); err != nil {
			return err
		}
	}
	return nil
}
