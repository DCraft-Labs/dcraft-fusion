package delta

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/compute"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/compress"
	"github.com/apache/arrow-go/v18/parquet/file"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/zeebo/xxh3"
	"gocloud.dev/blob"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/spread"
	"dcraft/platform/internal/connect/warehouse"
)

func writerProperties() *parquet.WriterProperties {
	return parquet.NewWriterProperties(parquet.WithCompression(compress.Codecs.Snappy), parquet.WithCreatedBy("connect"), parquet.WithVersion(parquet.V2_LATEST))
}

func openParquet(r parquet.ReaderAtSeeker) (*pqarrow.FileReader, error) {
	f, err := file.NewParquetReader(r)
	if err != nil {
		return nil, err
	}
	return pqarrow.NewFileReader(f, pqarrow.ArrowReadProperties{BatchSize: 16 << 10}, memory.DefaultAllocator)
}

func readRange(ctx context.Context, b *blob.Bucket, key string, at, n int64) ([]byte, error) {
	r, err := b.NewRangeReader(ctx, key, at, n, nil)
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(r)
	return raw, errors.Join(err, r.Close())
}

// remote reads parts of an object.
type remote struct {
	*io.SectionReader
}

type ranges struct {
	ctx context.Context
	b   *blob.Bucket
	key string
}

func (r ranges) ReadAt(p []byte, at int64) (int, error) {
	raw, err := readRange(r.ctx, r.b, r.key, at, int64(len(p)))
	if err != nil {
		return 0, err
	}
	if copy(p, raw) < len(p) {
		return len(raw), io.ErrUnexpectedEOF
	}
	return len(p), nil
}

// location is the object of a data file.
func (f *addFile) location() (string, error) {
	p, err := url.PathUnescape(f.Path)
	if err != nil || strings.Contains(p, "://") || strings.HasPrefix(p, "/") || strings.Contains("/"+p+"/", "/../") {
		return "", connect.Fatal(errors.New("the Delta table has files outside its folder, which is not supported"))
	}
	return p, nil
}

