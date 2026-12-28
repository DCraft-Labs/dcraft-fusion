// Package steps runs the transform steps of a connection: masks, casts, text, date, JSON and
// computed columns. It gives the same results as transform-worker/engine.py, which runs them in
// DuckDB 1.4; testdata/make.py writes the results the tests compare with. DuckDB itself needs
// cgo, which this service is built without.
//
// A step that cannot be repeated exactly is refused with its name, never skipped: a skipped step
// could be a mask.
package steps

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Column has the same fields as connect.Column, so one converts to the other.
type Column struct {
	Name      string
	Type      string
	Nullable  bool
	Precision *int
	Scale     *int
}

// Plan is a list of steps, ready to run on rows with fixed columns. It is safe for concurrent use.
type Plan struct {
	in      int
	out     []Column
	load    []func(any) (any, error) // per input column that a step reads or writes; nil for the others
	run     []operation
	store   []func(any) any // per output column that was loaded or added
	misfits int             // place of the misfits column, or -1
	written map[string]bool // input columns whose value a step replaces
	tokens  *tokens         // nil when no step makes them
}

type operation struct {
	name string
	do   func(row []any) error
}

// table is the state of the columns while the steps are compiled.
type table struct {
	cols    []Column
	types   []kind
	used    []bool
	written []bool
	keys    []string
	inputs  int
	misfits string
	tokens  *tokens
}

// Compile checks the steps against the columns. misfits is the column that keeps the text of values
// that did not fit; steps cannot use it. The error names the step and says why it is refused.
func Compile(raw []json.RawMessage, in []Column, keys []string, misfits string) (*Plan, error) {
	t := &table{cols: slices.Clone(in), types: make([]kind, len(in)), used: make([]bool, len(in)),
		written: make([]bool, len(in)), keys: keys, inputs: len(in), misfits: misfits}
	seen := map[string]bool{}
	for i, c := range in {
		t.types[i] = kindOf(c)
		if low := strings.ToLower(c.Name); seen[low] {
			return nil, fmt.Errorf("transform steps cannot be used on a table with two columns called %s", low)
		} else {
			seen[low] = true
		}
	}
	p := &Plan{in: len(in), misfits: -1, written: map[string]bool{}}
	for i, r := range raw {
		var s step
		if err := json.Unmarshal(r, &s.fields); err != nil || s.fields == nil {
			return nil, fmt.Errorf("transform step %d cannot be read", i+1)
		}
		kind, err := s.text("type", "")
		name := fmt.Sprintf("transform step %d (%s)", i+1, kind)
		if col, e := s.text("column", ""); e == nil && col != "" {
			name = fmt.Sprintf("transform step %d (%s on %s)", i+1, kind, col)
		}
		if err == nil {
			build, known := builders[kind]
			if !known {
				return nil, fmt.Errorf("%s: this kind of step is not supported", name)
			}
			var ops []func([]any) error
			if ops, err = build(t, s); err == nil {
				for _, do := range ops {
					p.run = append(p.run, operation{name, do})
				}
			}
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
	}
	p.out, p.tokens = t.cols, t.tokens
	p.load, p.store = make([]func(any) (any, error), len(in)), make([]func(any) any, len(t.cols))
	for i := range t.cols {
		if i < len(in) {
			if t.cols[i].Name == misfits {
				p.misfits = i
			}
			if !t.used[i] {
				continue
			}
			p.load[i] = loader(kindOf(in[i]))
			if t.written[i] {
				p.written[in[i].Name] = true
			}
			if !t.written[i] {
				continue // it was only read, so the value goes on as it came
			}
		}
		p.store[i] = storer(t.types[i])
	}
	return p, nil
}

var builders = map[string]func(*table, step) ([]func([]any) error, error){
	"cast": castStep, "string_op": textStep, "math_op": mathStep, "date_op": dateStep, "mask": maskStep,
	"json_extract": extractStep, "json_flatten_inline": inlineStep, "expression": expressionStep,
	"json_flatten_child": func(*table, step) ([]func([]any) error, error) {
		return nil, errors.New("it fills a second table, which this kind of destination does not support")
	},
	"udf": func(*table, step) ([]func([]any) error, error) {
		return nil, errors.New("Python functions cannot run here")
	},
}

// Columns are the columns after the steps, with new ones at the end.
func (p *Plan) Columns() []Column { return slices.Clone(p.out) }

// Run returns the row after the steps. values line up with the columns given to Compile and are not
// changed. Errors never contain a value.
func (p *Plan) Run(values []any) ([]any, error) {
	if len(values) != p.in {
		return nil, fmt.Errorf("the row has %d values for %d columns", len(values), p.in)
	}
	row := make([]any, len(p.out))
	copy(row, values)
	for i, load := range p.load {
		if load == nil || values[i] == nil {
			continue
		}
		v, err := load(values[i])
		if err != nil {
			return nil, fmt.Errorf("column %s: %w", p.out[i].Name, err)
		}
		row[i] = v
	}
	for _, op := range p.run {
		if err := op.do(row); err != nil {
			return nil, fmt.Errorf("%s: %w", op.name, err)
		}
	}
	for i := range row {
		switch {
		case p.store[i] != nil:
			if row[i] != nil {
				row[i] = p.store[i](row[i])
			}
		case i < p.in:
			row[i] = values[i]
		}
	}
	if p.misfits >= 0 {
		var err error
		if row[p.misfits], err = p.scrub(row[p.misfits]); err != nil {
			return nil, err
		}
	}
	return row, nil
}

// scrub removes the original text of columns that a step replaces. Without it, a value that did not
// fit its column would get past a mask.
func (p *Plan) scrub(v any) (any, error) {
	text, ok := v.(string)
	if !ok || len(p.written) == 0 {
		return v, nil
	}
	var kept map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &kept); err != nil {
		return nil, errors.New("the values that did not fit cannot be read")
	}
	for name := range kept {
		if p.written[name] {
			kept[name] = json.RawMessage(`"(left out because a transform step replaces this column)"`)
		}
	}
	raw, err := json.Marshal(kept)
	return string(raw), err
}

