package proof

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/extensions"
	"github.com/google/uuid"
)

// form is how a column's values are written so that the source and the lake give the same text
// for the same value: 19.9 and 19.90, or two spellings of one moment.
type form int

const (
	fText form = iota
	fNumber
	fReal64
	fReal32
	fBool
	fMoment // dates too; microseconds since 1970, UTC
	fClock  // microseconds since midnight
	fBytes  // base64
	fUUID
	fNested // struct, list or map in the lake
	fLoose  // text in the lake, but not always text in the source: JSON, MongoDB
)

// unreadable marks text that does not have the column's form. It stays comparable.
const unreadable = "?"

func (f form) canon(text string) string {
	ok := true
	out := text
	switch f {
	case fNumber:
		out, ok = number(text)
	case fReal64, fReal32:
		bits := 64
		if f == fReal32 {
			bits = 32
		}
		var v float64
		v, ok = parseReal(text, bits)
		out = realText(v, bits)
	case fBool:
		switch strings.ToLower(text) {
		case "t", "true", "1":
			out = "true"
		case "f", "false", "0":
			out = "false"
		default:
			ok = false
		}
	case fMoment:
		var us int64
		us, ok = parseMoment(text)
		out = strconv.FormatInt(us, 10)
	case fClock:
		var us int64
		us, ok = parseClock(text)
		out = strconv.FormatInt(us, 10)
	case fUUID:
		id, err := uuid.Parse(text)
		out, ok = id.String(), err == nil
	case fLoose:
		return loose(text)
	}
	if !ok {
		return unreadable + text
	}
	return out
}

func parseReal(text string, bits int) (float64, bool) {
	v, err := strconv.ParseFloat(text, bits)
	return v, err == nil
}

func realText(v float64, bits int) string {
	if v == 0 {
		return "0" // also -0
	}
	return strconv.FormatFloat(v, 'g', -1, bits)
}

// number writes a decimal number exactly, without an exponent or needless zeros.
func number(text string) (string, bool) {
	s, neg := text, false
	if s != "" && (s[0] == '-' || s[0] == '+') {
		neg = s[0] == '-'
		s = s[1:]
	}
	exp := 0
	if at := strings.IndexAny(s, "eE"); at >= 0 {
		var err error
		if exp, err = strconv.Atoi(s[at+1:]); err != nil || exp > 7000 || exp < -7000 {
			return "", false
		}
		s = s[:at]
	}
	whole, frac, _ := strings.Cut(s, ".")
	if whole+frac == "" {
		return "", false
	}
	for _, part := range []string{whole, frac} {
		for i := range len(part) {
			if part[i] < '0' || part[i] > '9' {
				return "", false
			}
		}
	}
	if exp != 0 {
		all, point := whole+frac, len(whole)+exp
		switch {
		case point <= 0:
			whole, frac = "", strings.Repeat("0", -point)+all
		case point >= len(all):
			whole, frac = all+strings.Repeat("0", point-len(all)), ""
		default:
			whole, frac = all[:point], all[point:]
		}
	}
	whole, frac = strings.TrimLeft(whole, "0"), strings.TrimRight(frac, "0")
	if whole == "" {
		whole = "0"
	}
	if frac != "" {
		whole += "." + frac
	}
	if neg && whole != "0" {
		whole = "-" + whole
	}
	return whole, true
}

var momentLayouts = []string{"2006-01-02T15:04:05Z07:00", "2006-01-02 15:04:05Z07:00", "2006-01-02 15:04:05Z07",
	"2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"}

func parseMoment(text string) (int64, bool) {
	for _, layout := range momentLayouts {
		if t, err := time.Parse(layout, text); err == nil {
			return t.UnixMicro(), true
		}
	}
	return 0, false
}

func parseClock(text string) (int64, bool) {
	t, err := time.Parse("15:04:05", text)
	if err != nil {
		return 0, false
	}
	return t.Sub(t.Truncate(24 * time.Hour)).Microseconds(), true
}

// loose writes text whose kind is not known. Both sides go through it, so it only has to
// remove differences in spelling.
func loose(s string) string {
	if s == "" {
		return s
	}
	switch c := s[0]; {
	case c == '{' || c == '[':
		if v, err := parseJSON(s); err == nil {
			var b strings.Builder
			writeAny(&b, v)
			return b.String()
		}
	case c == '-' || c >= '0' && c <= '9':
		if json.Valid([]byte(s)) {
			if n, ok := number(s); ok {
				return n
			}
		}
		return looseMoment(s)
	}
	return s
}

func looseMoment(s string) string {
	if len(s) >= 19 && s[4] == '-' && (s[10] == 'T' || s[10] == ' ') {
		if us, ok := parseMoment(s); ok {
			return "@" + strconv.FormatInt(us, 10)
		}
	}
	return s
}

func parseJSON(s string) (any, error) {
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	if d.More() {
		return nil, fmt.Errorf("more than one JSON value")
	}
	return v, nil
}

