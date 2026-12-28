package files

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/file"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/files/shape"
)

const parquetBatch = 1000

// openParquet reads a file in small parts: one buffer per column, never a whole row group.
func openParquet(ctx context.Context, st store, o object, who string) (c *content, err error) {
	src := &random{ctx: ctx, st: st, o: o}
	start := make([]byte, 4)
	if _, err := src.ReadAt(start, 0); err != nil && err != io.EOF {
		return nil, err
	}
	if start[0] == 0x1f && start[1] == 0x8b {
		return nil, connect.Fatal(errors.New("the Parquet file is packed with gzip. Parquet is compressed inside, so write it without gzip"))
	}
	bad := func(err error) error {
		if refused := (refusal{}); errors.Is(err, errChanged) || errors.As(err, &refused) || ctx.Err() != nil {
			return err
		}
		if stop := (tooMuch{}); errors.As(err, &stop) {
			return stop.error
		}
		return fmt.Errorf("the Parquet file cannot be read: %w", err)
	}
	end := make([]byte, 8) // the length of the description, and PAR1
	if _, err := src.ReadAt(end, o.Size-8); err == nil && string(end[4:]) == "PAR1" && binary.LittleEndian.Uint32(end) > mostFooter {
		return nil, connect.Fatal(fmt.Errorf("the description at the end of the Parquet file is larger than %d MB", mostFooter>>20))
	}
	mem := &counted{room: room{ctx: ctx, who: who}}
	defer func() {
		if c == nil {
			mem.free()
		}
	}()
	props := parquet.NewReaderProperties(mem)
	props.BufferedStreamEnabled = true
	props.BufferSize = 1 << 20
	pf, err := file.NewParquetReader(src, file.WithReadProps(props))
	if err != nil {
		return nil, bad(err)
	}
	columns := pf.MetaData().Schema.NumColumns()
	if columns > mostColumns {
		_ = pf.Close()
		return nil, errColumns
	}
	props.BufferSize = int64(min(max((64<<20)/max(columns, 1), 16<<10), 1<<20)) // one for each column
	fr, err := pqarrow.NewFileReader(pf, pqarrow.ArrowReadProperties{BatchSize: batchOf(pf)}, mem)
	if err != nil {
		_ = pf.Close()
		return nil, bad(err)
	}
	schema, err := fr.Schema()
	if err != nil {
		_ = pf.Close()
		return nil, bad(err)
	}
	c = &content{}
	for i, f := range schema.Fields() {
		for _, before := range schema.Fields()[:i] {
			if before.Name == f.Name {
				_ = pf.Close()
				return nil, connect.Fatal(fmt.Errorf("two columns are called %s", f.Name))
			}
		}
		col := arrowColumn(f.Type)
		col.Name, col.Nullable = f.Name, true
		c.cols = append(c.cols, col)
	}
	var rr pqarrow.RecordReader
	if err := guarded(func() (err error) { rr, err = fr.GetRecordReader(ctx, nil, nil); return err }); err != nil {
		_ = pf.Close()
		return nil, bad(err)
	}
	var batch arrow.RecordBatch
	at := 0
	more := func() error {
		mem.batch()
		at = 0
		return guarded(func() (err error) { batch, err = rr.Read(); return err })
	}
	c.next = func() (map[string]any, []byte, error) {
		for batch == nil || at >= int(batch.NumRows()) {
			if err := more(); err != nil {
				if err == io.EOF {
					return nil, nil, io.EOF
				}
				return nil, nil, bad(err)
			}
		}
		row := make(map[string]any, len(c.cols))
		for i, col := range c.cols {
			row[col.Name] = arrowValue(batch.Column(i), at)
		}
		at++
		return row, nil, nil
	}
	c.skip = func(n int64) error {
		for ; n > 0; n-- { // whole pages are only decoded, not turned into rows
			for batch == nil || at >= int(batch.NumRows()) {
				if err := more(); err != nil {
					return bad(err)
				}
			}
			at++
		}
		return nil
	}
	c.holds = func() bool { return mem.taken > 0 }
	c.close = func() { rr.Release(); _ = pf.Close(); mem.free() }
	return c, nil
}

// batchOf is how many rows are unpacked together: fewer when they are large.
func batchOf(pf *file.Reader) int64 {
	var rows, size int64
	for i := range pf.NumRowGroups() {
		g := pf.MetaData().RowGroup(i)
		if n := g.NumRows(); n > 0 {
			rows, size = rows+n, size+g.TotalByteSize()
		}
	}
	return min(max((32<<20)*rows/max(size, 1), 1), parquetBatch)
}

