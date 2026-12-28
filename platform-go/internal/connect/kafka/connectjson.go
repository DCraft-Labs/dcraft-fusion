package kafka

import (
	"encoding/base64"
	"encoding/json"
	"strconv"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/files/shape"
)

func (s *connectSchema) node(depth int) *node {
	raw := s.raw(depth)
	digits, _ := strconv.Atoi(s.Parameters["connect.decimal.precision"])
	scale, _ := strconv.Atoi(s.Parameters["scale"])
	n := semantic(s.Name, digits, scale)
	if n == nil {
		if raw.col.Type == connect.Binary {
			return &node{col: raw.col} // base64 text already
		}
		return raw
	}
	inner := n.conv
	return &node{col: n.col, conv: func(v any) any {
		if v == nil {
			return nil
		}
		return inner(s.unpack(raw.write(v)))
	}}
}

// unpack turns base64 text into bytes where a meaning such as a decimal is read from them.
func (s *connectSchema) unpack(v any) any {
	switch s.Type {
	case "bytes":
		if t, ok := v.(string); ok {
			if b, err := base64.StdEncoding.DecodeString(t); err == nil {
				return b
			}
		}
	case "struct":
		m, ok := v.(map[string]any)
		if !ok {
			return v
		}
		out := make(map[string]any, len(m))
		for k, x := range m {
			out[k] = x
		}
		for i := range s.Fields {
			f := &s.Fields[i]
			out[f.Field] = f.unpack(out[f.Field])
		}
		return out
	}
	return v
}

func (s *connectSchema) raw(depth int) *node {
	if depth > 50 {
		return plain(connect.String)
	}
	whole := func(kind string) *node {
		return &node{col: connect.Column{Type: kind}, conv: func(v any) any {
			if j, ok := v.(json.Number); ok {
				if n, err := j.Int64(); err == nil {
					return n
				}
			}
			return v
		}}
	}
	fit := func(kind string) *node {
		return &node{col: connect.Column{Type: kind}, conv: func(v any) any { return shape.Fit(kind, v) }}
	}
	switch s.Type {
	case "int8", "int16", "int32":
		return whole(connect.Int)
	case "int64":
		return whole(connect.Long)
	case "float", "float32":
		return fit(connect.Float)
	case "double", "float64":
		return fit(connect.Double)
	case "boolean":
		return plain(connect.Boolean)
	case "bytes":
		return plain(connect.Binary)
	case "array":
		item := plain(connect.String)
		if s.Items != nil {
			item = s.Items.node(depth + 1)
		}
		return &node{col: connect.Column{Type: connect.List}, conv: func(v any) any {
			list, _ := v.([]any)
			for i := range list {
				list[i] = item.write(list[i])
			}
			return v
		}}
	case "map":
		value := plain(connect.String)
		if s.Values != nil {
			value = s.Values.node(depth + 1)
		}
		return &node{col: connect.Column{Type: connect.Struct}, conv: func(v any) any {
			m, _ := v.(map[string]any)
			for k := range m {
				m[k] = value.write(m[k])
			}
			return v // maps whose keys are not text arrive as a list of pairs
		}}
	case "struct":
		n := plain(connect.Struct)
		for i := range s.Fields {
			f := &s.Fields[i]
			n.fields = append(n.fields, named(f.node(depth+1), f.Field, f.Optional))
		}
		n.conv = record(n)
		return n
	}
	return plain(connect.String)
}
