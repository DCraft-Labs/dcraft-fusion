package main

// JSON -> Arrow, driven by the TABLE's schema (authoritative), straight from the raw bytes (see scan.go).

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"unsafe"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

// misfitsColumn holds, as one JSON object per row, the original of every value that did not fit its column. It is
// added to a table when the first such value arrives.
const misfitsColumn = "_cdc_misfits"

var (
	ErrUnknownFields = errors.New("documents contain fields that are not in the schema")
	errNeedMisfits   = errors.New("values do not fit and the table has no " + misfitsColumn + " column yet")
	errValue         = errors.New("the value does not fit")
	errRequired      = errors.New("the value of a required column does not fit")
)

// plan mirrors an Arrow type: for structs a name->child map, for lists the element plan.
type plan struct {
	typ     arrow.DataType
	names   map[string]int
	lower   map[string]int // the same in lower case
	order   []string
	kids    []*plan
	elem    *plan
	seen    []bool
	unknown int // number of document keys that matched no schema column
}

func newPlan(t arrow.DataType) *plan {
	p := &plan{typ: t}
	switch tt := t.(type) {
	case *arrow.StructType:
		p.names = make(map[string]int, tt.NumFields())
		p.lower = make(map[string]int, tt.NumFields())
		for i, f := range tt.Fields() {
			p.names[f.Name] = i
			p.lower[strings.ToLower(f.Name)] = i
			p.order = append(p.order, f.Name)
			p.kids = append(p.kids, newPlan(f.Type))
		}
		p.seen = make([]bool, tt.NumFields())
	case *arrow.ListType:
		p.elem = newPlan(tt.Elem())
	}
	return p
}

func schemaPlan(sc *arrow.Schema) *plan { return newPlan(arrow.StructOf(sc.Fields()...)) }

// find returns the column of a document key. guess is the likely one: documents mostly follow the schema's order.
func (p *plan) find(key string, guess int) int {
	if guess < len(p.order) && p.order[guess] == key {
		return guess
	}
	if k, ok := p.names[key]; ok {
		return k
	}
	if k, ok := p.lower[strings.ToLower(key)]; ok { // column names in the lake ignore case
		return k
	}
	return -1
}

func (p *plan) unknownKeys() int {
	n := p.unknown
	for _, k := range p.kids {
		n += k.unknownKeys()
	}
	if p.elem != nil {
		n += p.elem.unknownKeys()
	}
	return n
}

type kidFn func(int) array.Builder

// converter reads JSON values into Arrow builders. Each value adds exactly one entry to its builder: a value that
// does not fit adds a null and sets misfit.
type converter struct {
	scanner
	misfit bool
	bytes  []byte // reused for binary values
}

// BuildRecords converts upsert events into record batches of at most bs rows. Values that do not fit are counted in
// tb.Misfits.
func BuildRecords(tb *TableBatch, sc *arrow.Schema, evs []Event, bs int) ([]arrow.RecordBatch, error) {
	root := schemaPlan(sc)
	row := rowConverter{plan: root, schema: sc, misfitsAt: -1}
	if i, ok := root.names[misfitsColumn]; ok {
		row.misfitsAt = i
	}
	var out []arrow.RecordBatch
	for i := 0; i < len(evs); i += bs {
		j := min(i+bs, len(evs))
		b := array.NewRecordBuilder(memory.DefaultAllocator, sc)
		b.Reserve(j - i)
		row.kids = make([]array.Builder, sc.NumFields())
		for k := range row.kids {
			row.kids[k] = b.Field(k)
		}
		for _, e := range evs[i:j] {
			row.scanner = scanner{s: tb.Raws[e.Task][:e.End], i: int(e.Off)}
			row.convert()
			if row.err != nil {
				b.Release()
				releaseAll(out)
				return nil, &badMessage{task: e.Task, err: row.err}
			}
		}
		out = append(out, b.NewRecordBatch())
		b.Release()
	}
	if root.unknownKeys() > 0 {
		releaseAll(out)
		return nil, ErrUnknownFields
	}
	if len(row.count) > 0 && row.misfitsAt < 0 {
		releaseAll(out)
		return nil, errNeedMisfits
	}
	tb.Misfits = row.count
	return out, nil
}

