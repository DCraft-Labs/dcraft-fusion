package shortcut

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"time"
)

var stopsEarly = regexp.MustCompile(`(?i)\blimit\b|\bfetch\b|\boffset\b`)

// compare runs on DuckDB what Trino just answered. It counts only when no table changed meanwhile.
func (f *Front) compare(fl *flight, trino *Result, took time.Duration) {
	ctx, end := context.WithTimeout(context.Background(), duckTime)
	defer end()
	e := Event{Print: fl.plan.Print, Columns: trino.Columns, TrinoMS: took.Milliseconds()}
	began := time.Now()
	duck, err := f.Duck.run(ctx, fl.duck, trino.Columns)
	e.DuckMS = time.Since(began).Milliseconds()
	var no refusal
	switch now, look := f.Catalog.Look(ctx, fl.plan.Tables); {
	case errors.As(err, &no):
		e.Kind, e.Why = "different", no.Error()
	case err != nil:
		e.Kind, e.Why = "unclear", err.Error()
	case look != nil || now.versions() != fl.versions:
		e.Kind, e.Why = "unclear", "a table changed between the two runs"
	default:
		e.Kind, e.Why = "same", difference(trino.Rows, duck.Rows)
		if e.Why != "" {
			e.Kind = "different"
			if stopsEarly.MatchString(fl.sql) && len(trino.Rows) == len(duck.Rows) {
				e.Kind, e.Why = "unclear", "with LIMIT each engine may choose other rows"
			}
		}
	}
	f.Policy.Tell(e)
}

// difference compares rows in any order, because engines order equal rows as they like. It says
// what kind of difference there is, never the values.
func difference(a, b []json.RawMessage) string {
	if len(a) != len(b) {
		return fmt.Sprintf("Trino gave %d rows and DuckDB %d", len(a), len(b))
	}
	x, err := cells(a)
	y, err2 := cells(b)
	if err != nil || err2 != nil {
		return "a result could not be read"
	}
	for i := range x {
		if len(x[i]) != len(y[i]) {
			return "the rows have another number of columns"
		}
		for c := range x[i] {
			if !alike(x[i][c], y[i][c]) {
				return fmt.Sprintf("column %d has other values", c+1)
			}
		}
	}
	return ""
}

func cells(rows []json.RawMessage) ([][]any, error) {
	out := make([][]any, len(rows))
	for i, raw := range rows {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if err := d.Decode(&out[i]); err != nil {
			return nil, err
		}
	}
	// Exact cells first: numbers with a point can differ in the last digit.
	slices.SortStableFunc(out, func(a, b []any) int {
		for _, inexact := range []bool{false, true} {
			for c := range min(len(a), len(b)) {
				x, fx := float(a[c])
				y, fy := float(b[c])
				if (fx || fy) != inexact {
					continue
				}
				if n := cmp.Compare(x, y); inexact && fx && fy && n != 0 {
					return n
				}
				if n := cmp.Compare(fmt.Sprint(a[c]), fmt.Sprint(b[c])); (!inexact || fx != fy) && n != 0 {
					return n
				}
			}
		}
		return 0
	})
	return out, nil
}

// float reports whether a cell is a number that both engines may round differently.
func float(v any) (float64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	if _, err := n.Int64(); err == nil {
		return 0, false
	}
	f, err := n.Float64()
	return f, err == nil
}

func alike(a, b any) bool {
	if fmt.Sprint(a) == fmt.Sprint(b) && (a == nil) == (b == nil) {
		return true
	}
	x, ok := a.(json.Number)
	y, ok2 := b.(json.Number)
	if !ok || !ok2 {
		return false
	}
	_, exact := x.Int64()
	_, exact2 := y.Int64()
	if exact == nil && exact2 == nil {
		return false
	}
	f, err := x.Float64()
	g, err2 := y.Float64()
	return err == nil && err2 == nil && (f == g || math.Abs(f-g) <= 1e-9*max(math.Abs(f), math.Abs(g)))
}