// scan reads columns of a data file in the shape of the schema, in the order of the file. Columns
// the file does not have are NULL. The records are only valid during the call.
func scan(ctx context.Context, b *blob.Bucket, f *addFile, want *arrow.Schema, each func(arrow.RecordBatch) error) error {
	key, err := f.location()
	if err != nil {
		return err
	}
	var in parquet.ReaderAtSeeker = remote{io.NewSectionReader(ranges{ctx, b, key}, 0, f.Size)}
	if f.Size <= 16<<20 {
		raw, err := b.ReadAll(ctx, key)
		if err != nil {
			return storage("reading a data file", err)
		}
		in = bytes.NewReader(raw)
	}
	damaged := func(err error) error { return fmt.Errorf("the data file %s cannot be read: %w", f.Path, err) }
	r, err := openParquet(in)
	if err != nil {
		return damaged(err)
	}
	defer r.ParquetReader().Close()
	schema := r.ParquetReader().MetaData().Schema
	var leaves []int
	for i := range schema.NumColumns() {
		if p := schema.Column(i).ColumnPath(); len(p) == 1 && place(want, p[0]) >= 0 {
			leaves = append(leaves, i)
		}
	}
	if len(leaves) == 0 { // every column is newer than the file
		return each(nulls(want, r.ParquetReader().NumRows()))
	}
	rows, err := r.GetRecordReader(ctx, leaves, nil)
	if err != nil {
		return damaged(err)
	}
	defer rows.Release()
	for rows.Next() {
		rec, err := shape(ctx, rows.RecordBatch(), want)
		if err != nil {
			return damaged(err)
		}
		err = each(rec)
		rec.Release()
		if err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil && !errors.Is(err, io.EOF) {
		return damaged(err)
	}
	return nil
}

func nulls(s *arrow.Schema, n int64) arrow.RecordBatch {
	cols := make([]arrow.Array, s.NumFields())
	for i, f := range s.Fields() {
		cols[i] = array.MakeArrayOfNull(memory.DefaultAllocator, f.Type, int(n))
	}
	return array.NewRecordBatch(s, cols, n)
}

func shape(ctx context.Context, rec arrow.RecordBatch, want *arrow.Schema) (arrow.RecordBatch, error) {
	cols := make([]arrow.Array, want.NumFields())
	for i, c := range rec.Columns() {
		at := place(want, rec.ColumnName(i))
		if kind := want.Field(at).Type; !arrow.TypeEqual(c.DataType(), kind) {
			// Spark can store times in nanoseconds, as INT96.
			cast, err := compute.CastArray(ctx, c, compute.UnsafeCastOptions(kind))
			if err != nil {
				return nil, fmt.Errorf("the column %s has another type", rec.ColumnName(i))
			}
			c = cast
		} else {
			c.Retain()
		}
		cols[at] = c
	}
	for i, f := range want.Fields() {
		if cols[i] == nil {
			cols[i] = array.MakeArrayOfNull(memory.DefaultAllocator, f.Type, int(rec.NumRows()))
		}
	}
	out := array.NewRecordBatch(want, cols, rec.NumRows())
	for _, c := range cols {
		c.Release()
	}
	return out, nil
}

// put adds a value of a connect.Row to a column.
func put(b array.Builder, v any) error {
	wrong := errors.New("a value has another type than its column")
	switch x := v.(type) {
	case nil:
		b.AppendNull()
		return nil
	case json.RawMessage:
		v = string(x)
	}
	switch b := b.(type) {
	case *array.BooleanBuilder:
		if x, ok := v.(bool); ok {
			b.Append(x)
			return nil
		}
	case *array.Int32Builder:
		if x, ok := v.(int64); ok {
			b.Append(int32(x))
			return nil
		}
	case *array.Int64Builder:
		if x, ok := v.(int64); ok {
			b.Append(x)
			return nil
		}
	case *array.Float32Builder:
		if x, ok := v.(float64); ok {
			b.Append(float32(x))
			return nil
		}
	case *array.Float64Builder:
		if x, ok := v.(float64); ok {
			b.Append(x)
			return nil
		}
	case *array.StringBuilder:
		if x, ok := v.(string); ok {
			b.Append(x)
			return nil
		}
	case *array.BinaryBuilder:
		if x, ok := v.([]byte); ok {
			b.Append(x)
			return nil
		}
	case *array.Date32Builder:
		if x, ok := v.(time.Time); ok {
			b.Append(arrow.Date32FromTime(x))
			return nil
		}
	case *array.TimestampBuilder:
		if x, ok := v.(time.Time); ok {
			b.Append(arrow.Timestamp(x.UnixMicro()))
			return nil
		}
	case *array.Decimal128Builder:
		if x, ok := v.(string); ok {
			t := b.Type().(*arrow.Decimal128Type)
			if n, ok := warehouse.Small(x, int(t.Precision), int(t.Scale)); ok {
				b.Append(decimal128.FromI64(n))
				return nil
			}
			n, err := warehouse.Unscaled(x, int(t.Precision), int(t.Scale))
			if err != nil {
				return err
			}
			b.Append(decimal128.FromBigInt(n))
			return nil
		}
	}
	return wrong
}

type hash = [2]uint64

// hashes gives a 128-bit hash of the key of every row. Equal keys have equal hashes; that two
// different keys share one is as good as impossible.
func hashes(rec arrow.RecordBatch) ([]hash, error) {
	out := make([]hash, rec.NumRows())
	parts := (len(out) + hashed - 1) / hashed
	wrong := make([]error, parts)
	spread.Each(parts, 1, func(i int) { wrong[i] = hashSome(rec, i*hashed, out[i*hashed:min((i+1)*hashed, len(out))]) })
	return out, errors.Join(wrong...)
}

const hashed = 4096 // rows that are hashed at once

func hashSome(rec arrow.RecordBatch, from int, out []hash) error {
	var buf []byte
	for at := range out {
		n := from + at
		buf = buf[:0]
		for i := range int(rec.NumCols()) {
			c := rec.Column(i)
			if c.IsNull(n) {
				buf = append(buf, 0)
				continue
			}
			buf = append(buf, 1)
			switch a := c.(type) {
			case *array.Int8:
				buf = binary.LittleEndian.AppendUint64(buf, uint64(a.Value(n)))
			case *array.Int16:
				buf = binary.LittleEndian.AppendUint64(buf, uint64(a.Value(n)))
			case *array.Int32:
				buf = binary.LittleEndian.AppendUint64(buf, uint64(a.Value(n)))
			case *array.Int64:
				buf = binary.LittleEndian.AppendUint64(buf, uint64(a.Value(n)))
			case *array.Date32:
				buf = binary.LittleEndian.AppendUint64(buf, uint64(a.Value(n)))
			case *array.Timestamp:
				buf = binary.LittleEndian.AppendUint64(buf, uint64(a.Value(n)))
			case *array.Float32:
				buf = binary.LittleEndian.AppendUint64(buf, math.Float64bits(float64(a.Value(n))+0)) // -0 is 0
			case *array.Float64:
				buf = binary.LittleEndian.AppendUint64(buf, math.Float64bits(a.Value(n)+0))
			case *array.Decimal128:
				v := a.Value(n)
				buf = binary.LittleEndian.AppendUint64(binary.LittleEndian.AppendUint64(buf, uint64(v.HighBits())), v.LowBits())
			case *array.Boolean:
				if a.Value(n) {
					buf = append(buf, 1)
				} else {
					buf = append(buf, 0)
				}
			case *array.String:
				buf = append(binary.LittleEndian.AppendUint64(buf, uint64(len(a.Value(n)))), a.Value(n)...)
			case *array.Binary:
				buf = append(binary.LittleEndian.AppendUint64(buf, uint64(len(a.Value(n)))), a.Value(n)...)
			default:
				return fmt.Errorf("a key column of the type %s is not supported", c.DataType())
			}
		}
		h := xxh3.Hash128(buf)
		out[at] = hash{h.Hi, h.Lo}
	}
	return nil
}

// bounds are the lowest and highest values of the key columns in a file, for whole numbers, dates
// and short texts. Readers and this writer skip files with them.
type bounds struct {
	low, high map[string]any
}

func (b *bounds) see(rec arrow.RecordBatch, keys []int) {
	if b.low == nil {
		b.low, b.high = map[string]any{}, map[string]any{}
	}
	for _, i := range keys {
		column, rows := rec.ColumnName(i), int(rec.NumRows())
		if rec.Column(i).NullN() == rows || b.low[column] == false {
			continue
		}
		var low, high any
		switch a := rec.Column(i).(type) {
		case *array.Int32:
			low, high = ends(a, rows, func(x int32) any { return int64(x) })
		case *array.Int64:
			low, high = ends(a, rows, func(x int64) any { return x })
		case *array.Date32:
			low, high = ends(a, rows, func(x arrow.Date32) any { return x.ToTime().Format("2006-01-02") })
		case *array.String:
			short := true
			for n := 0; n < rows && short; n++ {
				short = a.IsNull(n) || len(a.Value(n)) <= 100 && utf8.ValidString(a.Value(n))
			}
			if short {
				low, high = ends(a, rows, func(x string) any { return strings.Clone(x) })
			}
		}
		if low == nil { // no bounds for this column
			b.low[column], b.high[column] = false, false
			continue
		}
		if b.low[column] == nil || less(low, b.low[column]) {
			b.low[column] = low
		}
		if b.high[column] == nil || less(b.high[column], high) {
			b.high[column] = high
		}
	}
}

// ends gives the lowest and the highest value of a column that has at least one.
func ends[T cmp.Ordered](a interface {
	Value(int) T
	IsNull(int) bool
}, rows int, as func(T) any) (any, any) {
	var low, high T
	for n, some := 0, false; n < rows; n++ {
		if a.IsNull(n) {
			continue
		}
		x := a.Value(n)
		if !some {
			low, high, some = x, x, true
		}
		low, high = min(low, x), max(high, x)
	}
	return as(low), as(high)
}

func less(a, b any) bool {
	if x, ok := a.(int64); ok {
		y, _ := b.(int64)
		return x < y
	}
	x, _ := a.(string)
	y, _ := b.(string)
	return x < y
}

type stats struct {
	NumRecords  int64          `json:"numRecords"`
	MinValues   map[string]any `json:"minValues,omitempty"`
	MaxValues   map[string]any `json:"maxValues,omitempty"`
	NullCount   map[string]any `json:"nullCount,omitempty"`
	TightBounds *bool          `json:"tightBounds,omitempty"`
}

func (b *bounds) stats(rows int64) *string {
	s := stats{NumRecords: rows, MinValues: map[string]any{}, MaxValues: map[string]any{}, TightBounds: ptr(true)}
	for k, v := range b.low {
		if v != false {
			s.MinValues[k], s.MaxValues[k] = v, b.high[k]
		}
	}
	raw, _ := json.Marshal(s)
	return ptr(string(raw))
}

// facts are the statistics of a file.
func (f *addFile) facts() *stats {
	if f.parsed == nil {
		f.parsed = &stats{}
		if f.Stats != nil {
			dec := json.NewDecoder(strings.NewReader(*f.Stats))
			dec.UseNumber()
			if dec.Decode(f.parsed) != nil {
				f.parsed = &stats{}
			}
		}
	}
	return f.parsed
}

// loosen marks the bounds of a file as possibly wider than its rows, after rows were deleted.
func loosen(old *string, rows int64) *string {
	all := map[string]json.RawMessage{}
	if old != nil {
		_ = json.Unmarshal([]byte(*old), &all)
	}
	all["numRecords"], _ = json.Marshal(rows)
	all["tightBounds"] = json.RawMessage("false")
	raw, _ := json.Marshal(all)
	return ptr(string(raw))
}
