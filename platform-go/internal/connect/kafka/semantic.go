package kafka

import (
	"encoding/base64"
	"math/big"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/files/shape"
)

// node describes a value whose schema is known: its column type, the fields of a record, and
// how to write the raw value. A value that conv cannot use stays as it is, so that the writer
// keeps its text in _cdc_misfits.
type node struct {
	col    connect.Column
	fields []*node // of a record, in order; their names are in col.Name
	conv   func(any) any
}

func (n *node) field(name string) *node {
	if n == nil {
		return nil
	}
	for _, f := range n.fields {
		if f.col.Name == name {
			return f
		}
	}
	return nil
}

func (n *node) write(v any) any {
	if v == nil || n == nil || n.conv == nil {
		return v
	}
	return n.conv(v)
}

func plain(kind string) *node { return &node{col: connect.Column{Type: kind}} }

func named(n *node, name string, nullable bool) *node {
	out := *n
	out.col.Name, out.col.Nullable = name, nullable
	return &out
}

// semantic knows the type names that Kafka Connect and Debezium put next to a raw type. Raw
// values are int64, string, []byte or a record. zero digits means the precision is not given.
func semantic(name string, digits, scale int) *node {
	days := func(n int64) any { return dateText(n) }
	switch name {
	case "org.apache.kafka.connect.data.Date", "io.debezium.time.Date":
		return number(connect.Date, days)
	case "org.apache.kafka.connect.data.Time", "io.debezium.time.Time":
		return number(connect.Time, func(n int64) any { return timeOfDay(n, time.Millisecond) })
	case "io.debezium.time.MicroTime":
		return number(connect.Time, func(n int64) any { return timeOfDay(n, time.Microsecond) })
	case "io.debezium.time.NanoTime":
		return number(connect.Time, func(n int64) any { return timeOfDay(n, time.Nanosecond) })
	case "io.debezium.time.Timestamp":
		return number(connect.Timestamp, func(n int64) any { return moment(time.UnixMilli(n), n, false) })
	case "io.debezium.time.MicroTimestamp":
		return number(connect.Timestamp, func(n int64) any { return moment(time.UnixMicro(n), n, false) })
	case "io.debezium.time.NanoTimestamp":
		return number(connect.Timestamp, func(n int64) any { return moment(time.Unix(0, n), n, false) })
	case "org.apache.kafka.connect.data.Timestamp":
		return number(connect.Timestamptz, func(n int64) any { return moment(time.UnixMilli(n), n, true) })
	case "io.debezium.time.ZonedTimestamp":
		return text(connect.Timestamptz, func(s string) any {
			t, err := time.Parse(time.RFC3339Nano, s)
			if err != nil {
				return s // "infinity", for example
			}
			return moment(t, s, true)
		})
	case "io.debezium.time.IsoDate":
		return text(connect.Date, func(s string) any { return strings.TrimSuffix(s, "Z") })
	case "io.debezium.time.IsoTime":
		return text(connect.Time, func(s string) any { return strings.TrimSuffix(s, "Z") })
	case "io.debezium.time.IsoTimestamp":
		return text(connect.Timestamp, func(s string) any { return strings.TrimSuffix(s, "Z") })
	case "org.apache.kafka.connect.data.Decimal":
		if digits <= 0 || digits > 38 {
			digits = 38
		}
		return &node{col: shape.DecimalColumn(digits, min(max(scale, 0), digits)), conv: func(v any) any {
			if b, ok := v.([]byte); ok {
				return decimalText(b, scale)
			}
			return v
		}}
	case "io.debezium.data.VariableScaleDecimal":
		// Each value has its own scale, so no decimal column can hold all of them exactly.
		return &node{col: connect.Column{Type: connect.String}, conv: func(v any) any {
			m, ok := v.(map[string]any)
			if !ok {
				return v
			}
			b, isBytes := m["value"].([]byte)
			s, isScale := whole(m["scale"])
			if !isBytes || !isScale {
				return v
			}
			return decimalText(b, int(s))
		}}
	}
	return nil
}

func number(kind string, write func(int64) any) *node {
	return &node{col: connect.Column{Type: kind}, conv: func(v any) any {
		if n, ok := whole(v); ok {
			return write(n)
		}
		return v
	}}
}

func text(kind string, write func(string) any) *node {
	return &node{col: connect.Column{Type: kind}, conv: func(v any) any {
		if s, ok := v.(string); ok {
			return write(s)
		}
		return v
	}}
}

func whole(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int32:
		return int64(n), true
	case int64:
		return n, true
	}
	return 0, false
}

func dateText(days int64) any {
	if days < -719162 || days > 2932896 { // years 1 to 9999
		return days
	}
	return time.Unix(days*86400, 0).UTC().Format(time.DateOnly)
}

func timeOfDay(n int64, unit time.Duration) any {
	day := int64(24 * time.Hour / unit)
	if n < 0 || n >= day {
		return n
	}
	return time.Unix(0, 0).UTC().Add(time.Duration(n) * unit).Format("15:04:05.999999999")
}

// moment writes a date and time. raw is kept when the year has no four digits.
func moment(t time.Time, raw any, zone bool) any {
	t = t.UTC()
	if t.Year() < 1 || t.Year() > 9999 {
		return raw
	}
	out := t.Format("2006-01-02T15:04:05.999999999")
	if zone {
		out += "Z"
	}
	return out
}

// decimalText reads a big-endian two's complement number, the way Java and Avro write decimals.
func decimalText(b []byte, scale int) string {
	n := new(big.Int).SetBytes(b)
	if len(b) > 0 && b[0]&0x80 != 0 {
		n.Sub(n, new(big.Int).Lsh(big.NewInt(1), uint(len(b))*8))
	}
	if scale < 0 {
		return n.Mul(n, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(-scale)), nil)).String()
	}
	digits := new(big.Int).Abs(n).String()
	if len(digits) <= scale {
		digits = strings.Repeat("0", scale-len(digits)+1) + digits
	}
	if scale > 0 {
		digits = digits[:len(digits)-scale] + "." + digits[len(digits)-scale:]
	}
	if n.Sign() < 0 {
		return "-" + digits
	}
	return digits
}

func base64Text(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
