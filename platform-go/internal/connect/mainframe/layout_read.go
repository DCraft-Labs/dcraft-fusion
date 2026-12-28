package mainframe

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/text/encoding/charmap"

	"dcraft/platform/internal/connect"
)

// Pages are the names of the code pages, for the settings form.
var Pages = []string{"IBM037", "IBM1140", "IBM273", "IBM1141", "IBM500", "IBM1148", "IBM1047"}

func pageOf(name string) (*[256]rune, error) {
	base, euro := "", false
	switch name {
	case "IBM037", "":
		base = page037
	case "IBM1140":
		base, euro = page037, true
	case "IBM273":
		base = page273
	case "IBM1141":
		base, euro = page273, true
	case "IBM500":
		base = page500
	case "IBM1148":
		base, euro = page500, true
	case "IBM1047":
		var out [256]rune
		for i := range out {
			out[i] = charmap.CodePage1047.DecodeByte(byte(i))
		}
		return &out, nil
	default:
		return nil, fmt.Errorf("the code page %q is not known", clip(name))
	}
	var out [256]rune
	copy(out[:], []rune(base))
	if euro {
		out[0x9f] = '€'
	}
	return &out, nil
}

// rule says when a view is the right one.
type rule struct {
	field *item
	at    int
	any   []string
}

// Layout reads records of one table.
type Layout struct {
	root    *item
	columns []*item
	size    int // of the longest record
	varies  bool
	page    *[256]rune
	counts  map[*item]counter
}

type counter struct {
	field *item
	at    int
}

// Layouts reads the settings: copybooks under a line such as [orders], and rules such as
// "orders: DETAIL when REC-TYPE = D, E".
func Layouts(copybooks, rules, page string, tables []string) (map[string]*Layout, error) {
	at, err := pageOf(page)
	if err != nil {
		return nil, err
	}
	texts := map[string]*strings.Builder{}
	var now *strings.Builder
	for i, line := range strings.Split(copybooks, "\n") {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
			name := strings.TrimSpace(s[1 : len(s)-1])
			if !slices.Contains(tables, name) {
				return nil, fmt.Errorf("line %d of the copybooks: there is no table %s in the settings", i+1, clip(name))
			}
			if texts[name] != nil {
				return nil, fmt.Errorf("line %d of the copybooks: %s has two copybooks", i+1, name)
			}
			now = &strings.Builder{}
			texts[name] = now
			continue
		}
		if now == nil && s != "" {
			if len(tables) != 1 {
				return nil, errors.New("write the name of the table above each copybook, such as [orders]")
			}
			now = &strings.Builder{}
			texts[tables[0]] = now
		}
		if now != nil {
			now.WriteString(line + "\n")
		}
	}
	out := map[string]*Layout{}
	for _, name := range tables {
		if texts[name] == nil {
			return nil, fmt.Errorf("the table %s has no copybook. Write [%s] and its copybook", name, name)
		}
		if out[name], err = newLayout(texts[name].String(), at); err != nil {
			return nil, fmt.Errorf("the copybook of %s: %w", name, err)
		}
	}
	return out, addRules(out, rules, tables)
}

func newLayout(text string, page *[256]rune) (*Layout, error) {
	root, err := parse(text)
	if err != nil {
		return nil, err
	}
	l := &Layout{root: root, page: page, varies: root.varies(), counts: map[*item]counter{}}
	if _, _, err := root.check(1); err != nil {
		return nil, err
	}
	l.size = root.one()
	root.columnsOf(&l.columns)
	if len(l.columns) == 0 {
		return nil, errors.New("no field has a name")
	}
	if err := giveNames(l.columns); err != nil {
		return nil, err
	}
	return l, l.findCounts(root)
}

// findCounts looks for the fields that DEPENDING ON names.
func (l *Layout) findCounts(it *item) error {
	for _, b := range it.below {
		if b.countBy != "" {
			found := l.root.find(b.countBy)
			if len(found) != 1 {
				return fmt.Errorf("line %d: DEPENDING ON %s: there must be exactly one field with this name", b.line, b.countBy)
			}
			at, err := place(found[0])
			if err != nil {
				return fmt.Errorf("line %d: DEPENDING ON %s: %w", b.line, b.countBy, err)
			}
			if f := found[0]; !f.elementary() || f.pic == nil || !f.pic.number || f.pic.scale != 0 {
				return fmt.Errorf("line %d: DEPENDING ON %s: it is not a whole number", b.line, b.countBy)
			}
			l.counts[b] = counter{found[0], at}
		}
		if err := l.findCounts(b); err != nil {
			return err
		}
	}
	return nil
}