func arrowColumn(t arrow.DataType) connect.Column {
	kind := connect.String
	switch x := t.(type) {
	case *arrow.BooleanType:
		kind = connect.Boolean
	case *arrow.Int8Type, *arrow.Int16Type, *arrow.Int32Type, *arrow.Uint8Type, *arrow.Uint16Type:
		kind = connect.Int
	case *arrow.Int64Type, *arrow.Uint32Type:
		kind = connect.Long
	case *arrow.Uint64Type:
		return shape.DecimalColumn(20, 0)
	case *arrow.Float16Type, *arrow.Float32Type:
		kind = connect.Float
	case *arrow.Float64Type:
		kind = connect.Double
	case arrow.DecimalType:
		if p, s := int(x.GetPrecision()), int(x.GetScale()); p <= 38 && s >= 0 {
			return shape.DecimalColumn(p, s)
		}
	case *arrow.Date32Type, *arrow.Date64Type:
		kind = connect.Date
	case *arrow.Time32Type, *arrow.Time64Type:
		kind = connect.Time
	case *arrow.TimestampType:
		if kind = connect.Timestamp; x.TimeZone != "" {
			kind = connect.Timestamptz
		}
	case *arrow.BinaryType, *arrow.LargeBinaryType, *arrow.FixedSizeBinaryType, *arrow.BinaryViewType:
		kind = connect.Binary
	case *arrow.StructType, *arrow.MapType:
		kind = connect.Struct
	case *arrow.DictionaryType:
		return arrowColumn(x.ValueType)
	case arrow.ExtensionType:
		if x.ExtensionName() != "arrow.uuid" && x.ExtensionName() != "arrow.json" {
			return arrowColumn(x.StorageType())
		}
	case arrow.ListLikeType:
		kind = connect.List
	}
	return connect.Column{Type: kind}
}

func fourDigits(t time.Time, layout string, raw any) any {
	if t.Year() < 1 || t.Year() > 9999 {
		return raw
	}
	return t.Format(layout)
}

// arrowValue writes one value as contract/README.md asks.
func arrowValue(a arrow.Array, i int) any {
	if a.IsNull(i) {
		return nil
	}
	const moment = "2006-01-02T15:04:05.999999999"
	switch x := a.(type) {
	case *array.Boolean:
		return x.Value(i)
	case *array.Int8:
		return int64(x.Value(i))
	case *array.Int16:
		return int64(x.Value(i))
	case *array.Int32:
		return int64(x.Value(i))
	case *array.Int64:
		return x.Value(i)
	case *array.Uint8:
		return int64(x.Value(i))
	case *array.Uint16:
		return int64(x.Value(i))
	case *array.Uint32:
		return int64(x.Value(i))
	case *array.Uint64:
		return strconv.FormatUint(x.Value(i), 10)
	case *array.Float16:
		return shape.Float(float64(x.Value(i).Float32()))
	case *array.Float32:
		return shape.Float(float64(x.Value(i)))
	case *array.Float64:
		return shape.Float(x.Value(i))
	case *array.Decimal128:
		return x.Value(i).ToString(x.DataType().(*arrow.Decimal128Type).Scale)
	case *array.Decimal256:
		return x.Value(i).ToString(x.DataType().(*arrow.Decimal256Type).Scale)
	case *array.Date32:
		return fourDigits(x.Value(i).ToTime(), time.DateOnly, int64(x.Value(i)))
	case *array.Date64:
		return fourDigits(x.Value(i).ToTime(), time.DateOnly, int64(x.Value(i)))
	case *array.Time32:
		return x.Value(i).ToTime(x.DataType().(*arrow.Time32Type).Unit).Format("15:04:05.999999999")
	case *array.Time64:
		return x.Value(i).ToTime(x.DataType().(*arrow.Time64Type).Unit).Format("15:04:05.999999999")
	case *array.Timestamp:
		kind := x.DataType().(*arrow.TimestampType)
		layout := moment
		if kind.TimeZone != "" {
			layout += "Z"
		}
		return fourDigits(x.Value(i).ToTime(kind.Unit).UTC(), layout, int64(x.Value(i)))
	case *array.Binary:
		return base64.StdEncoding.EncodeToString(x.Value(i))
	case *array.LargeBinary:
		return base64.StdEncoding.EncodeToString(x.Value(i))
	case *array.BinaryView:
		return base64.StdEncoding.EncodeToString(x.Value(i))
	case *array.FixedSizeBinary:
		return base64.StdEncoding.EncodeToString(x.Value(i))
	case *array.Dictionary:
		return arrowValue(x.Dictionary(), x.GetValueIndex(i))
	case *array.Struct:
		out := make(map[string]any, x.NumField())
		for n, f := range x.DataType().(*arrow.StructType).Fields() {
			out[f.Name] = arrowValue(x.Field(n), i)
		}
		return out
	case *array.Map:
		from, to := x.ValueOffsets(i)
		out := make(map[string]any, to-from)
		for n := from; n < to; n++ {
			out[fmt.Sprint(arrowValue(x.Keys(), int(n)))] = arrowValue(x.Items(), int(n))
		}
		return out
	case array.ListLike:
		from, to := x.ValueOffsets(i)
		out := make([]any, 0, to-from)
		for n := from; n < to; n++ {
			out = append(out, arrowValue(x.ListValues(), int(n)))
		}
		return out
	case array.ExtensionArray:
		if name := x.ExtensionType().ExtensionName(); name != "arrow.uuid" && name != "arrow.json" {
			return arrowValue(x.Storage(), i)
		}
	}
	return a.ValueStr(i)
}
