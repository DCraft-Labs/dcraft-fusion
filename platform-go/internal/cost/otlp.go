package cost

import (
	"errors"
	"math"

	"google.golang.org/protobuf/encoding/protowire"
)

// ReadLog reads the attributes of each record of an OTLP log export: opentelemetry-proto 1.x,
// ExportLogsServiceRequest. Only text and whole numbers are kept. Four fields of that format are
// needed, so they are read by hand instead of taking in a library for it.
func ReadLog(raw []byte) (records []map[string]any, err error) {
	defer func() {
		if recover() != nil {
			records, err = nil, errors.New("not an OTLP log export")
		}
	}()
	for _, resource := range parts(raw, 1) {
		for _, scope := range parts(resource, 2) {
			for _, record := range parts(scope, 2) {
				found := map[string]any{}
				for _, attribute := range parts(record, 6) {
					key, value := parts(attribute, 1), parts(attribute, 2)
					if len(key) == 1 && len(value) == 1 {
						found[string(key[0])] = anyValue(value[0])
					}
				}
				records = append(records, found)
			}
		}
	}
	return records, nil
}

// parts returns the fields with this number that hold bytes: texts and messages.
func parts(b []byte, want protowire.Number) (out [][]byte) {
	each(b, func(n protowire.Number, t protowire.Type, v []byte) {
		if n == want && t == protowire.BytesType {
			inner, _ := protowire.ConsumeBytes(v)
			out = append(out, inner)
		}
	})
	return out
}

func anyValue(b []byte) (out any) {
	each(b, func(n protowire.Number, t protowire.Type, v []byte) {
		switch {
		case n == 1 && t == protowire.BytesType:
			s, _ := protowire.ConsumeBytes(v)
			out = string(s)
		case n == 3 && t == protowire.VarintType:
			i, _ := protowire.ConsumeVarint(v)
			out = int64(i)
		case n == 4 && t == protowire.Fixed64Type:
			f, _ := protowire.ConsumeFixed64(v)
			if d := math.Float64frombits(f); d == math.Trunc(d) && math.Abs(d) < 1<<53 {
				out = int64(d)
			}
		}
	})
	return out
}

// each panics on broken input; ReadLog turns that into an error.
func each(b []byte, field func(protowire.Number, protowire.Type, []byte)) {
	for len(b) > 0 {
		n, t, tag := protowire.ConsumeTag(b)
		if tag < 0 {
			panic("tag")
		}
		size := protowire.ConsumeFieldValue(n, t, b[tag:])
		if size < 0 {
			panic("value")
		}
		field(n, t, b[tag:tag+size])
		b = b[tag+size:]
	}
}