// place is where a field begins. It has to be the same in every record.
func place(it *item) (int, error) {
	at := 0
	for ; it.parent != nil; it = it.parent {
		if it.most > 0 {
			return 0, errors.New("the field is in a table (OCCURS), so it has no single place")
		}
		first := it
		if it.view != nil {
			first = it.view
		}
		for _, b := range it.parent.below {
			if b == first {
				break
			}
			if b.view != nil {
				continue
			}
			if b.varies() {
				return 0, errors.New("the field comes after a table of changing size, so its place changes")
			}
			at += b.room()
		}
	}
	return at, nil
}

func addRules(layouts map[string]*Layout, text string, tables []string) error {
	for i, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		bad := func(why string) error {
			return fmt.Errorf("line %d of the record types %s. It looks like: orders: ORDER-DETAIL when REC-TYPE = D, E", i+1, why)
		}
		name, rest, ok := strings.Cut(line, ":")
		if name = strings.TrimSpace(name); !ok || !slices.Contains(tables, name) {
			return bad("does not begin with the name of a table")
		}
		w := strings.Fields(rest)
		if len(w) < 5 || !strings.EqualFold(w[1], "when") || w[3] != "=" {
			return bad("cannot be read")
		}
		l := layouts[name]
		view, field := l.root.find(strings.ToUpper(w[0])), []*item(nil)
		if len(view) != 1 || view[0].view == nil && !view[0].redefined {
			return bad("names " + clip(w[0]) + ", which is no field with REDEFINES and no record of several")
		}
		// Every kind of record often has a type field of its own with the same name.
		if field = view[0].find(strings.ToUpper(w[2])); len(field) == 0 {
			field = l.root.find(strings.ToUpper(w[2]))
		}
		if len(field) > 1 {
			return bad("asks for " + clip(w[2]) + ", but several fields have this name")
		}
		if len(field) == 0 || !field[0].elementary() {
			return bad("asks for the field " + clip(w[2]) + ", which is not there")
		}
		if view[0].when != nil {
			return bad("gives " + clip(w[0]) + " a second rule")
		}
		at, err := place(field[0])
		if err != nil {
			return bad("asks for " + clip(w[2]) + ": " + err.Error())
		}
		r := &rule{field: field[0], at: at}
		for _, v := range strings.Split(strings.Join(w[4:], " "), ",") {
			r.any = append(r.any, strings.Trim(strings.TrimSpace(v), `'"`))
		}
		view[0].when = r
	}
	return nil
}

// Size is the length of the longest record that the copybook describes.
func (l *Layout) Size() int { return l.size }

// Columns are the fields as columns of a table.
func (l *Layout) Columns() []connect.Column {
	out := make([]connect.Column, len(l.columns))
	for i, it := range l.columns {
		out[i] = it.columnType()
		out[i].Name, out[i].Nullable = it.column, true
	}
	return out
}

func (it *item) columnType() connect.Column {
	decimal := func(precision, scale int) connect.Column {
		return connect.Column{Type: connect.Decimal, Precision: &precision, Scale: &scale}
	}
	switch {
	case it.most > 0:
		return connect.Column{Type: connect.List}
	case it.usage == float32s, it.usage == float64s:
		return connect.Column{Type: connect.Double} // a hexadecimal one reaches further than a float of 4 bytes
	case !it.pic.number:
		return connect.Column{Type: connect.String}
	}
	digits, scale := it.pic.digits, it.pic.scale
	if it.usage == binary { // COMP-5 uses all bits, whatever the picture says
		size := it.one()
		switch {
		case scale == 0 && size == 8 && it.pic.signed, scale == 0 && size == 4 && !it.pic.signed:
			return connect.Column{Type: connect.Long}
		case scale == 0 && size < 8:
			return connect.Column{Type: connect.Int}
		}
		digits = map[int]int{2: 5, 4: 10, 8: 20}[size]
	}
	if scale <= 0 {
		digits, scale = digits-scale, 0
		switch {
		case digits <= 9 && it.usage != binary:
			return connect.Column{Type: connect.Int}
		case digits <= 18 && it.usage != binary:
			return connect.Column{Type: connect.Long}
		}
	}
	return decimal(max(digits, scale), scale)
}

