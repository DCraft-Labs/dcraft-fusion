package kafka

import (
	"encoding/hex"
	"fmt"
	"math/big"
	"time"

	"github.com/twmb/avro"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/files/shape"
)

// avroShape turns an Avro schema into nodes.
type avroShape struct{ known map[string]*node }

func (a *avroShape) of(s *avro.SchemaNode, space string) *node {
	if n := a.semantic(s); n != nil {
		return n
	}
	switch s.Type {
	case "null":
		return plain(connect.String)
	case "boolean":
		return plain(connect.Boolean)
	case "int":
		switch s.LogicalType {
		case "date":
			return moments(connect.Date)
		case "time-millis":
			return moments(connect.Time)
		}
		return plain(connect.Int)
	case "long":
		switch s.LogicalType {
		case "timestamp-millis", "timestamp-micros", "timestamp-nanos":
			return moments(connect.Timestamptz)
		case "local-timestamp-millis", "local-timestamp-micros", "local-timestamp-nanos":
			return moments(connect.Timestamp)
		case "time-micros", "time-nanos":
			return moments(connect.Time)
		}
		return plain(connect.Long)
	case "float":
		return &node{col: connect.Column{Type: connect.Float}, conv: func(v any) any { return shape.Fit(connect.Float, v) }}
	case "double":
		return &node{col: connect.Column{Type: connect.Double}, conv: func(v any) any { return shape.Fit(connect.Double, v) }}
	case "string", "enum":
		n := plain(connect.String)
		a.keep(s, space, n)
		return n
	case "bytes", "fixed":
		n := a.bytes(s)
		a.keep(s, space, n)
		return n
	case "array":
		item := a.of(s.Items, space)
		return &node{col: connect.Column{Type: connect.List}, conv: func(v any) any {
			list, ok := v.([]any)
			if !ok {
				return v
			}
			for i := range list {
				list[i] = item.write(list[i])
			}
			return list
		}}
	case "map":
		value := a.of(s.Values, space)
		return &node{col: connect.Column{Type: connect.Struct}, conv: func(v any) any {
			m, ok := v.(map[string]any)
			for k := range m {
				m[k] = value.write(m[k])
			}
			if !ok {
				return v
			}
			return m
		}}
	case "union":
		return a.union(s, space)
	case "record", "error":
		n := &node{col: connect.Column{Type: connect.Struct}}
		a.keep(s, space, n) // before its fields: they may refer to it
		space = s.Namespace
		for i := range s.Fields {
			f := &s.Fields[i]
			n.fields = append(n.fields, named(a.of(&f.Type, space), f.Name, nullable(&f.Type)))
		}
		n.conv = record(n)
		return n
	}
	for _, name := range []string{s.Type, space + "." + s.Type} {
		if n := a.known[name]; n != nil {
			return &node{col: n.col, fields: n.fields, conv: n.write} // a record may contain itself
		}
	}
	return plain(connect.String)
}

func record(n *node) func(any) any {
	return func(v any) any {
		m, ok := v.(map[string]any)
		if !ok {
			return v
		}
		for _, f := range n.fields {
			if x, there := m[f.col.Name]; there {
				m[f.col.Name] = f.write(x)
			}
		}
		return m
	}
}

func nullable(s *avro.SchemaNode) bool {
	for i := range s.Branches {
		if s.Branches[i].Type == "null" {
			return true
		}
	}
	return s.Type == "null"
}

func (a *avroShape) keep(s *avro.SchemaNode, space string, n *node) {
	if s.Name == "" {
		return
	}
	a.known[s.Name] = n
	if s.Namespace != "" {
		space = s.Namespace
	}
	a.known[space+"."+s.Name] = n
}

func (a *avroShape) semantic(s *avro.SchemaNode) *node {
	name, _ := s.Props["connect.name"].(string)
	if name == "" || s.LogicalType != "" {
		return nil
	}
	n := semantic(name, 0, 0)
	if n == nil || s.Type != "record" {
		return n
	}
	a.keep(s, s.Namespace, n)
	return n
}

func (a *avroShape) bytes(s *avro.SchemaNode) *node {
	switch s.LogicalType {
	case "decimal":
		scale := s.Scale
		return &node{col: shape.DecimalColumn(min(max(s.Precision, 1), 38), min(scale, 38)), conv: func(v any) any {
			if r, ok := v.(*big.Rat); ok {
				return r.FloatString(scale)
			}
			return v
		}}
	case "uuid":
		return &node{col: connect.Column{Type: connect.String}, conv: func(v any) any {
			if u, ok := v.([16]byte); ok {
				h := hex.EncodeToString(u[:])
				return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
			}
			return v
		}}
	case "duration":
		return &node{col: connect.Column{Type: connect.String}, conv: func(v any) any { return fmt.Sprint(v) }}
	}
	return &node{col: connect.Column{Type: connect.Binary}, conv: func(v any) any {
		if b, ok := v.([]byte); ok {
			return base64Text(b)
		}
		return v
	}}
}

// moments writes the Go values that the Avro library returns for dates and times.
func moments(kind string) *node {
	return &node{col: connect.Column{Type: kind}, conv: func(v any) any {
		switch t := v.(type) {
		case time.Time:
			if kind == connect.Date {
				return dateText(floorDays(t))
			}
			return moment(t, t.UnixMicro(), kind == connect.Timestamptz)
		case time.Duration:
			return timeOfDay(int64(t), time.Nanosecond)
		}
		return v
	}}
}

func floorDays(t time.Time) int64 {
	s := t.Unix()
	if s < 0 && s%86400 != 0 {
		return s/86400 - 1
	}
	return s / 86400
}

// union: one real type is that type. Whole numbers share a type; anything else becomes text.
func (a *avroShape) union(s *avro.SchemaNode, space string) *node {
	var real []*node
	for i := range s.Branches {
		if s.Branches[i].Type != "null" {
			real = append(real, a.of(&s.Branches[i], space))
		}
	}
	if len(real) == 0 {
		return plain(connect.String)
	}
	if len(real) == 1 {
		return real[0]
	}
	kind := connect.String
	numbers := true
	for _, n := range real {
		numbers = numbers && (n.col.Type == connect.Int || n.col.Type == connect.Long) && n.conv == nil
	}
	if numbers {
		return plain(connect.Long)
	}
	return &node{col: connect.Column{Type: kind}, conv: func(v any) any { return shape.Fit(kind, loose(v)) }}
}

// loose writes a value whose union branch is not known.
func loose(v any) any {
	switch x := v.(type) {
	case []byte:
		return base64Text(x)
	case time.Time:
		return moment(x, x.UnixMicro(), true)
	case time.Duration:
		return timeOfDay(int64(x), time.Nanosecond)
	case *big.Rat:
		if n, exact := x.FloatPrec(); exact {
			return x.FloatString(n)
		}
		return x.RatString()
	case int, int32, int64, [16]byte, avro.Duration:
		return fmt.Sprint(x)
	case float32, float64:
		return fmt.Sprint(x)
	case []any:
		for i := range x {
			x[i] = loose(x[i])
		}
	case map[string]any:
		for k := range x {
			x[k] = loose(x[k])
		}
	}
	return v
}