// rowConverter converts whole documents and keeps the originals of values that do not fit.
type rowConverter struct {
	converter
	plan      *plan
	schema    *arrow.Schema
	kids      []array.Builder
	misfitsAt int    // column that takes the originals, -1 when the table has none
	text      []byte // originals of the current row
	count     map[string]int
}

func (r *rowConverter) convert() {
	r.text = r.text[:0]
	r.object(r.plan, func(k int) array.Builder { return r.kids[k] }, r)
	if r.misfitsAt < 0 || r.err != nil || r.plan.seen[r.misfitsAt] {
		return
	}
	if b, ok := r.kids[r.misfitsAt].(*array.StringBuilder); ok && len(r.text) > 0 {
		b.BinaryBuilder.Append(append(r.text, '}'))
	} else {
		r.kids[r.misfitsAt].AppendNull()
	}
}

// keep stores the original of a top-level value: all of it, also when only something nested inside did not fit.
func (r *rowConverter) keep(idx int, key, original string) {
	r.misfit = false
	if !r.schema.Field(idx).Nullable {
		r.err = errRequired
		return
	}
	if r.count == nil {
		r.count = map[string]int{}
	}
	r.count[r.plan.order[idx]]++
	r.text = append(r.text, "{,"[min(len(r.text), 1)])
	name, _ := json.Marshal(key)
	r.text = append(append(append(r.text, name...), ':'), original...)
}

// object streams one JSON object into the children of a record/struct; missing fields become null, unknown fields
// are counted (schema drift is handled by the writer). row is set for the document itself.
func (c *converter) object(p *plan, kids kidFn, row *rowConverter) {
	if c.peek() != '{' {
		c.fail("expected object")
		return
	}
	c.i++
	seen := p.seen
	clear(seen)
	guess := 0
	for c.err == nil {
		if c.peek() == '}' {
			c.i++
			break
		}
		key, esc := c.str()
		if esc {
			key = unescape(key)
		}
		c.expect(':')
		c.ws()
		off := c.i
		idx := p.find(key, guess)
		switch {
		case idx < 0:
			if c.peek() != 'n' { // a null needs no column
				p.unknown++
			}
			c.skip()
		case seen[idx]:
			c.skip()
			c.misfit = c.misfit || key != p.order[idx] // "Name" next to "name": one column cannot hold both
		default:
			seen[idx] = true
			c.value(p.kids[idx], kids(idx))
			guess = idx + 1
		}
		if row != nil && c.misfit && c.err == nil {
			row.keep(idx, key, c.s[off:c.i])
		}
		if c.peek() == ',' {
			c.i++
		}
	}
	for i, ok := range seen {
		if !ok && (row == nil || i != row.misfitsAt) {
			kids(i).AppendNull()
		}
	}
}

func (c *converter) value(p *plan, bld array.Builder) {
	if c.err != nil {
		return
	}
	fits := true
	switch c.peek() {
	case 'n':
		if c.token() != "null" {
			c.fail("expected null")
		}
		bld.AppendNull()
	case '"':
		s, esc := c.str()
		if esc {
			s = unescape(s)
		}
		fits = c.err != nil || c.appendText(p, bld, s)
	case '{':
		switch b := bld.(type) {
		case *array.StructBuilder:
			b.Append(true)
			c.object(p, func(k int) array.Builder { return b.FieldBuilder(k) }, nil)
		case *array.StringBuilder:
			st := c.i
			c.skip()
			b.Append(c.s[st:c.i])
		default:
			c.skip()
			fits = false
		}
	case '[':
		switch b := bld.(type) {
		case *array.ListBuilder:
			b.Append(true)
			c.i++
			vb := b.ValueBuilder()
			for c.err == nil {
				if c.peek() == ']' {
					c.i++
					break
				}
				c.value(p.elem, vb)
				if c.peek() == ',' {
					c.i++
				}
			}
		case *array.StringBuilder:
			st := c.i
			c.skip()
			b.Append(c.s[st:c.i])
		default:
			c.skip()
			fits = false
		}
	default: // number, true, false
		tok := c.token()
		if fits = appendScalar(p, bld, tok); !fits && !json.Valid([]byte(tok)) {
			c.fail("not a value")
		}
	}
	if !fits {
		c.misfit = true
		bld.AppendNull()
	}
}