// Tally counts how many numbers of a record were what their pictures say.
type Tally struct{ Numbers, Wrong int }

// Row reads one record. Fields that lie behind its end stay empty: records of changing length are cut there.
func (l *Layout) Row(record []byte, t *Tally) (map[string]any, error) {
	row := make(map[string]any, len(l.columns)+2)
	for _, c := range l.columns {
		row[c.column] = nil
	}
	w := walk{Layout: l, rec: record, tally: t}
	_, err := w.group(l.root, 0, row, true, false)
	return row, err
}

type walk struct {
	*Layout
	rec   []byte
	tally *Tally
}

// group reads what lies below an item and returns its size. In a list, names are the plain ones.
func (w *walk) group(it *item, at int, into map[string]any, sure, inList bool) (int, error) {
	start, places := at, map[*item]int{}
	for _, b := range it.below {
		here, certain := at, sure
		if b.redefined {
			places[b] = at
		}
		if b.view != nil {
			here = places[b.view]
		}
		if b.view != nil || b.redefined {
			certain = b.when != nil
			if b.when != nil && !w.fits(b.when) {
				if b.view == nil {
					at += b.room()
				}
				continue
			}
		}
		size, err := w.item(b, here, into, certain, inList)
		if err != nil {
			return 0, err
		}
		if b.view == nil {
			if b.redefined {
				size = b.room()
			}
			at += size
		}
	}
	return at - start, nil
}

func (w *walk) fits(r *rule) bool {
	size := r.field.one()
	if r.at+size > len(w.rec) {
		return false
	}
	v, ok := r.field.value(w.rec[r.at:r.at+size], w.page, true)
	text := ""
	if v != nil {
		text = fmt.Sprint(v)
	}
	number := ok && r.field.pic != nil && r.field.pic.number
	return slices.ContainsFunc(r.any, func(want string) bool {
		if number && len(want) > 1 { // people write 01 for a field of two digits
			want = cmp.Or(strings.TrimLeft(want, "0"), "0")
		}
		return want == text
	})
}

func (w *walk) item(it *item, at int, into map[string]any, sure, inList bool) (int, error) {
	name := it.column
	if inList {
		name = plain(it.name)
	}
	if it.most == 0 {
		if !it.elementary() {
			return w.group(it, at, into, sure, inList)
		}
		size := it.one()
		if it.name != "" {
			into[name] = w.read(it, at, size, sure)
		}
		return size, nil
	}
	times := it.most
	if c, ok := w.counts[it]; ok {
		n, err := w.count(c)
		if err != nil {
			return 0, err
		}
		if n < it.least || n > it.most {
			return 0, fmt.Errorf("the field %s says that %s has %d entries, but the copybook allows %d to %d", c.field.name, it.shown(), n, it.least, it.most)
		}
		times = n
	}
	list, start := make([]any, 0, times), at
	for range times {
		if at >= len(w.rec) {
			break // a shorter record
		}
		if it.elementary() {
			size := it.one()
			list = append(list, w.read(it, at, size, sure))
			at += size
			continue
		}
		one := map[string]any{}
		size, err := w.group(it, at, one, sure, true)
		if err != nil {
			return 0, err
		}
		list = append(list, one)
		at += size
	}
	if it.column != "" || inList && name != "" {
		into[name] = list
	}
	if w.counts[it].field == nil && !it.varies() {
		return it.one() * times, nil
	}
	return at - start, nil
}

func (w *walk) count(c counter) (int, error) {
	size := c.field.one()
	if c.at+size > len(w.rec) {
		return 0, nil
	}
	v, ok := c.field.value(w.rec[c.at:c.at+size], w.page, true)
	n, whole := v.(int64)
	if !ok || !whole {
		return 0, fmt.Errorf("the field %s, which tells how many entries follow, holds no number", c.field.name)
	}
	return int(min(max(n, -1), mostElements+1)), nil
}

func (w *walk) read(it *item, at, size int, sure bool) any {
	if at+size > len(w.rec) {
		return nil
	}
	v, ok := it.value(w.rec[at:at+size], w.page, sure)
	if sure && v != nil && it.pic != nil && it.pic.number && it.usage != binary {
		w.tally.Numbers++
		if !ok {
			w.tally.Wrong++
		}
	}
	if !ok && !sure {
		return nil // the record holds another view of these bytes
	}
	return v
}
