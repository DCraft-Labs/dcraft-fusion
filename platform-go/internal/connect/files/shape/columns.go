// Package shape finds the columns of data that does not describe itself well, such as JSON, and
// writes values the way contract/README.md asks. The Kafka and file sources share it.
package shape

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"dcraft/platform/internal/connect"
)

// Columns are the columns of one table, in the order in which they were first seen.
type Columns struct {
	List  []connect.Column
	place map[string]int
}

func NewColumns(list []connect.Column) *Columns {
	c := &Columns{place: map[string]int{}}
	for _, one := range list {
		c.Learn(one)
	}
	return c
}

func (c *Columns) Find(name string) (connect.Column, bool) {
	i, ok := c.place[name]
	if !ok {
		return connect.Column{}, false
	}
	return c.List[i], true
}

// Learn adds a column, or widens the type of a known one when no value can be lost by it. It
// reports whether anything changed. Any other new type is not taken over: values that do not fit
// are then kept in _cdc_misfits by the writer, and a person is told.
func (c *Columns) Learn(col connect.Column) bool {
	i, known := c.place[col.Name]
	if !known {
		c.place[col.Name] = len(c.List)
		c.List = append(c.List, col)
		return true
	}
	old := &c.List[i]
	wide, ok := widen(*old, col)
	if !ok {
		return false
	}
	wide.Name, wide.Nullable = old.Name, old.Nullable || col.Nullable
	if same(*old, wide) {
		return false
	}
	*old = wide
	return true
}

func same(a, b connect.Column) bool {
	return a.Type == b.Type && a.Nullable == b.Nullable && deref(a.Precision) == deref(b.Precision) && deref(a.Scale) == deref(b.Scale)
}

func deref(p *int) int {
	if p == nil {
		return -1
	}
	return *p
}

// widen returns a type that holds every value of both without changing it.
func widen(a, b connect.Column) (connect.Column, bool) {
	switch {
	case a.Type == connect.Decimal && b.Type == connect.Decimal:
		if a.Precision == nil || b.Precision == nil || a.Scale == nil || b.Scale == nil {
			return a, true
		}
		scale := max(*a.Scale, *b.Scale)
		precision := max(*a.Precision-*a.Scale, *b.Precision-*b.Scale) + scale
		if precision > 38 {
			return a, false
		}
		return DecimalColumn(precision, scale), true
	case a.Type == b.Type:
		return a, true
	case a.Type == connect.Int && b.Type == connect.Long, a.Type == connect.Float && b.Type == connect.Double:
		return b, true
	case a.Type == connect.Long && b.Type == connect.Int, a.Type == connect.Double && b.Type == connect.Float:
		return a, true
	}
	return a, false
}

func DecimalColumn(precision, scale int) connect.Column {
	return connect.Column{Type: connect.Decimal, Precision: &precision, Scale: &scale}
}

// Guess collects samples before a table has columns, so that the type fits as many as possible.
type Guess struct {
	order []string
	seen  map[string]connect.Column
}

func (g *Guess) Add(row map[string]any, order []string) {
	if g.seen == nil {
		g.seen = map[string]connect.Column{}
	}
	for _, name := range order {
		col, ok := Infer(row[name])
		if !ok {
			continue
		}
		old, known := g.seen[name]
		if !known {
			g.order = append(g.order, name)
			g.seen[name] = col
			continue
		}
		g.seen[name] = join(old, col)
	}
}

func (g *Guess) Columns() []connect.Column {
	out := make([]connect.Column, 0, len(g.order))
	for _, name := range g.order {
		col := g.seen[name]
		col.Name, col.Nullable = name, true
		out = append(out, col)
	}
	return out
}

// join is widen for guessed types: what does not go together becomes text.
func join(a, b connect.Column) connect.Column {
	if w, ok := widen(a, b); ok {
		return w
	}
	number := func(t string) bool { return t == connect.Int || t == connect.Long || t == connect.Double }
	if number(a.Type) && number(b.Type) {
		return connect.Column{Type: connect.Double}
	}
	return connect.Column{Type: connect.String}
}

// Infer names the type of a JSON value. ok is false for null: it says nothing about the type.
func Infer(v any) (col connect.Column, ok bool) {
	switch x := v.(type) {
	case nil:
		return col, false
	case bool:
		return connect.Column{Type: connect.Boolean}, true
	case json.Number:
		s := x.String()
		if _, err := strconv.ParseInt(s, 10, 64); err == nil {
			return connect.Column{Type: connect.Long}, true
		}
		if digits := strings.TrimPrefix(s, "-"); !strings.ContainsAny(s, ".eE") {
			if len(digits) <= 38 {
				return DecimalColumn(38, 0), true
			}
			return connect.Column{Type: connect.String}, true
		}
		return connect.Column{Type: connect.Double}, true
	case int32:
		return connect.Column{Type: connect.Int}, true
	case int, int64:
		return connect.Column{Type: connect.Long}, true
	case float32, float64:
		return connect.Column{Type: connect.Double}, true
	case []any:
		return connect.Column{Type: connect.List}, true
	case map[string]any:
		return connect.Column{Type: connect.Struct}, true
	}
	return connect.Column{Type: connect.String}, true
}

// Fit writes a value in the way its column asks. A value that does not fit stays as it is: the
// writer then keeps its text in _cdc_misfits instead of changing it.
func Fit(kind string, v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case json.Number:
		if kind == connect.Decimal || kind == connect.String {
			return x.String()
		}
		if kind == connect.Double && !strings.ContainsAny(x.String(), ".eE") {
			// A whole number that a double cannot hold would be rounded without a word.
			if f, err := x.Float64(); err != nil || strconv.FormatFloat(f, 'f', -1, 64) != x.String() {
				return map[string]any{"number": x.String()}
			}
		}
	case float64:
		return Float(x)
	case float32:
		return Float(float64(x))
	case bool:
		if kind == connect.String {
			return strconv.FormatBool(x)
		}
	case []any, map[string]any:
		if kind == connect.String {
			raw, err := json.Marshal(x)
			if err == nil {
				return string(raw)
			}
		}
	}
	return v
}

// Float writes the values that JSON has no number for as text.
func Float(f float64) any {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	return f
}

// Object reads one JSON object and the order of its fields. Numbers keep all their digits.
func Object(raw []byte) (row map[string]any, order []string, err error) {
	v, err := Value(raw)
	if err != nil {
		return nil, nil, err
	}
	row, ok := v.(map[string]any)
	if !ok {
		return nil, nil, fmt.Errorf("it is not a JSON object")
	}
	return row, Fields(raw), nil
}

// Value reads exactly one JSON value.
func Value(raw []byte) (any, error) {
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("it is not UTF-8 text")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, fmt.Errorf("it is not valid JSON") // the error itself could quote the content
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, fmt.Errorf("something follows the JSON value")
	}
	return v, nil
}

// Fields lists the names of an object in the order of the text. path leads to an inner object.
func Fields(raw []byte, path ...string) []string {
	d := json.NewDecoder(bytes.NewReader(raw))
	if t, _ := d.Token(); t != json.Delim('{') {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for d.More() {
		t, err := d.Token()
		name, ok := t.(string)
		var value json.RawMessage
		if err != nil || !ok || d.Decode(&value) != nil {
			break
		}
		if len(path) > 0 && name == path[0] {
			return Fields(value, path[1:]...)
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	if len(path) > 0 {
		return nil
	}
	return out
}

// Seen tells whether a sample had a value in this field.
func (g *Guess) Seen(name string) (connect.Column, bool) {
	c, ok := g.seen[name]
	return c, ok
}
