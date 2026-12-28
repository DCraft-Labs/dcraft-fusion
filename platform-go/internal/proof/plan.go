package proof

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/worker"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
)

// task is what the control plane tells about one comparison. It holds a password: never print it.
type task struct {
	Source       address          `json:"source"`
	SourceSchema string           `json:"source_schema"`
	SourceTable  string           `json:"source_table"`
	PrimaryKeys  []string         `json:"primary_keys"`
	Steps        []map[string]any `json:"steps"`
	PersonField  string           `json:"person_field"`
	Suppressed   []string         `json:"suppressed"`
	Retention    *retention       `json:"retention"`
	Choice       *choice          `json:"column_choice"` // nil: every column is copied

	Cursor  string           `json:"cursor_field"`
	Columns []connect.Column `json:"columns"` // of a source of the connect service, by their names there
	Copy    *place           `json:"copy"`    // nil: the lake table of the job
	Other   *place           `json:"other"`   // a table that another tool fills from the same source
	Recent  *recent          `json:"recent"`
	Repair  bool             `json:"repair"`

	view    view
	limited bool // Columns are not all that the source has, and Choice does not say so
}

// sourceNames gives Columns the names of the source. The control plane keeps them as they are sent.
func (t *task) sourceNames() {
	var out []connect.Column
	for _, c := range t.Columns {
		from, ok := t.Choice.sourceOf(c.Name, func(s string) string { return s }, nil)
		if ok { // else it is only emptied
			c.Name = from
			out = append(out, c)
		}
	}
	t.Columns = out
}

// recent limits a comparison to rows with a new time.
type recent struct {
	Column string `json:"time_column"`
	Hours  int    `json:"hours"`
}

// view is how the plan sees the copy.
type view struct {
	named   func(column string) string // nil: as in the source
	label   string
	unknown string // the reason for columns that the source does not seem to have, if a special one
	deleted string // the column that marks deleted rows
	docs    *docsCopy
}

// retention says that the lake deletes rows by their age.
type retention struct {
	Column string    `json:"time_column"`
	Before time.Time `json:"leave_out_before"` // later than the limit itself, because a run may be late
}

// kind is what a source column holds.
type kind int

const (
	kText kind = iota
	kWhole
	kDecimal
	kReal64
	kReal32
	kBool
	kDate
	kMoment     // date and time without a zone
	kMomentZone // with one
	kClock
	kBytes
	kUUID
	kJSON
)

type sourceColumn struct {
	name     string
	kind     kind
	typeName string
}

// column is one column that is compared.
type column struct {
	lake string
	src  sourceColumn // name only, for MongoDB
	form form
	typ  arrow.DataType

	typeName string // in the copy
}

type skipped struct {
	Column string `json:"column"`
	Reason string `json:"reason"`
}

// plan says which columns are compared, and how.
type plan struct {
	columns []column
	keys    []int // positions in columns, in the order the source sorts by
	skipped []skipped
	inLake  map[string]bool // lake columns, lower case
	chosen  *choice
	unseen  map[string]bool // MongoDB: fields that are in documents but not in the lake
	aged    int             // position of the column that tells a row's age, or -1
	before  int64           // in the form fMoment: older rows are left out on both sides

	recent     int    // position of the column that tells whether a row is new, or -1 for all rows
	since      int64  // in the form fMoment
	anyAge     bool   // look at single rows, whatever their time
	detail     bool   // records say which columns differ
	misfits    string // the copy's column with the values that did not fit
	misfitRows int64
	deleted    string
	doc        *docs // the copy holds documents
}

// only limits the comparison to new rows.
func (p *plan) only(r *recent) error {
	if r == nil {
		return nil
	}
	if p.doc != nil {
		return worker.Permanent(errors.New("a vector store does not keep the time of a row in a form that can be compared, so only the whole table can be"))
	}
	p.recent = slices.IndexFunc(p.columns, func(c column) bool {
		return strings.EqualFold(p.chosen.nameOf(c.src.name), r.Column) && c.form == fMoment
	})
	if p.recent < 0 {
		return worker.Permanent(fmt.Errorf("the column %q does not hold a time on both sides, so the changes of the last hours cannot be told apart", r.Column))
	}
	p.since = time.Now().Add(-time.Duration(r.Hours) * time.Hour).Truncate(time.Second).UnixMicro()
	return nil
}

func (p *plan) isRecent(at string) bool {
	n, err := strconv.ParseInt(at, 10, 64)
	return err != nil || n >= p.since
}

