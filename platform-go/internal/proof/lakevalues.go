package proof

import (
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/extensions"
)

// lakeText writes value i of a lake column.
func lakeText(col arrow.Array, i int, f form) (text string, null bool, err error) {
	if col.IsNull(i) {
		return "", true, nil
	}
	switch a := col.(type) {
	case *array.Dictionary:
		return lakeText(a.Dictionary(), a.GetValueIndex(i), f)
	case *extensions.UUIDArray:
		return a.Value(i).String(), false, nil
	case array.ExtensionArray:
		return lakeText(a.Storage(), i, f)
	case array.StringLike:
		return f.canon(a.Value(i)), false, nil
	case *array.Boolean:
		return f.canon(strconv.FormatBool(a.Value(i))), false, nil
	case *array.Float64:
		return f.canon(realText(a.Value(i), 64)), false, nil
	case *array.Float32:
		return f.canon(realText(float64(a.Value(i)), 32)), false, nil
	case *array.Decimal128:
		return f.canon(a.Value(i).ToString(a.DataType().(*arrow.Decimal128Type).Scale)), false, nil
	case *array.Timestamp:
		return strconv.FormatInt(micros(int64(a.Value(i)), a.DataType().(*arrow.TimestampType).Unit), 10), false, nil
	case *array.Date32:
		return strconv.FormatInt(int64(a.Value(i))*24*3600*1_000_000, 10), false, nil
	case *array.Time64:
		return strconv.FormatInt(micros(int64(a.Value(i)), a.DataType().(*arrow.Time64Type).Unit), 10), false, nil
	case *array.Time32:
		return strconv.FormatInt(micros(int64(a.Value(i)), a.DataType().(*arrow.Time32Type).Unit), 10), false, nil
	case *array.Binary:
		return base64.StdEncoding.EncodeToString(a.Value(i)), false, nil
	case *array.LargeBinary:
		return base64.StdEncoding.EncodeToString(a.Value(i)), false, nil
	case *array.FixedSizeBinary:
		return base64.StdEncoding.EncodeToString(a.Value(i)), false, nil
	case *array.Struct, *array.Map, array.ListLike:
		var b strings.Builder
		err := writeLake(&b, col, i)
		return b.String(), false, err
	}
	if arrow.IsInteger(col.DataType().ID()) {
		return f.canon(col.ValueStr(i)), false, nil
	}
	return "", false, fmt.Errorf("lake columns of type %s cannot be compared", col.DataType())
}

func micros(v int64, unit arrow.TimeUnit) int64 {
	switch unit {
	case arrow.Second:
		return v * 1_000_000
	case arrow.Millisecond:
		return v * 1000
	case arrow.Nanosecond:
		return time.Unix(0, v).UnixMicro()
	}
	return v
}

// writeLake is writeTyped for a value that is already in the lake.
func writeLake(b *strings.Builder, col arrow.Array, i int) error {
	if col.IsNull(i) {
		b.WriteString("null")
		return nil
	}
	switch a := col.(type) {
	case *array.Struct:
		b.WriteByte('{')
		for k, f := range a.DataType().(*arrow.StructType).Fields() {
			if a.Field(k).IsNull(i) {
				continue
			}
			b.WriteString(strconv.Quote(f.Name))
			b.WriteByte(':')
			if err := writeLake(b, a.Field(k), i); err != nil {
				return err
			}
			b.WriteByte(',')
		}
		b.WriteByte('}')
		return nil
	case *array.Map:
		from, to := a.ValueOffsets(i)
		items := make([]string, 0, to-from)
		for k := int(from); k < int(to); k++ {
			name, _, err := lakeText(a.Keys(), k, fText)
			if err != nil {
				return err
			}
			var one strings.Builder
			one.WriteString(strconv.Quote(name) + ":")
			if err := writeLake(&one, a.Items(), k); err != nil {
				return err
			}
			items = append(items, one.String())
		}
		writeSorted(b, items)
		return nil
	case array.ListLike:
		from, to := a.ValueOffsets(i)
		b.WriteByte('[')
		for k := int(from); k < int(to); k++ {
			if err := writeLake(b, a.ListValues(), k); err != nil {
				return err
			}
			b.WriteByte(',')
		}
		b.WriteByte(']')
		return nil
	}
	f, ok := formOf(col.DataType())
	if !ok {
		return fmt.Errorf("lake columns of type %s cannot be compared", col.DataType())
	}
	text, _, err := lakeText(col, i, f)
	b.WriteString(strconv.Quote(text))
	return err
}
