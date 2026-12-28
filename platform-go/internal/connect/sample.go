package connect

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"dcraft/platform/internal/contract"
)

// Limits of a sample and of a preview.
const (
	sampleRows  = 100
	sampleBytes = 2 << 20
	sampleTime  = 25 * time.Second
)

// sample collects the first rows of one table instead of sending them. Nothing is stored or reported.
type sample struct {
	most  int
	table Table
	rows  []json.RawMessage
	bytes int
	full  bool   // most rows, or as many bytes as fit
	ended bool   // the table has no more rows
	whole *whole // set: all rows are wanted, see compare.go
}

var errSampled = errors.New("the sample is complete")

func (s *sample) add(load bool, rows []Change) error {
	if s.whole != nil {
		return s.whole.take(load, rows)
	}
	for _, c := range rows {
		if c.Row == nil { // a DELETE
			continue
		}
		row := marshal(c.Row)
		if len(s.rows) == s.most || len(s.rows) > 0 && s.bytes+len(row) > sampleBytes {
			s.full = true
			break
		}
		s.rows, s.bytes = append(s.rows, row), s.bytes+len(row)
	}
	if s.full = s.full || len(s.rows) == s.most; s.full {
		return errSampled
	}
	return nil
}

// tableAsked is the table a person looks at.
type tableAsked struct {
	Schema string   `json:"schema"`
	Name   string   `json:"name"`
	Keys   []string `json:"keys"`
	Cursor string   `json:"cursor_field"`
}

type sampleQuestion struct {
	question
	Table tableAsked `json:"table"`
	Limit int        `json:"limit"`
}

var sampling = make(chan struct{}, 4) // so many people at the same time

// takeSample reads a source the way a connection does, up to the first rows of the table.
func takeSample(ctx context.Context, q sampleQuestion) (any, error) {
	select {
	case sampling <- struct{}{}:
		defer func() { <-sampling }()
	default:
		return nil, errors.New("several samples are read right now. Try again in a moment")
	}
	ctx, stop := context.WithTimeout(ctx, sampleTime)
	defer stop()
	set := maps.Clone(q.Settings)
	delete(set, "group") // Kafka: the offsets of the consumer group must not move because somebody looks
	src, err := openSource(ctx, q.Kind, set)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	s := &sample{most: sampleRows}
	if q.Limit > 0 {
		s.most = min(q.Limit, sampleRows)
	}
	f := &Feed{sample: s, stop: func() {}, alive: func() {}, a: assignment{Epoch: 1, Tables: []assigned{{Schema: q.Table.Schema, Name: q.Table.Name,
		Keys: q.Table.Keys, Cursor: q.Table.Cursor, Routes: []route{{ConnectionID: "sample", Keys: q.Table.Keys}}}}}}
	f.settle()
	err = src.Read(ctx, f)
	if !s.full && !s.ended && ctx.Err() == nil && err != nil {
		return nil, err
	}
	// With the time over, what was read so far is still of use.
	return map[string]any{"columns": append([]Column{}, s.table.Columns...), "keys": append([]string{}, s.table.Keys...), "rows": append([]json.RawMessage{}, s.rows...),
		"complete": s.full || s.ended}, nil
}

type previewQuestion struct {
	Columns []Column          `json:"columns"`
	Keys    []string          `json:"keys"`
	Steps   []json.RawMessage `json:"steps"`
	Rows    []json.RawMessage `json:"rows"`
}

type previewedRow struct {
	Before  map[string]any `json:"before"`
	After   map[string]any `json:"after"`             // nil when the row would be set aside
	Error   string         `json:"error,omitempty"`   // why
	Misfits []string       `json:"misfits,omitempty"` // columns whose value does not fit
}

// preview runs the steps on rows with the code that the writer uses, and writes nothing.
func preview(_ context.Context, q previewQuestion) (any, error) {
	if len(q.Rows) > sampleRows {
		return nil, fmt.Errorf("a preview takes at most %d rows", sampleRows)
	}
	in := &Target{Name: "preview", Columns: slices.Clone(q.Columns), Keys: q.Keys}
	t := &table{Target: in, steps: q.Steps}
	in.Columns = append(in.Columns, Column{Name: Misfits, Type: String, Nullable: true})
	if err := t.compile(nil); err != nil {
		return map[string]any{"refused": err.Error()}, nil
	}
	if t.plan != nil {
		t.plan.UseTokens(exampleToken)
	}
	out := make([]previewedRow, 0, len(q.Rows))
	for _, raw := range q.Rows {
		row, misfits, err := rowOf(in, 1, &contract.Event{Op: "INSERT", PK: raw, After: raw})
		if err != nil {
			out = append(out, previewedRow{Error: err.Error()})
			continue
		}
		one := previewedRow{Before: shown(in.Columns, row.Values)}
		if misfits > 0 {
			var kept map[string]json.RawMessage
			_ = json.Unmarshal([]byte(row.Values[len(row.Values)-1].(string)), &kept)
			one.Misfits = slices.Sorted(maps.Keys(kept))
		}
		values := row.Values
		if t.plan != nil {
			if values, err = t.plan.Run(values); err != nil {
				one.Error = err.Error()
			}
		}
		if err == nil {
			one.After = shown(t.out.Columns, values)
		}
		out = append(out, one)
	}
	return map[string]any{"columns_in": typesOf(in.Columns), "columns": typesOf(t.out.Columns), "rows": out}, nil
}

// typesOf names the columns and their types for people.
func typesOf(columns []Column) []map[string]string {
	out := []map[string]string{}
	for _, c := range columns {
		if c.Type == Decimal && c.Precision != nil && c.Scale != nil {
			c.Type = fmt.Sprintf("decimal(%d, %d)", *c.Precision, *c.Scale)
		}
		if c.Name != Misfits {
			out = append(out, map[string]string{"name": c.Name, "type": c.Type})
		}
	}
	return out
}

// shown writes values as contract/README.md says, without the column of the misfits.
func shown(columns []Column, values []any) map[string]any {
	out := make(map[string]any, len(columns))
	for i, c := range columns {
		if c.Name == Misfits {
			continue
		}
		switch v := values[i].(type) {
		case time.Time:
			switch c.Type {
			case Date:
				out[c.Name] = v.Format(time.DateOnly)
			case Timestamptz:
				out[c.Name] = v.UTC().Format("2006-01-02T15:04:05.000000Z")
			default:
				out[c.Name] = v.Format("2006-01-02T15:04:05.000000")
			}
		case []byte:
			out[c.Name] = base64.StdEncoding.EncodeToString(v)
		case float64:
			if out[c.Name] = v; math.IsNaN(v) || math.IsInf(v, 0) {
				out[c.Name] = fmt.Sprint(v)
			}
		default:
			out[c.Name] = v
		}
	}
	return out
}