// find returns the place of a column. DuckDB ignores case in names, so this does too.
func (t *table) find(name string) (int, error) {
	for i, c := range t.cols {
		if strings.EqualFold(c.Name, name) && c.Name != t.misfits {
			t.used[i] = true
			return i, nil
		}
	}
	if name == "" {
		return 0, errors.New("it names no column")
	}
	return 0, fmt.Errorf("the table has no column %s", name)
}

type value func(row []any) (any, error)

// assign stores a computed value in a column. A new column gets the type add; an existing one keeps
// its type, and the value is cast to it.
func (t *table) assign(name string, add kind, from kind, v value) (func([]any) error, error) {
	if name == "" || strings.EqualFold(name, t.misfits) {
		return nil, fmt.Errorf("%q cannot be the output column", name)
	}
	for _, k := range t.keys {
		if strings.EqualFold(k, name) {
			return nil, fmt.Errorf("it changes the key column %s, so later deletes would not find the row. Write to another column", k)
		}
	}
	at := slices.IndexFunc(t.cols, func(c Column) bool { return strings.EqualFold(c.Name, name) })
	if at < 0 {
		at = len(t.cols)
		t.cols, t.types = append(t.cols, columnOf(name, add)), append(t.types, add)
		t.used, t.written = append(t.used, true), append(t.written, true)
	}
	t.used[at], t.written[at] = true, true
	t.cols[at].Nullable = true
	conv, err := caster(from, t.types[at])
	if err != nil {
		return nil, fmt.Errorf("its result cannot be stored in the column %s: %w", t.cols[at].Name, err)
	}
	return func(row []any) error {
		x, err := v(row)
		if err == nil && x != nil {
			x, err = conv(x)
		}
		row[at] = x
		return err
	}, nil
}

// one is the usual case: a step with a single assignment.
func one(f func([]any) error, err error) ([]func([]any) error, error) {
	if err != nil {
		return nil, err
	}
	return []func([]any) error{f}, nil
}

// step reads the settings of one step the way the Python code does.
type step struct{ fields map[string]json.RawMessage }

func (s step) has(key string) bool {
	raw, ok := s.fields[key]
	return ok && string(raw) != "null"
}

func (s step) text(key, otherwise string) (string, error) {
	if !s.has(key) {
		return otherwise, nil
	}
	var v string
	if err := json.Unmarshal(s.fields[key], &v); err != nil {
		return "", fmt.Errorf("%s must be text", key)
	}
	return v, nil
}

// texts reads several settings at once.
func (s step) texts(into map[string]*string) error {
	for key, at := range into {
		v, err := s.text(key, *at)
		if err != nil {
			return err
		}
		*at = v
	}
	return nil
}

// params returns the first of the given objects that is not empty.
func (s step) params(keys ...string) (step, error) {
	for _, k := range keys {
		if !s.has(k) {
			continue
		}
		var out step
		if err := json.Unmarshal(s.fields[k], &out.fields); err != nil {
			return out, fmt.Errorf("%s must be an object", k)
		}
		if len(out.fields) > 0 {
			return out, nil
		}
	}
	return step{}, nil
}