// limit leaves rows out that the lake deletes because of their age.
func (p *plan) limit(r *retention) error {
	if r == nil {
		return nil
	}
	p.aged = slices.IndexFunc(p.columns, func(c column) bool { return strings.EqualFold(c.lake, r.Column) && c.form == fMoment })
	if p.aged < 0 {
		return worker.Permanent(fmt.Errorf("rows of this table are deleted by their age in the column %q, but that column cannot be compared as a time. "+
			"Deleted rows would look like missing ones, so the table cannot be compared", r.Column))
	}
	p.before = r.Before.UnixMicro()
	return nil
}

// old tells whether a row is beyond the limit. at is the text of its time; a row without a time is never deleted.
func (p *plan) old(at string) bool {
	n, err := strconv.ParseInt(at, 10, 64)
	return err == nil && n < p.before
}

func (p *plan) keyForms() []form {
	out := make([]form, len(p.keys))
	for i, k := range p.keys {
		out[i] = p.columns[k].form
	}
	return out
}

func (p *plan) names() (out []string) {
	for _, c := range p.columns {
		out = append(out, c.lake)
	}
	return out
}

func (p *plan) skip(name, reason string) { p.skipped = append(p.skipped, skipped{name, reason}) }

// changedBySteps lists, in lower case, the lake columns that transform steps write.
func changedBySteps(steps []map[string]any) map[string]bool {
	out := map[string]bool{}
	text := func(s map[string]any, name, def string) string {
		if v, ok := s[name].(string); ok && v != "" {
			return v
		}
		return def
	}
	for _, s := range steps {
		col := text(s, "column", "")
		def := col
		switch text(s, "type", "") {
		case "json_flatten_child", "flatten_child_table":
			continue
		case "json_flatten_inline", "flatten_inline":
			renames, _ := s["output_columns"].(map[string]any)
			fields, _ := s["json_schema"].(map[string]any)
			for f := range fields {
				out[strings.ToLower(text(renames, f, col+"_"+f))] = true
			}
			continue
		case "date_op":
			def = col + "_" + text(s, "operation", "year")
		case "json_extract":
			def = col + "_extracted"
		case "expression":
			def = "expr_result"
		}
		out[strings.ToLower(text(s, "output_column", def))] = true
	}
	return out
}

// lakeFields returns the table's columns with the types they are read as.
func lakeFields(sc *iceberg.Schema) ([]arrow.Field, error) {
	as, err := table.SchemaToArrowSchema(sc, nil, false, false)
	if err != nil {
		return nil, err
	}
	return as.Fields(), nil
}

// newPlan matches lake and source columns. src is nil for MongoDB, which declares none. keys are
// the source's row key columns in index order.
func newPlan(fields []arrow.Field, src []sourceColumn, keys []string, steps []map[string]any, chosen *choice) (*plan, error) {
	return newPlanFor(fields, src, keys, steps, chosen, view{label: "the lake"})
}