// appendText adds a JSON string to a column. It reports false, and adds nothing, when the text does not fit.
func (c *converter) appendText(p *plan, bld array.Builder, s string) bool {
	switch b := bld.(type) {
	case *array.StringBuilder:
		b.Append(s)
	case *array.TimestampBuilder:
		us, err := parseMicros(s)
		if err != nil {
			return false
		}
		b.Append(arrow.Timestamp(us))
	case *array.Date32Builder:
		day, ok := parseDate(s)
		if !ok {
			return false
		}
		b.Append(arrow.Date32(day))
	case *array.Time64Builder:
		us, ok := parseClock(s)
		if !ok {
			return false
		}
		b.Append(arrow.Time64(us))
	case *array.BinaryBuilder:
		var err error
		if c.bytes, err = base64.StdEncoding.AppendDecode(c.bytes[:0], unsafe.Slice(unsafe.StringData(s), len(s))); err != nil {
			return false
		}
		b.Append(c.bytes)
	case *array.BooleanBuilder:
		return false
	default:
		return appendScalar(p, bld, s) // numbers may be sent as text
	}
	return true
}

// appendScalar does the same for a number, true or false.
func appendScalar(p *plan, bld array.Builder, tok string) (ok bool) {
	switch b := bld.(type) {
	case *array.Int64Builder:
		var n int64
		if n, ok = parseWhole(tok); ok {
			b.Append(n)
		}
	case *array.Int32Builder:
		var n int32
		if n, ok = parseWhole32(tok); ok {
			b.Append(n)
		}
	case *array.Float64Builder:
		var f float64
		if f, ok = parseFloat(tok, 64); ok {
			b.Append(f)
		}
	case *array.Float32Builder:
		var f float64
		if f, ok = parseFloat(tok, 32); ok {
			b.Append(float32(f))
		}
	case *array.Decimal128Builder:
		t := p.typ.(*arrow.Decimal128Type)
		n, fits := parseDecimal(tok, t.Precision, t.Scale)
		if ok = fits; ok {
			b.Append(n)
		}
	case *array.BooleanBuilder:
		if ok = tok == "true" || tok == "1" || tok == "false" || tok == "0"; ok {
			b.Append(tok == "true" || tok == "1")
		}
	case *array.StringBuilder:
		b.Append(tok) // numbers/bools as JSON text, like the python path for string columns
		ok = true
	case *array.TimestampBuilder: // epoch millis
		n, whole := parseWhole(tok)
		if ok = whole && n > -9e15 && n < 9e15; ok {
			b.Append(arrow.Timestamp(n * 1000))
		}
	}
	return ok
}

// keyColumns says how the key of an event becomes the key columns of an equality delete.
type keyColumns struct {
	schema *arrow.Schema
	ids    []int // Iceberg field IDs
	from   []int // per column of schema: which primary key it takes, in key order
}

// BuildKeyRecords builds the equality-delete key batches. Events whose key cannot be stored in the key columns are
// returned instead of records.
func BuildKeyRecords(tb *TableBatch, kc *keyColumns, evs []Event, bs int) (out []arrow.RecordBatch, bad []Event) {
	plans := make([]*plan, len(kc.from))
	for i := range plans {
		plans[i] = newPlan(kc.schema.Field(i).Type)
	}
	c := &converter{}
	for i := 0; i < len(evs); i += bs {
		b := array.NewRecordBuilder(memory.DefaultAllocator, kc.schema)
		for _, e := range evs[i:min(i+bs, len(evs))] {
			c.misfit = false
			for col, key := range kc.from {
				off, end := tb.keySpan(e, key)
				c.scanner = scanner{s: tb.Raws[e.Task][:end], i: int(off)}
				c.misfit = c.misfit || c.peek() == 'n'
				c.value(plans[col], b.Field(col))
				c.misfit = c.misfit || c.err != nil
			}
			if c.misfit {
				bad = append(bad, e)
			}
		}
		if len(bad) == 0 {
			out = append(out, b.NewRecordBatch())
		}
		b.Release()
	}
	if len(bad) > 0 {
		releaseAll(out)
		return nil, bad
	}
	return out, nil
}