// writeAny writes a JSON value with sorted keys, whatever its shape.
func writeAny(b *strings.Builder, v any) {
	switch v := v.(type) {
	case nil:
		b.WriteString("null")
	case map[string]any:
		names := make([]string, 0, len(v))
		for k := range v {
			names = append(names, k)
		}
		sort.Strings(names)
		b.WriteByte('{')
		for _, k := range names {
			b.WriteString(strconv.Quote(k))
			b.WriteByte(':')
			writeAny(b, v[k])
			b.WriteByte(',')
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for _, x := range v {
			writeAny(b, x)
			b.WriteByte(',')
		}
		b.WriteByte(']')
	case string:
		b.WriteString(strconv.Quote(looseMoment(v)))
	default:
		b.WriteString(scalarText(v))
	}
}

// scalarText is the text of a JSON scalar.
func scalarText(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case json.Number:
		if n, ok := number(v.String()); ok {
			return n
		}
		return v.String()
	case bool:
		return strconv.FormatBool(v)
	}
	return fmt.Sprint(v)
}

// canonAny writes a value that came as JSON (or from MongoDB) for a lake column of type typ.
func canonAny(v any, f form, typ arrow.DataType) (text string, null bool) {
	switch v := v.(type) {
	case nil:
		return "", true
	case map[string]any, []any:
		var b strings.Builder
		if f == fNested {
			writeTyped(&b, v, typ)
		} else {
			writeAny(&b, v)
		}
		return b.String(), false
	}
	if f == fNested {
		return unreadable + scalarText(v), false
	}
	return f.canon(scalarText(v)), false
}

// writeTyped writes a source value in the shape of the lake's type. Fields the lake does not
// have are written too, so a row that lost them counts as different.
func writeTyped(b *strings.Builder, v any, typ arrow.DataType) {
	if v == nil {
		b.WriteString("null")
		return
	}
	switch t := typ.(type) {
	case *arrow.StructType:
		if doc, ok := v.(map[string]any); ok {
			b.WriteByte('{')
			for _, f := range t.Fields() {
				if x := doc[f.Name]; x != nil {
					b.WriteString(strconv.Quote(f.Name))
					b.WriteByte(':')
					writeTyped(b, x, f.Type)
					b.WriteByte(',')
				}
			}
			extra := map[string]any{}
			for k, x := range doc {
				if _, known := t.FieldIdx(k); !known && x != nil {
					extra[k] = x
				}
			}
			if len(extra) > 0 {
				b.WriteString("not in the lake:")
				writeAny(b, extra)
			}
			b.WriteByte('}')
			return
		}
	case *arrow.MapType:
		if doc, ok := v.(map[string]any); ok {
			items := make([]string, 0, len(doc))
			for k, x := range doc {
				var one strings.Builder
				one.WriteString(strconv.Quote(k) + ":")
				writeTyped(&one, x, t.ItemType())
				items = append(items, one.String())
			}
			writeSorted(b, items)
			return
		}
	case arrow.ListLikeType:
		if list, ok := v.([]any); ok {
			b.WriteByte('[')
			for _, x := range list {
				writeTyped(b, x, t.Elem())
				b.WriteByte(',')
			}
			b.WriteByte(']')
			return
		}
	}
	f, ok := formOf(typ)
	if !ok || f == fNested {
		b.WriteString(unreadable)
		writeAny(b, v)
		return
	}
	text, _ := canonAny(v, f, typ)
	b.WriteString(strconv.Quote(text))
}

func writeSorted(b *strings.Builder, items []string) {
	sort.Strings(items)
	b.WriteByte('{')
	for _, s := range items {
		b.WriteString(s)
		b.WriteByte(',')
	}
	b.WriteByte('}')
}

// formOf is the form of a lake type when the source does not declare one.
func formOf(typ arrow.DataType) (form, bool) {
	switch t := typ.(type) {
	case *extensions.UUIDType:
		return fUUID, true
	case *extensions.VariantType:
		return 0, false // its storage is an encoding, not the value
	case arrow.ExtensionType:
		return formOf(t.StorageType())
	case *arrow.StructType, *arrow.MapType, arrow.ListLikeType:
		for _, f := range typ.(arrow.NestedType).Fields() {
			if _, ok := formOf(f.Type); !ok {
				return 0, false
			}
		}
		return fNested, true
	}
	switch id := typ.ID(); {
	case arrow.IsInteger(id), arrow.IsDecimal(id):
		return fNumber, true
	case id == arrow.FLOAT64:
		return fReal64, true
	case id == arrow.FLOAT32:
		return fReal32, true
	case id == arrow.BOOL:
		return fBool, true
	case id == arrow.TIMESTAMP, id == arrow.DATE32, id == arrow.DATE64:
		return fMoment, true
	case id == arrow.TIME32, id == arrow.TIME64:
		return fClock, true
	case id == arrow.STRING, id == arrow.LARGE_STRING, id == arrow.STRING_VIEW:
		return fLoose, true
	case id == arrow.BINARY, id == arrow.LARGE_BINARY, id == arrow.FIXED_SIZE_BINARY, id == arrow.BINARY_VIEW:
		return fBytes, true
	}
	return 0, false
}