func newPlanFor(fields []arrow.Field, src []sourceColumn, keys []string, steps []map[string]any, chosen *choice, v view) (*plan, error) {
	p := &plan{chosen: chosen, inLake: map[string]bool{}, unseen: map[string]bool{}, aged: -1, recent: -1}
	if v.named == nil {
		v.named = func(column string) string { return column }
	}
	unknown := cmp.Or(v.unknown, "the source has no such column")
	changed := changedBySteps(steps)
	for _, f := range fields {
		low := strings.ToLower(f.Name)
		p.inLake[low] = true
		if strings.EqualFold(f.Name, v.deleted) && v.deleted != "" {
			p.deleted = f.Name
			p.skip(f.Name, "it marks deleted rows")
			continue
		}
		if low == connect.Misfits {
			p.misfits = f.Name
		}
		if strings.HasPrefix(low, "_cdc_") {
			p.skip(f.Name, "the writer adds it")
			continue
		}
		if changed[low] {
			p.skip(f.Name, "a transform step writes it")
			continue
		}
		from, ok := chosen.sourceOf(f.Name, v.named, src)
		if !ok {
			p.skip(f.Name, leftOut)
			continue
		}
		c := column{lake: f.Name, src: sourceColumn{name: from}, typ: f.Type}
		if src == nil {
			if c.form, ok = formOf(f.Type); !ok {
				p.skip(f.Name, fmt.Sprintf("the type %s cannot be compared", typeName(f)))
				continue
			}
		} else {
			at := slices.IndexFunc(src, func(s sourceColumn) bool { return strings.EqualFold(s.name, from) })
			if at < 0 {
				p.skip(f.Name, unknown)
				continue
			}
			c.src = src[at]
			if c.form, ok = pair(c.src.kind, f.Type); !ok {
				p.skip(f.Name, fmt.Sprintf("source type %s is stored as %s", c.src.typeName, typeName(f)))
				continue
			}
		}
		if src == nil && v.docs != nil {
			c.form = fText
		}
		c.typeName = typeName(f)
		p.columns = append(p.columns, c)
	}
	if v.deleted != "" && p.deleted == "" {
		return nil, worker.Permanent(fmt.Errorf("%s has no column %q that could mark deleted rows", v.label, v.deleted))
	}
	for _, s := range src {
		if v.docs != nil {
			break
		}
		if !chosen.copies(s.name) {
			if !p.inLake[strings.ToLower(v.named(s.name))] { // else it was skipped above
				p.skip(s.name, leftOut)
			}
		} else if !p.inLake[strings.ToLower(v.named(chosen.nameOf(s.name)))] {
			p.skip(s.name, v.label+" has no such column")
		}
	}
	for _, k := range keys {
		at := slices.IndexFunc(p.columns, func(c column) bool { return strings.EqualFold(c.lake, v.named(k)) })
		if at < 0 {
			return nil, worker.Permanent(fmt.Errorf("the row key column %q cannot be compared, so rows cannot be matched", k))
		}
		if src == nil && p.columns[at].form == fLoose {
			p.columns[at].form = fText // a key must keep its exact text
		}
		if f := p.columns[at].form; f == fNested || f == fLoose {
			return nil, worker.Permanent(fmt.Errorf("the row key column %q holds JSON, so rows cannot be matched", k))
		}
		p.keys = append(p.keys, at)
	}
	if len(p.keys) == 0 {
		return nil, worker.Permanent(errors.New("the table has no row key, so rows cannot be matched"))
	}
	if v.docs != nil {
		var err error
		if p.doc, err = v.docs.wanted(p, src); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// typeName is what the destination calls the type of a column.
func typeName(f field) string {
	if s, ok := f.Metadata.GetValue(native); ok {
		return s
	}
	return f.Type.String()
}

// rounded says what a type cannot keep. Such values are compared as the copy keeps them.
func (c *column) rounded() string {
	switch {
	case c.typ.ID() != arrow.FLOAT64 && c.typ.ID() != arrow.FLOAT32:
		if t, ok := c.typ.(*arrow.TimestampType); ok && c.src.kind == kMomentZone && t.TimeZone == "" {
			return "the time zone is not kept"
		}
	case c.src.kind == kDecimal:
		return "decimal numbers are kept as floating-point numbers, so digits can be lost"
	case c.src.kind == kWhole:
		return "whole numbers are kept as floating-point numbers, so large ones can be rounded"
	case c.src.kind == kReal64 && c.typ.ID() == arrow.FLOAT32:
		return "numbers are kept with half of their digits"
	}
	return ""
}

// pair picks the form for a source kind and a lake type, or says that they do not match.
func pair(k kind, typ arrow.DataType) (form, bool) {
	own, ok := formOf(typ)
	if !ok {
		return 0, false
	}
	if typ == jsonText {
		return fLoose, k == kJSON
	}
	number := k == kWhole || k == kDecimal || k == kReal64 || k == kReal32
	switch own {
	case fNumber:
		if k == kBool {
			return fBool, true
		}
		return fNumber, number
	case fReal64, fReal32:
		if k == kReal32 {
			return fReal32, true
		}
		return own, number
	case fBool:
		return fBool, k == kBool || k == kWhole
	case fMoment:
		return fMoment, k == kDate || k == kMoment || k == kMomentZone
	case fClock:
		return fClock, k == kClock
	case fUUID:
		return fUUID, k == kUUID || k == kText
	case fBytes:
		return fBytes, k == kBytes
	case fNested:
		return fNested, k == kJSON
	}
	// the lake keeps text
	return map[kind]form{kText: fText, kWhole: fNumber, kDecimal: fNumber, kReal64: fReal64, kReal32: fReal32,
		kBool: fBool, kDate: fMoment, kMoment: fMoment, kMomentZone: fMoment, kClock: fClock, kBytes: fText,
		kUUID: fUUID, kJSON: fLoose}[k], true
}

// writeSource writes one value of an SQL source. raw is the text the database gave, base64 for bytes.
func (c *column) writeSource(raw string) (text string, null bool) {
	if c.src.kind != kJSON {
		return c.form.canon(raw), false
	}
	v, err := parseJSON(raw)
	if err != nil {
		return unreadable + raw, false
	}
	return canonAny(v, c.form, c.typ)
}
